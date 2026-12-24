// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"strings"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/pkg/miniclient"
)

// One slow command blocked each other request.
func TestRunDuringSlowCommand(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	fakeMinimega(t, func(cmd string) []miniclient.Response {
		if strings.HasSuffix(cmd, "slow") {
			close(started)
			<-release
		}
		return text("done")
	})

	start := func(cmd string) <-chan string {
		out := make(chan string, 1)
		go func() {
			var got string
			for resp := range run(&Command{Command: cmd}) {
				got += resp.Rendered
			}
			out <- got
		}()
		return out
	}

	slow := start("slow")
	<-started

	select {
	case got := <-start("fast"):
		if got != "done" {
			t.Errorf("fast command = %q, want done", got)
		}
	case <-time.After(2 * time.Second):
		t.Error("a command waits for a slow one")
	}

	close(release)
	polltest.Within(t, "the slow command", func() {
		if got := <-slow; got != "done" {
			t.Errorf("slow command = %q, want done", got)
		}
	})
}
