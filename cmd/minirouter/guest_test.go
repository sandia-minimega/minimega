// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-cmp/cmp"
	"pgregory.net/rapid"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// syncBuffer is a log output that more than one goroutine can write.
type syncBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

// take returns the text since the last call.
func (b *syncBuffer) take() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	defer b.buf.Reset()

	return b.buf.String()
}

// setVar sets a variable for the rest of the test.
func setVar[T any](t testing.TB, p *T, v T) {
	t.Helper()

	old := *p
	t.Cleanup(func() { *p = old })
	*p = v
}

// newGuest gives the test a router with no state, config files of its own, and
// the interfaces eth0 and eth1. It returns the errors that minirouter logs.
func newGuest(t testing.TB) *syncBuffer {
	t.Helper()

	dir := t.TempDir()
	setVar(t, f_path, dir)
	setVar(t, &DNSMASQ_CONFIG, filepath.Join(dir, "dnsmasq.conf"))
	setVar(t, &BIRD_CONFIG, filepath.Join(dir, "bird.conf"))
	setVar(t, &BIRD6_CONFIG, filepath.Join(dir, "bird6.conf"))
	setVar(t, &IPs, map[int][]string{})
	setVar(t, &birdID, "9.9.9.9")
	setVar(t, &birdData, nil)
	setVar(t, &dnsmasqData, nil)
	setVar(t, &sysClassNet, fakeSysClassNet(t, map[string]string{"lo": "772", "eth0": "1", "eth1": "1"}))
	t.Cleanup(func() {
		for _, d := range []**daemon{&dnsmasqDaemon, &birdDaemon, &bird6Daemon} {
			(*d).stop()
			*d = nil
		}
	})

	logs := new(syncBuffer)
	log.AddLogger("guest", logs, log.ERROR, false)
	t.Cleanup(func() { log.DelLogger("guest") })

	command(t, "bird flush")
	command(t, "dnsmasq flush")

	return logs
}

// command runs a command line on the goroutine of the test, and checks that it
// replies one time, because the command socket waits for the reply.
// minicli.ProcessString runs it on a new goroutine, which is not in the network
// namespace of testenv.NetNS.
func command(t rapid.TB, line string) {
	t.Helper()

	c, err := minicli.Compile(line)
	if err != nil {
		t.Fatal(err)
	}
	r := make(chan minicli.Responses, 2)
	c.Call(c, r)
	if len(r) != 1 {
		t.Errorf("%q: %d replies, want 1", line, len(r))
	}
}

// commands runs each line of a config.
func commands(t rapid.TB, lines string) {
	t.Helper()

	for _, l := range strings.Split(strings.TrimSpace(lines), "\n") {
		command(t, l)
	}
}

// fakeProgram logs its arguments. It prints FAKE_OUTPUT and fails when they
// match the shell pattern FAKE_FAIL. A daemon then waits for its end.
const fakeProgram = `#!/bin/sh
line="${0##*/} $*"
echo "$line" >> '%v'
case "$line" in $FAKE_FAIL) echo "${FAKE_OUTPUT-it failed}"; exit 1 ;; esac
case "$line" in "dnsmasq "* | "bird "* | "bird6 "*) exec /bin/sleep 60 ;; esac
`

// fakePrograms makes these programs the only ones on PATH. The result returns
// the command lines since the last call.
func fakePrograms(t testing.TB, names ...string) func() []string {
	t.Helper()

	dir := t.TempDir()
	calls := filepath.Join(dir, "calls.log")
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(fmt.Sprintf(fakeProgram, calls)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
	t.Setenv("FAKE_FAIL", "")

	seen := 0

	return func() []string {
		t.Helper()

		b, err := os.ReadFile(calls)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		lines := strings.Split(string(b), "\n")
		lines = lines[:len(lines)-1]
		res := slices.Clip(lines[seen:])
		seen = len(lines)
		if len(res) == 0 {
			return nil
		}

		return res
	}
}

// wantLog checks that the log since the last call has this text, or is empty
// for "".
func wantLog(t testing.TB, logs *syncBuffer, want string) {
	t.Helper()

	if got := logs.take(); !strings.Contains(got, want) || want == "" && got != "" {
		t.Errorf("log = %q, want %q", got, want)
	}
}

// waitLog waits until the log has this text.
func waitLog(t testing.TB, logs *syncBuffer, want string) {
	t.Helper()

	polltest.Until(t, fmt.Sprintf("the log has %q", want), func() bool {
		return strings.Contains(logs.String(), want)
	})
}

// waitCalls waits until the fake programs ran with these command lines, in any
// order, because a daemon logs its command line after minirouter started it.
func waitCalls(t testing.TB, calls func() []string, want []string) {
	t.Helper()

	var got []string
	polltest.Until(t, fmt.Sprintf("the programs %q run", want), func() bool {
		got = append(got, calls()...)
		return len(got) >= len(want)
	})
	if d := cmp.Diff(want, slices.Sorted(slices.Values(got))); d != "" {
		t.Errorf("programs (-want +got):\n%s", d)
	}
}
