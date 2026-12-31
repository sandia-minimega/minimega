// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"pgregory.net/rapid"

	"github.com/sandia-minimega/minimega/v2/internal/iomeshage"
	"github.com/sandia-minimega/minimega/v2/internal/meshage"
	"github.com/sandia-minimega/minimega/v2/internal/miniplumber"
	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/internal/testenv"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	"github.com/sandia-minimega/minimega/v2/pkg/miniclient"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// sysTBase returns a new base folder. Its path is short, because it holds a socket.
func sysTBase(t *testing.T) string {
	t.Helper()

	base, err := os.MkdirTemp("", "mmsys")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(base) })

	return base
}

// sysTListener gives each error of errs and then the connections of the embedded listener.
type sysTListener struct {
	net.Listener
	errs  []error
	calls int
}

func (l *sysTListener) Accept() (net.Conn, error) {
	l.calls++
	if l.calls <= len(l.errs) {
		return nil, l.errs[l.calls-1]
	}
	return l.Listener.Accept()
}

// Bug: with no free file descriptor, the loop of the command socket used a full core.
func TestCommandSocketAcceptError(t *testing.T) {
	old := acceptRetryDelay
	acceptRetryDelay = 50 * time.Millisecond
	t.Cleanup(func() { acceptRetryDelay = old })
	logged := cliTLog(t)

	base := sysTBase(t)
	ln, err := net.Listen("unix", filepath.Join(base, "minimega"))
	if err != nil {
		t.Fatal(err)
	}
	l := &sysTListener{Listener: ln, errs: []error{syscall.EMFILE, syscall.EMFILE}}

	start := time.Now()
	done := make(chan struct{})
	go func() {
		defer close(done)
		commandSocketAccept(l)
	}()

	mm, err := miniclient.Dial(base)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for r := range mm.Run("echo hi") {
		got = append(got, r.Rendered)
	}
	if diff := cmp.Diff([]string{hostname + ": hi"}, got); diff != "" {
		t.Errorf("replies after the errors (-want +got):\n%s", diff)
	}
	if d := time.Since(start); d < 2*acceptRetryDelay {
		t.Errorf("two errors and a client took %v, want %v or longer", d, 2*acceptRetryDelay)
	}
	if n := logged("commandSocketStart: accept: too many open files"); n != 2 {
		t.Errorf("%d errors in the log, want 2", n)
	}
	mm.Close()
	waitStatusChans(t, 0)
	ln.Close()
	polltest.Within(t, "the accept loop", func() { <-done })
}

// Bug: a client that did not read its replies blocked the command and kept its locks.
func TestCommandSocketStoppedClient(t *testing.T) {
	testenv.RequireCommands(t, "touch")
	cliTActive(t, cliTNamespace(t, "socket-stopped"))
	done := filepath.Join(t.TempDir(), "done")
	// more lines than the channels on the way to the client can hold
	const n = 20
	file := cliTWrite(t, t.TempDir(), "x.mm", strings.Repeat("echo a\n", n-1)+"echo b\nshell touch "+done+"\n")

	c := newSocketClient(t)
	defer waitStatusChans(t, 0)
	defer c.c.Close()
	if err := c.enc.Encode(&miniclient.Request{Command: "read " + file}); err != nil {
		t.Fatal(err)
	}
	polltest.Until(t, "the last command of the file ran", func() bool { _, err := os.Stat(done); return err == nil })

	// the replies are complete and in order for a client that reads late
	want := append(slices.Repeat([]string{hostname + ": a"}, n-1), hostname+": b", "")
	if diff := cmp.Diff(want, sysTReplies(t, c)); diff != "" {
		t.Errorf("replies (-want +got):\n%s", diff)
	}
}

// The file data of "file stream" does not fill the memory for a slow client.
func TestQueueResponsesLimit(t *testing.T) {
	old := socketQueueLimit
	socketQueueLimit = 100
	t.Cleanup(func() { socketQueueLimit = old })

	for name, resp := range map[string]minicli.Response{
		"data": {Data: make([]byte, 40)},
		"text": {Response: strings.Repeat("a", 40), Flags: &minicli.Flags{}},
	} {
		t.Run(name, func(t *testing.T) {
			const n = 20
			in := make(chan minicli.Responses)
			var sent atomic.Int32
			go func() {
				defer close(in)
				for range n {
					in <- minicli.Responses{&resp}
					sent.Add(1)
				}
			}()

			out := queueResponses(in, false)
			polltest.Until(t, "the queue is full", func() bool { return sent.Load() == 3 })
			time.Sleep(20 * time.Millisecond)
			if got := sent.Load(); got != 3 {
				t.Errorf("the queue took %d responses with no reader, want 3", got)
			}

			got := 0
			polltest.Within(t, "the end of the responses", func() {
				for range out {
					got++
				}
			})
			if got != n {
				t.Errorf("%d responses, want %d", got, n)
			}
		})
	}
}

// sysTReplies returns the text of each reply to one request.
func sysTReplies(t *testing.T, c *socketClient) []string {
	t.Helper()

	c.c.SetReadDeadline(time.Now().Add(5 * time.Second))
	var got []string
	for more := true; more; {
		var r miniclient.Response
		if err := c.dec.Decode(&r); err != nil {
			t.Fatal(err)
		}
		got, more = append(got, r.Rendered), r.More
	}

	return got
}

// Bug: a reply that waited for its client had the format of a later line of the file.
func TestCommandSocketQueuedFormat(t *testing.T) {
	testenv.RequireCommands(t, "touch")
	cliTActive(t, cliTNamespace(t, "socket-format"))
	t.Cleanup(func() { runCmdOK(t, nil, ".annotate true") })
	done := filepath.Join(t.TempDir(), "done")
	// the replies "b" fill the channels on the way to the queue, so each "a" is in it
	const n = 20
	file := cliTWrite(t, t.TempDir(), "x.mm", ".annotate false\n"+strings.Repeat("echo a\n", n)+
		strings.Repeat("echo b\n", n)+".annotate true\nshell touch "+done+"\n")

	c := newSocketClient(t)
	defer waitStatusChans(t, 0)
	defer c.c.Close()
	if err := c.enc.Encode(&miniclient.Request{Command: "read " + file}); err != nil {
		t.Fatal(err)
	}
	polltest.Until(t, "the last command of the file ran", func() bool { _, err := os.Stat(done); return err == nil })

	got := sysTReplies(t, c)
	if want := 2*n + 3; len(got) != want {
		t.Fatalf("%d replies, want %d: %q", len(got), want, got)
	}
	if diff := cmp.Diff(slices.Repeat([]string{"a"}, n), got[1:n+1]); diff != "" {
		t.Errorf("replies after \".annotate false\" (-want +got):\n%s", diff)
	}
}

func TestCommandSocketReplies(t *testing.T) {
	cliTActive(t, cliTNamespace(t, "socket-replies"))
	useEmptyMesh(t)
	c := newSocketClient(t)
	defer waitStatusChans(t, 0)
	defer c.c.Close()
	c.c.SetReadDeadline(time.Now().Add(5 * time.Second))

	const both = "must specify either command or suggest"
	for _, tc := range []struct {
		req     miniclient.Request
		err     string
		text    string
		suggest []string
	}{
		{req: miniclient.Request{}, err: both},
		{req: miniclient.Request{Command: "echo x", Suggest: "ec"}, err: both},
		{req: miniclient.Request{Suggest: "vm conf"}, suggest: []string{"vm config "}},
		{req: miniclient.Request{Suggest: "sys-nosuch"}},
		{req: miniclient.Request{Command: "sys-nosuch"}, err: "invalid command: `sys-nosuch`"},
		{req: miniclient.Request{Command: "  "}},
		{req: miniclient.Request{Command: "# note"}},
		{req: miniclient.Request{Command: "echo x"}, text: hostname + ": x"},
		{req: miniclient.Request{Command: "echo x", TTY: true}, text: hostname + ": x"},
	} {
		if err := c.enc.Encode(&tc.req); err != nil {
			t.Fatal(err)
		}
		var r miniclient.Response
		if err := c.dec.Decode(&r); err != nil {
			t.Fatal(err)
		}
		var got string
		for _, r := range r.Resp {
			got += r.Error
		}
		if got != tc.err || r.Rendered != tc.text || r.More || r.Status || !cmp.Equal(r.Suggest, tc.suggest) {
			t.Errorf("%+v: got %+v (error %q), want %+v", tc.req, r, got, tc)
		}
	}
}

// A status message goes to the client while its command runs, before the reply.
func TestCommandSocketStatus(t *testing.T) {
	testenv.RequireCommands(t, "cat")
	cliTActive(t, cliTNamespace(t, "socket-status"))
	fifo := filepath.Join(t.TempDir(), "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	c := newSocketClient(t)
	defer waitStatusChans(t, 0)
	defer c.c.Close()
	if err := c.enc.Encode(&miniclient.Request{Command: "shell cat " + fifo}); err != nil {
		t.Fatal(err)
	}
	// the open returns when cat runs
	w, err := os.OpenFile(fifo, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	meshageStatusLock.RLock()
	for _, s := range meshageStatusChans {
		s <- "[peer]: 50%"
	}
	meshageStatusLock.RUnlock()

	c.c.SetReadDeadline(time.Now().Add(5 * time.Second))
	var r miniclient.Response
	if err := c.dec.Decode(&r); err != nil || !r.Status || r.Rendered != "[peer]: 50%" {
		t.Errorf("status = %+v, %v", r, err)
	}
	io.WriteString(w, "end")
	w.Close()
	r = miniclient.Response{}
	if err := c.dec.Decode(&r); err != nil || r.Status || r.Rendered != hostname+": end" {
		t.Errorf("reply = %+v, %v", r, err)
	}
}

func TestCommandSocketPlumb(t *testing.T) {
	old := plumber
	plumber = miniplumber.New(nil)
	t.Cleanup(func() { plumber = old })

	const pipe = "socket//plumb"
	other := plumber.NewReader(pipe)
	defer other.Close()

	c := newSocketClient(t)
	defer waitStatusChans(t, 0)
	defer c.c.Close()
	for _, v := range []any{&miniclient.Request{PlumbPipe: pipe}, "", "from the client\n"} {
		if err := c.enc.Encode(v); err != nil {
			t.Fatal(err)
		}
	}
	polltest.Within(t, "the line of the client", func() {
		if got := <-other.C; got != "from the client\n" {
			t.Errorf("other reader got %q", got)
		}
	})

	go func() {
		for {
			select {
			case <-other.Done:
				return
			case <-other.C:
			}
		}
	}()

	w := plumber.NewWriter(pipe)
	defer close(w)
	w <- "to the client\n"
	for got := ""; got != "to the client\n"; {
		c.c.SetReadDeadline(time.Now().Add(5 * time.Second))
		if err := c.dec.Decode(&got); err != nil {
			t.Fatal(err)
		}
	}
}

// A client that goes away before the last reply does not end the command, and the
// log names what is dropped.
func TestCommandSocketClientGone(t *testing.T) {
	testenv.RequireCommands(t, "cat", "touch")
	cliTActive(t, cliTNamespace(t, "socket-gone"))
	logs := nsTLog(t, log.INFO)
	done := filepath.Join(t.TempDir(), "done")
	// the first command waits until the client is gone
	gone := filepath.Join(t.TempDir(), "gone")
	if err := syscall.Mkfifo(gone, 0o600); err != nil {
		t.Fatal(err)
	}
	file := cliTWrite(t, t.TempDir(), "x.mm", "shell cat "+gone+"\necho a\necho b\nshell touch "+done+"\n")

	base := sysTBase(t)
	ln, err := net.Listen("unix", filepath.Join(base, "minimega"))
	if err != nil {
		t.Fatal(err)
	}
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		commandSocketAccept(ln)
	}()
	defer func() { ln.Close(); <-ended }()

	conn, err := net.Dial("unix", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	if err := json.NewEncoder(conn).Encode(&miniclient.Request{Command: "read " + file}); err != nil {
		t.Fatal(err)
	}
	conn.Close()
	if err := os.WriteFile(gone, nil, 0); err != nil {
		t.Fatal(err)
	}
	polltest.Until(t, "the last command of the file ran", func() bool { _, err := os.Stat(done); return err == nil })
	waitStatusChans(t, 0)
	for _, want := range []string{"dropping resp from " + hostname, "command client disconnected without waiting for responses"} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("log has no %q:\n%s", want, logs)
		}
	}
}

func TestCommandSocketBadJSON(t *testing.T) {
	logs := nsTLog(t, log.ERROR)
	c := newSocketClient(t)
	io.WriteString(c.c, "{]\n")
	waitStatusChans(t, 0)
	if _, err := c.c.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Errorf("read = %v, want the end", err)
	}
	if want := "invalid character ']'"; !strings.Contains(logs.String(), want) {
		t.Errorf("log = %q, want %q", logs, want)
	}
}

func TestCommandSocketRemove(t *testing.T) {
	old := *f_base
	*f_base = t.TempDir()
	t.Cleanup(func() { *f_base = old })
	path := cliTWrite(t, *f_base, "minimega", "")
	commandSocketRemove()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("socket: %v", err)
	}
}

// Each request gets one reply, in order, for each text.
func TestCommandSocketEcho(t *testing.T) {
	cliTActive(t, cliTNamespace(t, "socket-echo"))
	c := newSocketClient(t)
	defer waitStatusChans(t, 0)
	defer c.c.Close()

	rapid.Check(t, func(rt *rapid.T) {
		text := rapid.StringMatching(`[a-zA-Z0-9 é#<>&,.:;'/_-]{0,40}`).Draw(rt, "text")
		r := c.run(t, "echo "+quoteArg(text))
		if len(r.Resp) != 1 || r.Resp[0].Response != text {
			rt.Fatalf("echo of %q = %+v", text, r.Resp)
		}
	})
}

// sysTConn is a client that sends in and then closes its write side.
type sysTConn struct {
	net.Conn
	in  io.Reader
	out bytes.Buffer
}

func (c *sysTConn) Read(p []byte) (int, error)  { return c.in.Read(p) }
func (c *sysTConn) Write(p []byte) (int, error) { return c.out.Write(p) }
func (c *sysTConn) Close() error                { return nil }

// FuzzCommandSocketRequests sends any bytes that run no command. The handler
// gives one reply for each request that it can read, and ends.
func FuzzCommandSocketRequests(f *testing.F) {
	for _, s := range []string{
		`{}`, `{"Suggest":"vm conf"}{"Command":"nosuch"}`, `{"Command":"# x","TTY":true}`, `{"Suggest":"$P"}`,
		`{"Suggest":"\"/tm"}[]`, `"x"`, `{"Command":"echo \"x"}`, `{"Command":1}`,
	} {
		f.Add([]byte(s))
	}

	old := iom
	f.Cleanup(func() { iom = old })
	var err error
	if iom, err = iomeshage.New(f.TempDir(), &meshage.Node{}, "", false); err != nil {
		f.Fatal(err)
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		cliTActive(t, cliTNamespace(t, "socket-fuzz"))

		var want int
		for dec := json.NewDecoder(bytes.NewReader(data)); ; want++ {
			r, err := readLocalRequest(dec)
			if err != nil {
				break
			}
			if r.PlumbPipe != "" {
				t.Skip("attaches a pipe")
			}
			if cmd, err := minicli.Compile(minicli.ExpandAliases(r.Command)); err == nil && cmd != nil && !cmd.Nop {
				t.Skip("runs a command")
			}
		}

		c := &sysTConn{in: bytes.NewReader(data)}
		commandSocketHandle(c)

		got := 0
		for dec := json.NewDecoder(&c.out); ; got++ {
			var r miniclient.Response
			if err := dec.Decode(&r); err != nil {
				break
			}
		}
		if got != want {
			t.Errorf("%d replies for %d requests", got, want)
		}
	})
}
