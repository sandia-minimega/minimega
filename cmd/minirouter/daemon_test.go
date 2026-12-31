// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/internal/testenv"
)

// tool puts a shell script with the name of a program first on PATH.
func tool(t *testing.T, name, script string) {
	t.Helper()

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
}

// Bug: a program that refused its config ended, and nothing reported it.
func TestDaemonEnds(t *testing.T) {
	logs := newGuest(t)

	tool(t, "dnsmasq", "echo 'bad option at line 3' >&2; exit 1")
	command(t, "dnsmasq commit")
	waitLog(t, logs, "dnsmasq ended: exit status 1: bad option at line 3")

	// the reason can be on stdout too
	logs.take()
	tool(t, "dnsmasq", "echo 'no such user'; exit 2")
	command(t, "dnsmasq commit")
	waitLog(t, logs, "dnsmasq ended: exit status 2: no such user")

	// the next commit starts it again
	logs.take()
	tool(t, "dnsmasq", "exec sleep 60")
	command(t, "dnsmasq commit")
	command(t, "dnsmasq commit")
	wantLog(t, logs, "")
	d := dnsmasqDaemon
	d.stop()
	if got := d.cmd.ProcessState.String(); got != "signal: killed" {
		t.Errorf("the program that minirouter stops ended with %v", got)
	}
	wantLog(t, logs, "")

	// a commit after a failed start does not use the program that is gone
	t.Setenv("PATH", t.TempDir())
	command(t, "dnsmasq commit")
	wantLog(t, logs, `exec: "dnsmasq": executable file not found in $PATH`)
	if dnsmasqDaemon != nil {
		t.Error("minirouter has a program that did not start")
	}
	command(t, "dnsmasq commit")
}

// A child that keeps the output open, as a dnsmasq process for a TCP query
// does, does not block the next commit.
func TestDaemonChildKeepsOutput(t *testing.T) {
	newGuest(t)

	pid := filepath.Join(t.TempDir(), "pid")
	tool(t, "dnsmasq", "sleep 60 & echo $! > "+pid+"; exec sleep 60")
	command(t, "dnsmasq commit")
	var child int
	polltest.Until(t, "the child runs", func() bool {
		b, _ := os.ReadFile(pid)
		n, err := fmt.Sscan(string(b), &child)
		return n == 1 && err == nil
	})
	t.Cleanup(func() { syscall.Kill(child, syscall.SIGKILL) })

	tool(t, "dnsmasq", "exec sleep 60")
	polltest.Within(t, "the next commit", func() { command(t, "dnsmasq commit") })
}

func TestTail(t *testing.T) {
	var out tail
	for _, s := range []string{strings.Repeat("a", daemonOutput), "b", strings.Repeat("c", 10)} {
		if n, err := out.Write([]byte(s)); n != len(s) || err != nil {
			t.Errorf("Write() = %v, %v, want %v", n, err, len(s))
		}
	}
	if d := cmp.Diff(strings.Repeat("a", daemonOutput-11)+"b"+strings.Repeat("c", 10), string(out)); d != "" {
		t.Errorf("output (-want +got):\n%s", d)
	}
}

// The log has the text of the real programs, which write it before they start
// their own log.
func TestDaemonRealErrors(t *testing.T) {
	testenv.RequireCommands(t, "dnsmasq")
	logs := newGuest(t)

	command(t, `dnsmasq custom "nosuch=1"`)
	dnsmasqConfig()
	// the real program reads the file that -C names, and not the one of the host
	dnsmasqDaemon = restartDaemon(nil, "dnsmasq", "-k", "-C", DNSMASQ_CONFIG)
	waitLog(t, logs, "dnsmasq ended: exit status 1: ")
	if got := logs.String(); !strings.Contains(got, "bad option at line") {
		t.Errorf("log = %q", got)
	}
}
