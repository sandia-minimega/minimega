// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"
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

// A status message is not the last response, and an end without one is an error.
func TestRunAll(t *testing.T) {
	status := miniclient.Response{Status: true, Rendered: "half"}
	for _, tc := range []struct {
		name string
		resp []miniclient.Response
		n    int
		err  error
	}{
		{"last", append([]miniclient.Response{status}, text("ok")...), 2, nil},
		{"status only", []miniclient.Response{status}, 1, errNoResponse},
		{"nothing", nil, 0, errNoResponse},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakeMinimega(t, func(string) []miniclient.Response { return tc.resp })

			got, err := runAll(&Command{Command: "a"})
			if len(got) != tc.n || !errors.Is(err, tc.err) {
				t.Errorf("runAll() = %v responses, %v, want %v, %v", len(got), err, tc.n, tc.err)
			}
		})
	}
}
