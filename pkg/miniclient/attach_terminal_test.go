// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package miniclient

import (
	"bytes"
	"flag"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/internal/testenv"
)

// attachBaseEnv holds the base folder that TestAttachHelper attaches to.
const attachBaseEnv = "MM_TEST_ATTACH_BASE"

// TestAttachHelper is the process that TestAttachTerminal starts on a terminal,
// because liner reads the file descriptors 0 and 1. In a normal run it does nothing.
func TestAttachHelper(t *testing.T) {
	base := os.Getenv(attachBaseEnv)
	if base == "" {
		return
	}

	mm, err := Dial(base)
	if err != nil {
		t.Fatal(err)
	}
	mm.Attach("lab")
	os.Exit(0)
}

// screen holds what a process writes to its terminal.
type screen struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *screen) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.buf.Write(p)
}

func (s *screen) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.buf.String()
}

// Ctrl-C drops the line, Tab asks minimega, and Ctrl-D ends only the client.
func TestAttachTerminal(t *testing.T) {
	fs := newFakeServer(t, serveCommands)

	cmd := exec.Command(os.Args[0], "-test.run=^TestAttachHelper$")
	cmd.Env = append(os.Environ(), attachBaseEnv+"="+fs.dir, "TERM=xterm")
	if dir := flag.Lookup("test.gocoverdir").Value.String(); dir != "" {
		cmd.Env = append(cmd.Env, "GOCOVERDIR="+dir)
	}
	term, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 24, Cols: 200})
	if err != nil {
		testenv.Skipf(t, "no pty: %v", err)
	}

	var out screen
	copied := make(chan struct{})
	go func() {
		defer close(copied)
		_, _ = io.Copy(&out, term)
	}()
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		_ = cmd.Wait()
	}()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-exited
		_ = term.Close()
		<-copied
	})

	// send waits for the text shown and types keys
	send := func(shown, keys string) {
		t.Helper()

		polltest.UntilWithin(t, "the terminal shows "+shown, 30*time.Second, func() bool { return strings.Contains(out.String(), shown) })
		if _, err := io.WriteString(term, keys); err != nil {
			t.Fatal(err)
		}
	}
	// liner shows the prompt before it turns off the signal of Ctrl-C, and the text after
	send("[lab]$ ", "lost")
	send("lost", "\x03")
	send("^C", "ec\t\t")
	send("ec2", "ho one\r")
	send(`ran: namespace "lab" echo one`, "\x04")
	polltest.UntilWithin(t, "Attach ends", 30*time.Second, func() bool {
		select {
		case <-exited:
			return true
		default:
			return false
		}
	})

	if code := cmd.ProcessState.ExitCode(); code != 0 {
		t.Errorf("exit status %d, want 0; terminal:\n%q", code, out.String())
	}
	// Bug: the suggestions were for the active namespace.
	want := []Request{{Suggest: `namespace "lab" ec`}, {Command: `namespace "lab" echo one`}}
	if diff := cmp.Diff(want, fs.requests()); diff != "" {
		t.Errorf("requests (-want +got):\n%s; terminal:\n%q", diff, out.String())
	}
}
