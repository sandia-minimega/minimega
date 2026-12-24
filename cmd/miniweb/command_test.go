// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"
	"runtime/debug"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	"github.com/sandia-minimega/minimega/v2/pkg/miniclient"
)

// registerPatterns adds the patterns that the tests of quoted commands use.
var registerPatterns = sync.OnceFunc(func() {
	for _, pattern := range []string{"namespace <name> (command)", "ns <run,> (command)", "file <list,> <path>", "file <stream,> <path>", "test <arg>"} {
		minicli.MustRegister(&minicli.Handler{
			Patterns: []string{pattern},
			Call:     func(*minicli.Command, chan<- minicli.Responses) {},
		})
	}
})

// FuzzCommand checks that minimega reads the namespace, a filter, and an argument
// as miniweb got them. An escape that minicli does not read, such as \u00a0, made
// each command for that name fail.
func FuzzCommand(f *testing.F) {
	for _, s := range []string{"a", "a b", `a"b\c`, "a\u00a0b", "\x07", "tab\tnew\nline\r", "#a", "'", "\u200b", "[1-3],all"} {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, s string) {
		if !utf8.ValidString(s) || s == "" {
			t.Skip("minicli reads only valid text")
		}
		registerPatterns()

		c := &Command{Command: "test " + quote(s), Filters: []string{"name=" + quote(s)}, Columns: []string{s}, Namespace: s}
		cmd, err := minicli.Compile(c.String())
		if err != nil {
			t.Fatalf("minicli refuses %q: %v", c, err)
		}

		// .record, .preprocess, namespace, .columns, .filter, test
		ns := cmd.Subcommand.Subcommand
		filter := ns.Subcommand.Subcommand
		got := []string{ns.StringArgs["name"], filter.StringArgs["filter"], filter.Subcommand.StringArgs["arg"]}
		if diff := cmp.Diff([]string{s, "name=" + s, s}, got); diff != "" {
			t.Errorf("command %q (-want +got):\n%v", c, diff)
		}
	})
}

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

// Each command has a connection of its own, and run must close it.
func TestRunClosesConnection(t *testing.T) {
	// the garbage collector also closes a connection that nothing uses
	percent := debug.SetGCPercent(-1)
	t.Cleanup(func() { debug.SetGCPercent(percent) })

	f := fakeMinimega(t, vmTable)
	if _, err := runAll(&Command{Command: "a"}); err != nil {
		t.Fatal(err)
	}
	polltest.Until(t, "the connection is closed", func() bool { return f.openConns() == 0 })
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
