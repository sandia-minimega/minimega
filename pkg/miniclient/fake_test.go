// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package miniclient

import (
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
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

// fileClosed reports whether the *os.File behind r is closed. Goroutine 1 of
// Pipe closes rr only when it returns. A read of zero bytes neither blocks nor
// consumes data, and it is the os.File call that reports a closed file as
// os.ErrClosed.
func fileClosed(r io.Reader) bool {
	_, err := r.(*os.File).Read(nil)

	return errors.Is(err, os.ErrClosed)
}
