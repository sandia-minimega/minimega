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
