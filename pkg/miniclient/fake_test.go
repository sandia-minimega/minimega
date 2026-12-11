// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package miniclient

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
)

// fakeServer serves the miniclient protocol on <dir>/minimega, as the command
// socket of cmd/minimega does. serve runs on its own goroutine for each
// connection and returns to close it. The cleanup closes the listener and
// every connection, and waits for every server goroutine.
type fakeServer struct {
	dir string
	ln  net.Listener

	wg         sync.WaitGroup
	acceptDone chan struct{}

	mu    sync.Mutex
	conns []net.Conn
	reqs  []Request // each Request that serve recorded, in order
	lines []string  // each pipe string that serve recorded, in order
}

func newFakeServer(t *testing.T, serve func(fs *fakeServer, c net.Conn, enc *json.Encoder, dec *json.Decoder)) *fakeServer {
	t.Helper()

	dir := t.TempDir()

	ln, err := net.Listen("unix", filepath.Join(dir, "minimega"))
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	fs := &fakeServer{dir: dir, ln: ln, acceptDone: make(chan struct{})}

	fs.wg.Add(1)

	go func() {
		defer fs.wg.Done()

		for {
			c, err := ln.Accept()
			if err != nil {
				close(fs.acceptDone)

				return
			}

			fs.mu.Lock()
			fs.conns = append(fs.conns, c)
			fs.mu.Unlock()

			fs.wg.Add(1)

			go func() {
				defer fs.wg.Done()
				defer c.Close()

				serve(fs, c, json.NewEncoder(c), json.NewDecoder(c))
			}()
		}
	}()

	t.Cleanup(func() {
		ln.Close()
		<-fs.acceptDone

		fs.mu.Lock()
		for _, c := range fs.conns {
			c.Close()
		}
		fs.mu.Unlock()

		polltest.Within(t, "the fake server to stop", fs.wg.Wait)
	})

	return fs
}

func (fs *fakeServer) record(r Request) {
	fs.mu.Lock()
	defer fs.mu.Unlock()

	fs.reqs = append(fs.reqs, r)
}

func (fs *fakeServer) recordLine(s string) {
	fs.mu.Lock()
	defer fs.mu.Unlock()

	fs.lines = append(fs.lines, s)
}

// requests returns a copy of the recorded requests.
func (fs *fakeServer) requests() []Request {
	fs.mu.Lock()
	defer fs.mu.Unlock()

	return append([]Request(nil), fs.reqs...)
}

// pipeLines returns a copy of the recorded pipe strings.
func (fs *fakeServer) pipeLines() []string {
	fs.mu.Lock()
	defer fs.mu.Unlock()

	return append([]string(nil), fs.lines...)
}

// dial dials fs and closes the client when the test ends.
func dial(t *testing.T, fs *fakeServer) *Conn {
	t.Helper()

	mm, err := Dial(fs.dir)
	if err != nil {
		t.Fatalf("Dial(%q): %v", fs.dir, err)
	}

	t.Cleanup(func() { mm.Close() })

	return mm
}

// pipeServer returns a serve function for a pipe client. It records the
// first Request and runs script, which returns false to hang up. Then it
// records each pipe string until the connection ends.
func pipeServer(script func(enc *json.Encoder) bool) func(*fakeServer, net.Conn, *json.Encoder, *json.Decoder) {
	return func(fs *fakeServer, _ net.Conn, enc *json.Encoder, dec *json.Decoder) {
		var req Request
		if dec.Decode(&req) != nil {
			return
		}

		fs.record(req)

		if script != nil && !script(enc) {
			return
		}

		for {
			var s string
			if dec.Decode(&s) != nil {
				return
			}

			fs.recordLine(s)
		}
	}
}

// openPipes returns the pipe inodes that the fds of this process point to, as
// /proc/self/fd shows them. An fd that closes during the scan is skipped.
func openPipes(t *testing.T) map[string]bool {
	t.Helper()

	const fdDir = "/proc/self/fd"

	ents, err := os.ReadDir(fdDir)
	if err != nil {
		t.Fatalf("read %v: %v", fdDir, err)
	}

	pipes := map[string]bool{}
	for _, e := range ents {
		target, err := os.Readlink(filepath.Join(fdDir, e.Name()))
		if err == nil && strings.HasPrefix(target, "pipe:") {
			pipes[target] = true
		}
	}

	return pipes
}

// newPipes returns each pipe inode in openPipes that is not in before.
func newPipes(t *testing.T, before map[string]bool) []string {
	t.Helper()

	var added []string
	for p := range openPipes(t) {
		if !before[p] {
			added = append(added, p)
		}
	}

	return added
}

// fileClosed reports whether the *os.File behind r is closed. Goroutine 1 of
// Pipe closes rr only when it returns. A read of zero bytes neither blocks nor
// consumes data, and it is the os.File call that reports a closed file as
// os.ErrClosed.
func fileClosed(r io.Reader) bool {
	_, err := r.(*os.File).Read(nil)

	return errors.Is(err, os.ErrClosed)
}

func echoReply(cmd string) Response {
	return Response{Resp: minicli.Responses{{Host: "h", Response: cmd}}, Rendered: "ran: " + cmd}
}

var moreReplies = []Response{
	{Resp: minicli.Responses{{Host: "h1", Response: "one"}}, Rendered: "one", More: true},
	{Resp: minicli.Responses{{Host: "h2", Response: "two"}}, Rendered: "two"},
}

var statusReplies = []Response{
	{Rendered: "working", Status: true},
	{Resp: minicli.Responses{{Host: "h", Response: "done"}}, Rendered: "done"},
}

var errorReply = Response{Resp: minicli.Responses{{Host: "h", Error: "boom"}}}

// serveCommands is the scripted command server. It records each Request and
// replies by the command or suggest text: "die" hangs up, "garbage" gets a
// reply that does not decode, "more", "status", and "error" get their
// package values, a suggest request gets two suggestions, and any other
// command gets echoReply.
func serveCommands(fs *fakeServer, c net.Conn, enc *json.Encoder, dec *json.Decoder) {
	for {
		var req Request
		if dec.Decode(&req) != nil {
			return
		}

		fs.record(req)

		var replies []Response

		switch {
		case req.Command == "die" || req.Suggest == "die":
			return
		case req.Command == "garbage" || req.Suggest == "garbage":
			if _, err := io.WriteString(c, `{"Resp": 5}`+"\n"); err != nil {
				return
			}

			continue
		case req.Suggest != "":
			replies = []Response{{Suggest: []string{req.Suggest + "1", req.Suggest + "2"}}}
		case req.Command == "more":
			replies = moreReplies
		case req.Command == "status":
			replies = statusReplies
		case req.Command == "error":
			replies = []Response{errorReply}
		default:
			replies = []Response{echoReply(req.Command)}
		}

		for _, r := range replies {
			if enc.Encode(r) != nil {
				return
			}
		}
	}
}

// captureOutput runs fn with os.Stdout and os.Stderr on pipes and returns what
// fn wrote to each. A reader goroutine drains each pipe while fn runs, and a
// defer restores both variables and closes the write ends, also when fn fails
// the test.
func captureOutput(t *testing.T, fn func()) (stdout, stderr string) {
	t.Helper()

	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}

	errR, errW, err := os.Pipe()
	if err != nil {
		outR.Close()
		outW.Close()
		t.Fatalf("pipe: %v", err)
	}

	var (
		wg             sync.WaitGroup
		outBuf, errBuf bytes.Buffer
	)

	wg.Add(2)

	go func() {
		defer wg.Done()

		_, _ = io.Copy(&outBuf, outR)
	}()

	go func() {
		defer wg.Done()

		_, _ = io.Copy(&errBuf, errR)
	}()

	defer func() {
		wg.Wait()
		outR.Close()
		errR.Close()

		stdout, stderr = outBuf.String(), errBuf.String()
	}()

	oldOut, oldErr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = outW, errW

	defer func() {
		os.Stdout, os.Stderr = oldOut, oldErr
		outW.Close()
		errW.Close()
	}()

	fn()

	return "", ""
}

// withStdin makes os.Stdin the read end of a pipe that holds input and then
// EOF, until the test ends.
func withStdin(t *testing.T, input string) {
	t.Helper()

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}

	_, err = io.WriteString(w, input)
	w.Close()

	if err != nil {
		r.Close()
		t.Fatalf("write stdin: %v", err)
	}

	old := os.Stdin
	os.Stdin = r

	t.Cleanup(func() {
		os.Stdin = old
		r.Close()
	})
}

// pageRecorder is a minipager.Pager that records each page under a mutex.
type pageRecorder struct {
	mu    sync.Mutex
	pages []string
}

func (p *pageRecorder) Page(output string) {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.pages = append(p.pages, output)
}

// got returns a copy of the recorded pages.
func (p *pageRecorder) got() []string {
	p.mu.Lock()
	defer p.mu.Unlock()

	return append([]string(nil), p.pages...)
}
