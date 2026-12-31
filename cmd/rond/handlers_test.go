// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"encoding/gob"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/internal/ron"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
)

// newRond starts a ron server for the commands, as main does. It returns the
// socket for the clients.
func newRond(t testing.TB) string {
	t.Helper()

	oldPath, oldRond := *f_path, rond
	*f_path = t.TempDir()
	t.Cleanup(func() {
		*f_path, rond = oldPath, oldRond
		filter.Store(nil)
	})

	s, err := ron.NewServer(*f_path, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	s.UseVMs = false
	t.Cleanup(s.Destroy)

	socket := filepath.Join(t.TempDir(), "cc")
	if err := s.ListenUnix(socket, ""); err != nil {
		t.Fatal(err)
	}
	rond = s

	return socket
}

// guest plays miniccc.
type guest struct {
	client ron.Client
	answer func(*ron.Command) *ron.Response // nil: no response

	conn net.Conn
	enc  *gob.Encoder

	mu   sync.Mutex
	cmds []*ron.Command
}

// connect connects a client to the ron server at socket until the test ends.
func connect(t *testing.T, socket string, g *guest) *guest {
	t.Helper()

	conn, err := net.Dial("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	g.conn, g.enc = conn, gob.NewEncoder(conn)
	dec := gob.NewDecoder(conn)

	if _, err := io.WriteString(conn, "RON"); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(conn, make([]byte, len("RON"))); err != nil {
		t.Fatal(err)
	}
	g.report(t)
	if err := dec.Decode(&ron.Message{}); err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		g.serve(t, dec)
	}()
	t.Cleanup(func() {
		g.leave(t)
		<-done
	})
	polltest.Until(t, "the client is there", func() bool { return rond.HasClient(g.client.UUID) })

	return g
}

// leave ends the connection. Without it, the server waits 5 s for the client.
func (g *guest) leave(t *testing.T) {
	g.conn.Close()
	polltest.Until(t, "the client is gone", func() bool { return !rond.HasClient(g.client.UUID) })
}

// report sends a heartbeat with the responses.
func (g *guest) report(t *testing.T, resps ...*ron.Response) {
	c := g.client
	c.Responses = resps
	if err := g.enc.Encode(&ron.Message{Type: ron.MESSAGE_CLIENT, UUID: c.UUID, Version: "v1", Client: &c}); err != nil {
		t.Logf("heartbeat: %v", err)
	}
}

func (g *guest) serve(t *testing.T, dec *gob.Decoder) {
	for {
		var m ron.Message
		if err := dec.Decode(&m); err != nil {
			return
		}

		// the server sends the commands with an ID that is new
		for _, id := range slices.Sorted(maps.Keys(m.Commands)) {
			c := m.Commands[id]

			g.mu.Lock()
			seen := slices.ContainsFunc(g.cmds, func(o *ron.Command) bool { return o.Serial == c.Serial })
			if !seen {
				g.cmds = append(g.cmds, c)
			}
			g.mu.Unlock()

			if !seen && g.answer != nil {
				if r := g.answer(c); r != nil {
					r.ID = c.ID
					g.report(t, r)
				}
			}
		}
	}
}

func (g *guest) got() []*ron.Command {
	g.mu.Lock()
	defer g.mu.Unlock()

	return slices.Clone(g.cmds)
}

// runCLI runs a rond command and returns its only response.
func runCLI(t testing.TB, line string) *minicli.Response {
	t.Helper()

	resps, err := minicli.ProcessString(line, false)
	if err != nil {
		t.Fatalf("%v: %v", line, err)
	}
	var res *minicli.Response
	for resp := range resps {
		if res != nil || len(resp) != 1 {
			t.Fatalf("%v: more than one response", line)
		}
		res = resp[0]
	}
	if res == nil {
		t.Fatalf("%v: no response", line)
	}

	return res
}

// runCLIOK is runCLI for a command that has no error.
func runCLIOK(t testing.TB, line string) *minicli.Response {
	t.Helper()

	resp := runCLI(t, line)
	if resp.Error != "" {
		t.Fatalf("%v: %v", line, resp.Error)
	}
	return resp
}

func write(t *testing.T, name, data string) {
	t.Helper()

	name = filepath.Join(*f_path, name)
	if err := os.MkdirAll(filepath.Dir(name), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(data), 0644); err != nil {
		t.Fatal(err)
	}
}

// TestCommands checks the command that a client gets, with the filter.
func TestCommands(t *testing.T) {
	socket := newRond(t)
	write(t, "a1", "")
	write(t, "a2", "")
	g := connect(t, socket, &guest{client: ron.Client{UUID: "u1", OS: "linux"}})
	other := connect(t, socket, &guest{client: ron.Client{UUID: "u2", OS: "windows"}})

	runCLIOK(t, "filter os=linux")
	f := &ron.Filter{OS: "linux"}

	want := []*ron.Command{}
	for _, tc := range []struct {
		line string
		want ron.Command
	}{
		{`exec echo "a b"`, ron.Command{Command: []string{"echo", "a b"}}},
		{"bg sleep 1", ron.Command{Command: []string{"sleep", "1"}, Background: true}},
		{"exec-once a", ron.Command{Command: []string{"a"}, Once: true}},
		{"bg-once a", ron.Command{Command: []string{"a"}, Once: true, Background: true}},
		{"kill 12", ron.Command{PID: 12}},
		{"kill -1", ron.Command{PID: -1}},
		{"killall sleep", ron.Command{KillAll: "sleep"}},
		{"recv /etc/hosts", ron.Command{FilesRecv: []string{"/etc/hosts"}}},
		{"send a*", ron.Command{FilesSend: []string{"a1", "a2"}}},
		{"send " + *f_path + "/a1", ron.Command{FilesSend: []string{"a1"}}},
	} {
		runCLIOK(t, tc.line)
		tc.want.ID, tc.want.Filter = len(want)+1, f
		want = append(want, &tc.want)
	}

	polltest.Until(t, "the client has each command", func() bool { return len(g.got()) == len(want) })
	opts := []cmp.Option{cmpopts.IgnoreFields(ron.Command{}, "Serial", "CheckedIn", "Issued"), cmpopts.IgnoreUnexported(ron.Command{}), cmpopts.EquateEmpty()}
	if diff := cmp.Diff(want, g.got(), opts...); diff != "" {
		t.Errorf("commands (-want +got):\n%v", diff)
	}

	// the other client gets the first command with no filter
	runCLIOK(t, "clear filter")
	runCLIOK(t, "exec b")
	polltest.Until(t, "the other client has a command", func() bool { return len(other.got()) > 0 })
	if got := other.got()[0].Command; !slices.Equal(got, []string{"b"}) {
		t.Errorf("first command of the other client = %q, want b", got)
	}

	resp := runCLIOK(t, "commands")
	if diff := cmp.Diff([]string{"id", "command", "responses", "background", "once", "sent", "received", "filter"}, resp.Header); diff != "" {
		t.Errorf("header (-want +got):\n%v", diff)
	}
	if len(resp.Tabular) != len(want)+1 {
		t.Fatalf("%v commands, want %v", len(resp.Tabular), len(want)+1)
	}
	for _, row := range resp.Tabular {
		if row[0] != "9" {
			continue
		}
		if diff := cmp.Diff([]string{"9", "[]", "0", "false", "false", "[a1 a2]", "[]", f.String()}, row); diff != "" {
			t.Errorf("command 9 (-want +got):\n%v", diff)
		}
	}

	runCLIOK(t, "clear commands")
	if resp := runCLIOK(t, "commands"); len(resp.Tabular) != 0 {
		t.Errorf("commands after clear commands = %q", resp.Tabular)
	}
}

// TestCommandErrors checks that a command with an error posts nothing.
func TestCommandErrors(t *testing.T) {
	newRond(t)
	write(t, "a", "")
	outside := *f_path + "-outside"
	if err := os.Mkdir(outside, 0755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(outside) })

	refused := "can only send files from " + *f_path
	for line, want := range map[string]string{
		"kill x":             `strconv.Atoi: parsing "x": invalid syntax`,
		"filter x":           "malformed id=value pair: x",
		"filter x=1":         "unknown filter `x`",
		"send b*":            "non-existent files " + *f_path + "/b*",
		"send [":             "non-existent files " + *f_path + "/[",
		"send ../x":          refused,
		"send /etc/hostname": refused,
		// a folder whose name starts with the name of the folder of rond
		"send " + outside: refused,
		"responses x":     `strconv.Atoi: parsing "x": invalid syntax`,
		"responses 1":     "open " + *f_path + "/miniccc_responses/1: no such file or directory",
		// these commands gave no error, and the client did nothing
		"kill 0":     "invalid PID: `0`",
		"kill -2":    "invalid PID: `-2`",
		`killall ""`: "empty process name",
	} {
		if got := runCLI(t, line).Error; got != want {
			t.Errorf("%v: error = %q, want %q", line, got, want)
		}
	}

	if n := len(rond.GetCommands()); n != 0 {
		t.Errorf("%v commands posted, want 0", n)
	}
	if f := filter.Load(); f != nil {
		t.Errorf("filter = %v after an error", f)
	}
}

// With a path such as ./rond, send refused each relative file name.
func TestSendRelativePath(t *testing.T) {
	newRond(t)
	t.Chdir(t.TempDir())
	*f_path = "./rond"
	write(t, "d/a", "")

	runCLIOK(t, "send d/a")
	if got := rond.GetCommand(1).FilesSend; !slices.Equal(got, []string{"d/a"}) {
		t.Errorf("files = %q, want d/a", got)
	}
}

func TestFilterCommand(t *testing.T) {
	newRond(t)

	if got, want := runCLIOK(t, "filter").Response, "(*ron.Filter)(nil)"; got != want {
		t.Errorf("filter = %v, want %v", got, want)
	}
	runCLIOK(t, "filter hostname=a")
	if got, want := runCLIOK(t, "filter").Response, fmt.Sprintf("%#v", &ron.Filter{Hostname: "a"}); got != want {
		t.Errorf("filter = %v, want %v", got, want)
	}
	runCLIOK(t, "clear filter")
	if f := filter.Load(); f != nil {
		t.Errorf("filter = %v after clear filter", f)
	}
}

// The filter had no lock for the clients of the command socket.
func TestFilterRace(t *testing.T) {
	newRond(t)

	var wg sync.WaitGroup
	for _, line := range []string{"filter os=linux", "clear filter", "exec true", "bg-once true", "recv a", "kill 1", "killall a", "filter"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 20 {
				if resp := runCLI(t, line); resp.Error != "" {
					t.Errorf("%v: %v", line, resp.Error)
				}
			}
		}()
	}
	wg.Wait()
}

func TestClientsAndResponses(t *testing.T) {
	socket := newRond(t)
	connect(t, socket, &guest{
		client: ron.Client{
			UUID: "u1", Arch: "amd64", OS: "linux", Hostname: "g", IPs: []string{"10.0.0.1"}, MACs: []string{"aa"},
			Processes: map[int]*ron.Process{7: {PID: 7, Command: []string{"sleep", "9"}}},
		},
		answer: func(c *ron.Command) *ron.Response {
			return &ron.Response{Stdout: fmt.Sprintf("out %v", c.ID), Stderr: "err"}
		},
	})

	resp := runCLIOK(t, "clients")
	if diff := cmp.Diff([][]string{{"u1", "amd64", "linux", "g", "[10.0.0.1]", "[aa]"}}, resp.Tabular); diff != "" {
		t.Errorf("clients (-want +got):\n%v", diff)
	}
	resp = runCLIOK(t, "processes")
	if diff := cmp.Diff([][]string{{"u1", "7", "[sleep 9]"}}, resp.Tabular); diff != "" {
		t.Errorf("processes (-want +got):\n%v", diff)
	}

	runCLIOK(t, "exec a")
	runCLIOK(t, "exec b")
	for _, id := range []int{1, 2} {
		// rond counts a response after it wrote all of its files
		polltest.Until(t, fmt.Sprintf("the response %v", id), func() bool { return len(rond.GetCommand(id).CheckedIn) == 1 })
	}

	resp = runCLIOK(t, "responses 2")
	if diff := cmp.Diff([][]string{{"2", "u1", "stderr", "err"}, {"2", "u1", "stdout", "out 2"}}, resp.Tabular); diff != "" {
		t.Errorf("responses 2 (-want +got):\n%v", diff)
	}
	if resp = runCLIOK(t, "responses"); len(resp.Tabular) != 4 {
		t.Errorf("responses = %q, want 4 rows", resp.Tabular)
	}
}

// Bug: responses gave an error when one command had no response, or when a client
// sent a file in a folder.
func TestResponsesFolders(t *testing.T) {
	newRond(t)
	runCLIOK(t, "exec a")
	runCLIOK(t, "recv /etc/hosts")
	for name, data := range map[string]string{"u1/etc/hosts": "localhost", "u1/etc/a/b": "deep", "u1/exitcode": "0", "u2/etc/hosts": ""} {
		write(t, filepath.Join(ron.RESPONSE_PATH, "2", name), data)
	}
	if err := os.Mkdir(filepath.Join(*f_path, ron.RESPONSE_PATH, "2", "u2", "empty"), 0755); err != nil {
		t.Fatal(err)
	}

	want := [][]string{{"2", "u1", "etc/a/b", "deep"}, {"2", "u1", "etc/hosts", "localhost"}, {"2", "u1", "exitcode", "0"}, {"2", "u2", "etc/hosts", ""}}
	for _, line := range []string{"responses", "responses 2"} {
		resp := runCLI(t, line)
		if resp.Error != "" {
			t.Errorf("%v: %v", line, resp.Error)
		} else if diff := cmp.Diff(want, resp.Tabular); diff != "" {
			t.Errorf("%v (-want +got):\n%v", line, diff)
		}
	}
}

// Bug: the rows of commands and responses had a random order.
func TestOrder(t *testing.T) {
	newRond(t)

	var want []string
	for i := 1; i <= 12; i++ {
		id := strconv.Itoa(i)
		want = append(want, id)
		runCLIOK(t, "exec a")
		write(t, filepath.Join(ron.RESPONSE_PATH, id, "u1", "stdout"), id)
	}

	for _, line := range []string{"commands", "responses"} {
		var got []string
		for _, row := range runCLIOK(t, line).Tabular {
			got = append(got, row[0])
		}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("IDs of %v (-want +got):\n%v", line, diff)
		}
	}
}

// Bug: after clear commands, the new command 1 showed the output of the old one.
func TestResponsesAfterClear(t *testing.T) {
	newRond(t)
	runCLIOK(t, "exec a")
	write(t, ron.RESPONSE_PATH+"/1/u1/stdout", "old")

	runCLIOK(t, "clear commands")
	runCLIOK(t, "exec b")
	if got := runCLIOK(t, "responses").Tabular; len(got) != 0 {
		t.Errorf("responses of the new command = %q, want none", got)
	}
}

// startCheckpoint runs checkpoint with a short interval.
func startCheckpoint(t *testing.T) <-chan string {
	t.Helper()

	old := checkpointInterval
	checkpointInterval = 10 * time.Millisecond
	t.Cleanup(func() { checkpointInterval = old })

	done := make(chan string, 1)
	go func() { done <- runCLI(t, "checkpoint").Error }()

	return done
}

func waitCheckpoint(t *testing.T, done <-chan string, want string) {
	t.Helper()

	polltest.Within(t, "checkpoint", func() {
		if got := <-done; got != want {
			t.Errorf("checkpoint: error = %q, want %q", got, want)
		}
	})
}

func TestCheckpoint(t *testing.T) {
	socket := newRond(t)
	release := make(chan struct{})
	connect(t, socket, &guest{client: ron.Client{UUID: "u1"}, answer: func(*ron.Command) *ron.Response {
		<-release
		return &ron.Response{}
	}})

	done := startCheckpoint(t)
	polltest.Until(t, "the command", func() bool { return rond.GetCommand(1) != nil })
	select {
	case <-done:
		t.Error("checkpoint ended before the client checked in")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	waitCheckpoint(t, done, "")
}

// checkpoint did not end when the number of clients changed, or when another
// user cleared the commands.
func TestCheckpointChanges(t *testing.T) {
	quiet := func(uuid string) *guest { return &guest{client: ron.Client{UUID: uuid}} }
	echo := func(uuid string) *guest {
		g := quiet(uuid)
		g.answer = func(*ron.Command) *ron.Response { return &ron.Response{} }
		return g
	}

	for _, tc := range []struct {
		name   string
		client func(string) *guest
		change func(t *testing.T, socket string, g *guest)
		want   string
	}{
		{"a client joins", quiet, func(t *testing.T, socket string, g *guest) {
			connect(t, socket, echo("u2"))
			polltest.Until(t, "the check-in of the new client", func() bool { return len(rond.GetCommand(1).CheckedIn) == 1 })
			g.report(t, &ron.Response{ID: 1})
		}, ""},
		{"a client leaves", quiet, func(t *testing.T, _ string, g *guest) { g.leave(t) }, "clients left and did not check in: u1"},
		{"clear commands", quiet, func(t *testing.T, _ string, _ *guest) {
			runCLIOK(t, "clear commands")
			// the new command has the same ID
			runCLIOK(t, "exec a")
		}, "command 1 was cleared"},
		{"clear commands, no new command", quiet, func(t *testing.T, _ string, _ *guest) {
			runCLIOK(t, "clear commands")
		}, "command 1 was cleared"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			socket := newRond(t)
			g := connect(t, socket, tc.client("u1"))

			done := startCheckpoint(t)
			polltest.Until(t, "the client has the command", func() bool { return len(g.got()) == 1 })
			tc.change(t, socket, g)
			waitCheckpoint(t, done, tc.want)
		})
	}
}

// When one client leaves, checkpoint still waits for the other one.
func TestCheckpointWaitsForRest(t *testing.T) {
	socket := newRond(t)
	u1 := connect(t, socket, &guest{client: ron.Client{UUID: "u1"}})
	u2 := connect(t, socket, &guest{client: ron.Client{UUID: "u2"}})

	done := startCheckpoint(t)
	polltest.Until(t, "the clients have the command", func() bool { return len(u1.got()) == 1 && len(u2.got()) == 1 })
	u1.leave(t)
	select {
	case got := <-done:
		t.Fatalf("checkpoint ended with %q before the second client checked in", got)
	case <-time.After(50 * time.Millisecond):
	}
	u2.report(t, &ron.Response{ID: 1})
	waitCheckpoint(t, done, "clients left and did not check in: u1")
}

// FuzzParseFilter checks that the filter has the value for its key and no other.
func FuzzParseFilter(f *testing.F) {
	for _, s := range []string{"", "uuid=A", "hostname=a=b", "ARCH=x", "os=linux", "ip=10.0.0.0/8", "mac=aa", "x=1", "x", "="} {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, s string) {
		got, err := parseFilter(s)
		key, value, ok := strings.Cut(s, "=")

		var want *ron.Filter
		switch strings.ToLower(key) {
		case "uuid":
			want = &ron.Filter{UUID: strings.ToLower(value)}
		case "hostname":
			want = &ron.Filter{Hostname: value}
		case "arch":
			want = &ron.Filter{Arch: value}
		case "os":
			want = &ron.Filter{OS: value}
		case "ip":
			want = &ron.Filter{IP: value}
		case "mac":
			want = &ron.Filter{MAC: value}
		default:
			ok = false
		}
		if !ok {
			want = nil
		}

		if wantErr := s != "" && !ok; (err != nil) != wantErr {
			t.Errorf("parseFilter(%q) = %v, want an error: %v", s, err, wantErr)
		}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("parseFilter(%q) (-want +got):\n%v", s, diff)
		}
	})
}

// FuzzSend checks that send posts only files in the folder of rond.
func FuzzSend(f *testing.F) {
	for _, s := range []string{"a", "*", "../*", "/etc/*", "d/../../*", "d/*/../a", "./a", "[", "", "../rond-other/a", "../rond-other/*"} {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, s string) {
		newRond(t)
		*f_path = filepath.Join(*f_path, "rond")
		for _, name := range []string{"a", "d/a", "../rond-other/a"} {
			write(t, name, "")
		}

		c, err := minicli.Compile("send a")
		if err != nil {
			t.Fatal(err)
		}
		c.StringArgs["file"] = s
		for range minicli.ProcessCommand(c) {
		}

		for _, cmd := range rond.GetCommands() {
			for _, name := range cmd.FilesSend {
				if _, err := os.Lstat(filepath.Join(*f_path, name)); err != nil || !filepath.IsLocal(name) {
					t.Errorf("send %q posts %q: %v", s, name, err)
				}
			}
		}
	})
}
