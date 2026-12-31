// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package miniclient

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"os"
	"sync"
	"testing"

	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
)

// fakeServer is a minimega stand-in that records each Request of its client.
type fakeServer struct {
	dir string

	mu   sync.Mutex
	reqs []Request
}

func newFakeServer(t *testing.T, handler func(fs *fakeServer, enc *json.Encoder, dec *json.Decoder)) *fakeServer {
	t.Helper()

	fs := &fakeServer{}
	fs.dir = serve(t, func(_ *net.UnixConn, enc *json.Encoder, dec *json.Decoder) { handler(fs, enc, dec) })

	return fs
}

func (fs *fakeServer) record(r Request) {
	fs.mu.Lock()
	defer fs.mu.Unlock()

	fs.reqs = append(fs.reqs, r)
}

// requests returns a copy of the recorded requests.
func (fs *fakeServer) requests() []Request {
	fs.mu.Lock()
	defer fs.mu.Unlock()

	return append([]Request(nil), fs.reqs...)
}

// serveCommands answers each command and each suggest request. It hangs up on
// the command "die".
func serveCommands(fs *fakeServer, enc *json.Encoder, dec *json.Decoder) {
	for {
		var req Request
		if dec.Decode(&req) != nil {
			return
		}

		fs.record(req)

		reply := Response{Resp: minicli.Responses{{Host: "h", Response: req.Command}}, Rendered: "ran: " + req.Command}
		if req.Command == "die" {
			return
		} else if req.Suggest != "" {
			reply = Response{Suggest: []string{req.Suggest + "1", req.Suggest + "2"}}
		}

		if enc.Encode(reply) != nil {
			return
		}
	}
}

// captureOutput runs fn with os.Stdout and os.Stderr on pipes and returns what
// fn wrote to each. Both are restored even when fn fails the test.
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
