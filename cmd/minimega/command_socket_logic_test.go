// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"net"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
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
