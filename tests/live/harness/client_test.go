// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package harness

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"golang.org/x/net/websocket"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	"github.com/sandia-minimega/minimega/v2/pkg/miniclient"
)

// setVar sets a variable until the end of the test.
func setVar[T any](t *testing.T, v *T, value T) {
	t.Helper()

	old := *v
	*v = value
	t.Cleanup(func() { *v = old })
}

// recorder is a testing.TB that records a fatal message or a skip and then
// stops its goroutine, as a real test does.
type recorder struct {
	testing.TB
	msg string
}

func (r *recorder) Helper() {}

func (r *recorder) stop(msg string) {
	r.msg = msg
	runtime.Goexit()
}

func (r *recorder) Fatal(args ...any)                 { r.stop(fmt.Sprint(args...)) }
func (r *recorder) Fatalf(format string, args ...any) { r.stop(fmt.Sprintf(format, args...)) }
func (r *recorder) Skip(args ...any)                  { r.stop("skip: " + fmt.Sprint(args...)) }
func (r *recorder) Logf(format string, args ...any)   { r.msg += fmt.Sprintf(format, args...) + "\n" }

// failure returns the message of the failure, the skip, or the log of fn, or "".
func failure(t *testing.T, fn func(testing.TB)) string {
	t.Helper()

	r := &recorder{TB: t}
	polltest.Within(t, "the helper", func() {
		done := make(chan struct{})
		go func() {
			defer close(done)
			fn(r)
		}()
		<-done
	})
	return r.msg
}

// mmModel is a command socket with a model of the commands that the harness
// uses. It has two VMs: a and b.
type mmModel struct {
	wg sync.WaitGroup

	mu             sync.Mutex
	conns          []net.Conn
	ended          int      // connections that the harness closed
	lines          []string // the command lines
	filter, prefix string
	commands       [][]string       // the rows of "cc commands"
	exit           func(string) int // the exit code of a script
	// answer, if set, answers each command line in place of run
	answer func(string) minicli.Responses
}

// startModel starts a model and connects the harness to it until the end of the
// test.
func startModel(t *testing.T) *mmModel {
	t.Helper()

	// a socket path has at most 107 characters
	dir, err := os.MkdirTemp("", "harness")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	setVar(t, &mmBase, dir)
	setVar(t, &MMFiles, filepath.Join(dir, "files"))
	setVar(t, &Namespace, "live")
	setVar(t, &client, nil)

	ln, err := net.Listen("unix", filepath.Join(dir, "minimega"))
	if err != nil {
		t.Fatal(err)
	}
	m := &mmModel{exit: func(string) int { return 0 }}
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			m.mu.Lock()
			m.conns = append(m.conns, c)
			m.mu.Unlock()
			m.wg.Add(1)
			go func() {
				defer m.wg.Done()
				defer c.Close()
				m.serve(c)
			}()
		}
	}()
	if err := Connect(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		client.conn.Close()
		ln.Close()
		m.mu.Lock()
		for _, c := range m.conns {
			c.Close()
		}
		m.mu.Unlock()
		m.wg.Wait()
	})

	return m
}

func (m *mmModel) serve(c net.Conn) {
	enc, dec := json.NewEncoder(c), json.NewDecoder(c)
	for {
		var req miniclient.Request
		if err := dec.Decode(&req); err != nil {
			if err == io.EOF {
				m.mu.Lock()
				m.ended++
				m.mu.Unlock()
			}
			return
		}
		switch req.Command {
		case "garbage":
			io.WriteString(c, "{]")
			continue
		case "namespace live status":
			// a status update comes before the answer
			enc.Encode(miniclient.Response{Status: true, Rendered: "busy", Resp: minicli.Responses{{Host: "h", Error: "not an error"}}})
		}
		m.mu.Lock()
		m.lines = append(m.lines, req.Command)
		var resps minicli.Responses
		if m.answer != nil {
			resps = m.answer(req.Command)
		} else {
			resps = m.run(strings.TrimPrefix(req.Command, "namespace live "))
		}
		m.mu.Unlock()
		// one message for each host
		for i, r := range resps {
			enc.Encode(miniclient.Response{Resp: minicli.Responses{r}, More: i < len(resps)-1})
		}
	}
}

var vms = [][]string{{"a", "uuid-a"}, {"b", "uuid-b"}}

func (m *mmModel) run(cmd string) minicli.Responses {
	ok := &minicli.Response{Host: "h1"}
	name, arg, _ := strings.Cut(strings.TrimPrefix(cmd, "cc "), " ")
	switch {
	case cmd == "vm info":
		return minicli.Responses{
			{Host: "h1", Header: []string{"name", "uuid"}, Tabular: vms[:1]},
			{Host: "h2", Header: []string{"name", "uuid", "more"}, Tabular: vms[1:]},
		}
	case cmd == "text":
		return minicli.Responses{{Host: "h1", Response: "one"}, {Host: "h2", Response: "two"}}
	case cmd == "clear cc filter":
		m.filter = ""
	case cmd == "clear cc prefix":
		m.prefix = ""
	case cmd == "cc commands":
		ok.Header, ok.Tabular = []string{"id", "prefix", "responses"}, m.commands
	case name == "filter":
		m.filter = arg
	case name == "prefix":
		m.prefix = arg
	case name == "exec" || name == "send":
		m.command(name, arg)
	case strings.HasPrefix(cmd, "status"), strings.HasPrefix(cmd, "echo"):
	default:
		return minicli.Responses{{Host: "h1", Error: "bad command"}, {Host: "h2", Error: "bad command too"}}
	}
	return minicli.Responses{ok}
}

// command answers a cc command for each VM that the filter selects. A script
// with "silent" has no response.
func (m *mmModel) command(name, script string) {
	id := strconv.Itoa(len(m.commands) + 1)
	n := 0
	for _, vm := range vms {
		if strings.Contains(script, "silent") || m.filter != "" && m.filter != "name="+vm[0] {
			continue
		}
		files := map[string]string{"stdout": vm[0] + " ran " + script, "stderr": "warning"}
		if name == "exec" {
			files["exitcode"] = strconv.Itoa(m.exit(script))
		}
		dir := filepath.Join(MMFiles, "live", "miniccc_responses", id, vm[1])
		if err := os.MkdirAll(dir, 0o755); err != nil {
			panic(err)
		}
		for file, body := range files {
			if err := os.WriteFile(filepath.Join(dir, file), []byte(body), 0o644); err != nil {
				panic(err)
			}
		}
		n++
	}
	m.commands = append(m.commands, []string{id, m.prefix, strconv.Itoa(n)})
}

// Bug: after an error of the connection, the harness connected again and left the old
// connection open.
func TestReconnect(t *testing.T) {
	m := startModel(t)
	if _, err := Raw("garbage"); err == nil || !strings.Contains(err.Error(), `"garbage": connection error: local command gob decode`) {
		t.Errorf("Raw = %v, want an error of the connection", err)
	}
	if got, err := Text("text"); got != "onetwo" || err != nil {
		t.Errorf("Text after the error = %q, %v, want onetwo", got, err)
	}
	polltest.Until(t, "the old connection is closed", func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.ended == 1
	})
}

func TestEnv(t *testing.T) {
	t.Setenv("LIVE_TEST", "")
	if got := envOr("LIVE_TEST", "default"); got != "default" {
		t.Errorf("envOr = %q, want the default", got)
	}
	if got := envDuration("LIVE_TEST", time.Second); got != time.Second {
		t.Errorf("envDuration = %v, want the default", got)
	}
	t.Setenv("LIVE_TEST", "3m")
	if got := envOr("LIVE_TEST", "default"); got != "3m" {
		t.Errorf("envOr = %q, want 3m", got)
	}
	if got := envDuration("LIVE_TEST", time.Second); got != 3*time.Minute {
		t.Errorf("envDuration = %v, want 3m", got)
	}

	// Bug: a value that is not a duration was the default.
	t.Setenv("LIVE_TEST", "360")
	defer func() {
		if r := recover(); r != `LIVE_TEST: time: missing unit in duration "360"` {
			t.Errorf("panic %v, want the error of the value", r)
		}
	}()
	envDuration("LIVE_TEST", time.Second)
}

func TestConnectNoServer(t *testing.T) {
	setVar(t, &client, nil)
	setVar(t, &mmBase, "/nosuch")
	if err := Connect(); err == nil || !strings.Contains(err.Error(), "dial minimega at /nosuch: ") {
		t.Errorf("Connect = %v, want an error for /nosuch", err)
	}
}

// Commands run in the namespace, and an error of one host fails the test.
func TestCommands(t *testing.T) {
	m := startModel(t)

	if got := MustText(t, "text"); got != "onetwo" {
		t.Errorf("MustText = %q, want onetwo", got)
	}
	if got := MustRun(t, "status"); len(got) != 1 {
		t.Errorf("MustRun returned %d responses, want 1 without the status update", len(got))
	}
	if _, err := Raw("echo x"); err != nil {
		t.Error(err)
	}
	if _, err := Run("echo y"); err != nil {
		t.Error(err)
	}
	want := map[string]Row{"a": {"host": "h1", "name": "a", "uuid": "uuid-a"}, "b": {"host": "h2", "name": "b", "uuid": "uuid-b"}}
	if diff := cmp.Diff(want, VMInfo(t)); diff != "" {
		t.Errorf("VMInfo (-want +got):\n%s", diff)
	}
	lines := []string{"namespace live text", "namespace live status", "echo x", "namespace live echo y", "namespace live vm info"}
	if diff := cmp.Diff(lines, m.lines); diff != "" {
		t.Errorf("command lines (-want +got):\n%s", diff)
	}

	const msg = `command failed: "namespace live nosuch": h1: bad command; h2: bad command too`
	for name, fn := range map[string]func(testing.TB){
		"MustRun":   func(tb testing.TB) { MustRun(tb, "nosuch") },
		"MustText":  func(tb testing.TB) { MustText(tb, "nosuch") },
		"MustTable": func(tb testing.TB) { MustTable(tb, "nosuch") },
	} {
		if got := failure(t, fn); got != msg {
			t.Errorf("%v failed with %q, want %q", name, got, msg)
		}
	}
}

// A cc command gives the results of the selected VMs by name, and leaves no filter and no prefix.
func TestCC(t *testing.T) {
	m := startModel(t)
	runs := 0
	m.exit = func(script string) int {
		switch {
		case strings.Contains(script, "fail"):
			return 3
		case strings.Contains(script, "retry"):
			runs++
			return 2 - min(runs, 2) // 1, and then 0
		}
		return 0
	}

	res, id := CCRun(t, "", "exec uptime", 2, time.Minute)
	want := map[string]CCResult{
		"a": {Stdout: "a ran uptime", Stderr: "warning"},
		"b": {Stdout: "b ran uptime", Stderr: "warning"},
	}
	if diff := cmp.Diff(want, res); diff != "" || id != 1 {
		t.Errorf("CCRun: id %d, want 1, results (-want +got):\n%s", id, diff)
	}
	if got := CCOK(t, "b", "echo 1"); got != `b ran sh -c "echo 1"` {
		t.Errorf("CCOK = %q", got)
	}
	if got := CCExec(t, "a", "fail"); got.ExitCode != 3 {
		t.Errorf("CCExec = %+v, want exit code 3", got)
	}
	if got := CCEventually(t, "a", "retry", time.Minute); got != `a ran sh -c "retry"` || runs != 2 {
		t.Errorf("CCEventually = %q after %d runs, want 2", got, runs)
	}

	for name, tc := range map[string]struct {
		fn   func(testing.TB)
		want string
	}{
		"exit code":   {func(tb testing.TB) { CCOK(tb, "a", "fail") }, "a: `fail` exited 3\nstdout: a ran sh -c \"fail\"\nstderr: warning"},
		"no response": {func(tb testing.TB) { CCRun(tb, "", "exec silent", 1, time.Millisecond) }, "after 1ms: cc command"},
		"bad command": {func(tb testing.TB) { CCRun(tb, "", "nosuch", 1, time.Minute) }, "cc nosuch: "},
		"no exit code": {func(tb testing.TB) {
			if _, err := execResult(must(CCRun(tb, "name=a", "send f", 1, time.Minute)), "a"); err != nil {
				tb.Fatal(err)
			}
		}, "cc response from a has no exit code"},
		"never exits 0": {func(tb testing.TB) { CCEventually(tb, "a", "fail", time.Millisecond) }, "condition not met after 1ms: a: `fail` exited 3: "},
	} {
		if got := failure(t, tc.fn); !strings.Contains(got, tc.want) {
			t.Errorf("%v: failed with %q, want %q", name, got, tc.want)
		}
	}
	if m.filter != "" || m.prefix != "" {
		t.Errorf("filter %q and prefix %q are left", m.filter, m.prefix)
	}
}

func must(res map[string]CCResult, _ int) map[string]CCResult { return res }

func TestList(t *testing.T) {
	for in, want := range map[string][]string{"[a, b]": {"a", "b"}, " [a,,b ] ": {"a", "b"}, "a": {"a"}, "[]": nil, "": nil} {
		if diff := cmp.Diff(want, List(in)); diff != "" {
			t.Errorf("List(%q) (-want +got):\n%s", in, diff)
		}
	}
}

// The commands in the container, with a script in place of docker.
func TestContainer(t *testing.T) {
	bin := t.TempDir()
	script := "#!/bin/sh\necho \"$@\" >&2\ncase $* in *bad*) exit 4 ;; */proc/77/*) echo '77 (minimega) S 1 1 1 0 -1 0 0 0 0 0 150 50 0 0' ;; esac\n"
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	setVar(t, &container, "mm1")
	setVar(t, &mmBase, t.TempDir())

	if got, err := InContainer(t, "ovs-vsctl", "show"); got != "exec mm1 ovs-vsctl show\n" || err != nil {
		t.Errorf("InContainer = %q, %v", got, err)
	}
	if got, err := InContainer(t, "bad"); got != "exec mm1 bad\n" || err == nil {
		t.Errorf("InContainer = %q, %v, want an error", got, err)
	}

	cpu := func(tb testing.TB) {
		if got := MinimegaCPU(tb); got != 2*time.Second {
			tb.Fatalf("%v", got)
		}
	}
	for _, tc := range []struct{ pid, want string }{
		{"", "minimega.pid: no such file"},
		{"bad\n", "reading minimega's CPU time: exit status 4: exec mm1 cat /proc/bad/stat"},
		{"5", "malformed stat"},
		{"77\n", ""},
	} {
		if tc.pid != "" {
			if err := os.WriteFile(filepath.Join(mmBase, "minimega.pid"), []byte(tc.pid), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if got := failure(t, cpu); !strings.Contains(got, tc.want) || tc.want == "" && got != "" {
			t.Errorf("PID %q: MinimegaCPU failed with %q, want %q", tc.pid, got, tc.want)
		}
	}

	container = ""
	if got := failure(t, func(tb testing.TB) { InContainer(tb, "true") }); got != "skip: LIVE_CONTAINER not set" {
		t.Errorf("without a container: %q, want a skip", got)
	}
}

func TestArtifacts(t *testing.T) {
	dir := t.TempDir()
	setVar(t, &MMFiles, filepath.Join(dir, "files"))
	setVar(t, &Namespace, "live")
	setVar(t, &artifactDir, filepath.Join(dir, "keep"))

	host, mm := Artifact(t, "x.png")
	if want := filepath.Join(dir, "files/live/artifacts/x.png"); host != want || mm != want {
		t.Errorf("Artifact = %q, %q, want %q", host, mm, want)
	}
	if got := failure(t, func(tb testing.TB) { Keep(tb, host) }); !strings.Contains(got, "no such file") {
		t.Errorf("Keep of a missing file logged %q", got)
	}
	if err := os.WriteFile(host, []byte("image"), 0o644); err != nil {
		t.Fatal(err)
	}
	Keep(t, host)
	if got, err := os.ReadFile(filepath.Join(dir, "keep/x.png")); err != nil || string(got) != "image" {
		t.Errorf("the kept file = %q, %v", got, err)
	}

	// a file in the place of the folders
	setVar(t, &MMFiles, host)
	setVar(t, &artifactDir, host)
	if got := failure(t, func(tb testing.TB) { Artifact(tb, "y") }); !strings.Contains(got, "not a directory") {
		t.Errorf("Artifact below a file failed with %q", got)
	}
	if got := failure(t, func(tb testing.TB) { Keep(tb, host) }); !strings.Contains(got, "artifact dir: ") {
		t.Errorf("Keep below a file logged %q", got)
	}
}

// phasesEnv makes TestPhasesHelper run its phases.
const phasesEnv = "HARNESS_TEST_PHASES"

func TestPhasesHelper(t *testing.T) {
	if os.Getenv(phasesEnv) == "" {
		return
	}

	RunPhases(t, []Phase{
		{"Good", func(*testing.T) {}, nil},
		{"Error", func(t *testing.T) { t.Error("x") }, nil},
		{"Fatal", func(t *testing.T) { t.Fatal("x") }, nil},
		{"Skip", func(t *testing.T) { t.Skip("x") }, nil},
		{"AfterGood", func(*testing.T) {}, []string{"Good"}},
		{"AfterError", func(*testing.T) {}, []string{"Good", "Error"}},
		{"AfterFatal", func(*testing.T) {}, []string{"Fatal"}},
		{"AfterSkip", func(*testing.T) {}, []string{"Skip"}},
	})
}

// A phase runs only when the phases that it needs passed, or when -run did not select them.
func TestRunPhases(t *testing.T) {
	for run, want := range map[string][]string{
		"": {
			"PASS Good", "FAIL Error", "FAIL Fatal", "SKIP Skip",
			"PASS AfterGood", "SKIP AfterError", "SKIP AfterFatal", "SKIP AfterSkip",
		},
		"/After": {"PASS AfterGood", "PASS AfterError", "PASS AfterFatal", "PASS AfterSkip"},
	} {
		cmd := exec.Command(os.Args[0], "-test.v", "-test.run=^TestPhasesHelper$"+run)
		cmd.Env = append(os.Environ(), phasesEnv+"=1", "GORACE=atexit_sleep_ms=0")
		if dir := flag.Lookup("test.gocoverdir").Value.String(); dir != "" {
			cmd.Args = append(cmd.Args, "-test.gocoverdir="+dir)
		}
		out, _ := cmd.CombinedOutput()
		var got []string
		for _, line := range strings.Split(string(out), "\n") {
			if status, name, ok := strings.Cut(line, ": TestPhasesHelper/"); ok {
				name, _, _ = strings.Cut(name, " ")
				got = append(got, strings.TrimPrefix(status, "    --- ")+" "+name)
			}
		}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("-run %q: phases (-want +got):\n%s\n%s", run, diff, out)
		}
	}
}

// The console client through a websocket, as miniweb serves it.
func TestDialVNC(t *testing.T) {
	got := make(chan []byte, 1)
	srv := httptest.NewServer(&websocket.Server{Handler: func(ws *websocket.Conn) {
		ws.PayloadType = websocket.BinaryFrame
		if ws.Request().URL.Path != "/vm/foo/connect/ws" {
			io.WriteString(ws, "HTTP/1.1 400")
			return
		}
		io.WriteString(ws, "RFB 003.008\n\x01\x01\x00\x00\x00\x00")
		init := binary.BigEndian.AppendUint16(nil, 640)
		init = binary.BigEndian.AppendUint16(init, 480)
		ws.Write(append(init, make([]byte, 20)...))
		io.ReadFull(ws, make([]byte, 12+1+1+20))
		ws.Write(rawUpdate(1, 2))
		b, _ := io.ReadAll(ws)
		got <- b
	}})
	t.Cleanup(srv.Close)
	setVar(t, &MiniwebURL, srv.URL)

	v, err := DialVNC("foo")
	if err != nil {
		t.Fatal(err)
	}
	if u, err := v.ReadUpdate(time.Minute); err != nil || u.Pixels != 2 {
		t.Errorf("ReadUpdate = %+v, %v, want 2 pixels", u, err)
	}
	if err := errors.Join(
		v.SetEncodings(EncodingRaw, EncodingDesktopSize),
		v.RequestUpdate(true), v.RequestUpdate(false),
		v.CutText("hi"), v.TypeText("a\n", 0),
	); err != nil {
		t.Error(err)
	}
	if err := v.TypeText("A", 0); err == nil {
		t.Error("TypeText typed an upper case letter")
	}
	v.Close()
	want := slices.Concat(
		[]byte{2, 0, 0, 2, 0, 0, 0, 0, 0xff, 0xff, 0xff, 0x21},
		[]byte{3, 1, 0, 0, 0, 0, 2, 128, 1, 224}, []byte{3, 0, 0, 0, 0, 0, 2, 128, 1, 224},
		[]byte{6, 0, 0, 0, 0, 0, 0, 2, 'h', 'i'},
		// the keysym and the scancode of each key, down and up
		[]byte{255, 0, 0, 1, 0, 0, 0, 'a', 0, 0, 0, 0x1e}, []byte{255, 0, 0, 0, 0, 0, 0, 'a', 0, 0, 0, 0x1e},
		[]byte{255, 0, 0, 1, 0, 0, 0xff, 0x0d, 0, 0, 0, 0x1c}, []byte{255, 0, 0, 0, 0, 0, 0xff, 0x0d, 0, 0, 0, 0x1c},
	)
	if diff := cmp.Diff(want, <-got); diff != "" {
		t.Errorf("messages (-want +got):\n%s", diff)
	}

	if _, err := DialVNC("bar"); err == nil || !strings.Contains(err.Error(), `server version "HTTP/1.1 400"`) {
		t.Errorf("a server that is not VNC: %v", err)
	}
	setVar(t, &MiniwebURL, "http://127.0.0.1:1")
	if _, err := DialVNC("foo"); err == nil || !strings.Contains(err.Error(), "websocket ws://127.0.0.1:1/vm/foo/connect/ws: ") {
		t.Errorf("no server: %v", err)
	}
}

// Each error of the handshake has a reason, and the connection is closed.
func TestVNCHandshakeErrors(t *testing.T) {
	const version = "RFB 003.008\n"
	for name, tc := range map[string]struct{ server, want string }{
		"no version":        {"RFB", "server version: unexpected EOF"},
		"other protocol":    {"SSH-2.0-abcd", `server version "SSH-2.0-abcd"`},
		"no security":       {version + "\x00", "server sent no security types"},
		"cut security":      {version + "\x02\x01", "security types: unexpected EOF"},
		"password":          {version + "\x01\x02", "server does not offer security type None: [2]"},
		"refused":           {version + "\x01\x01\x00\x00\x00\x01", "security result 1"},
		"no result":         {version + "\x01\x01", "security result: EOF"},
		"no server init":    {version + "\x01\x01\x00\x00\x00\x00", "server init: EOF"},
		"long name":         {version + "\x01\x01\x00\x00\x00\x00" + strings.Repeat("\x00", 20) + "\x00\x01\x00\x01", "server name has 65537 bytes"},
		"cut name":          {version + "\x01\x01\x00\x00\x00\x00" + strings.Repeat("\x00", 20) + "\x00\x00\x00\x02x", "server name: unexpected EOF"},
		"no security count": {version, "security types: EOF"},
	} {
		t.Run(name, func(t *testing.T) {
			c, server := net.Pipe()
			go func() {
				io.WriteString(server, tc.server)
				server.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
				io.Copy(io.Discard, server)
				server.Close()
			}()
			if _, err := NewVNC(c); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("NewVNC = %v, want %q", err, tc.want)
			}
			if _, err := c.Write([]byte("x")); err == nil {
				t.Error("the connection is open after the error")
			}
		})
	}
}
