// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package minicli

import (
	"strings"
	"sync"
	"testing"
)

// Commands that ran at the same time changed the history without a lock.
func TestHistoryConcurrent(t *testing.T) {
	const n = 20

	var running sync.WaitGroup
	running.Add(n)

	isolate(t, &Handler{
		Patterns: []string{"go <n>"},
		Call: func(*Command, chan<- Responses) {
			running.Done()
			running.Wait()
		},
	})

	var cmds []*Command
	for i := range n {
		cmds = append(cmds, MustCompilef("go %d", i))
	}

	var readers sync.WaitGroup
	for _, c := range cmds {
		readers.Add(1)

		go func() {
			defer readers.Done()

			for range ProcessCommand(c) {
			}

			_ = History()
		}()
	}

	readers.Wait()

	if got := len(strings.Split(History(), "\n")); got != n {
		t.Errorf("the history has %d lines, want %d:\n%s", got, n, History())
	}
}
