// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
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

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/internal/testenv"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	"github.com/sandia-minimega/minimega/v2/pkg/miniclient"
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
