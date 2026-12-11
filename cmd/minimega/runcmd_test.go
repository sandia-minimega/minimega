// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
)

// runCmd runs cmd as the command socket does: it expands aliases, compiles the
// line, and sends the command through runCommands, so the preprocessor and the
// handler wrappers run. With a nil ns the command runs in the namespace that
// is active at that time, which another test can leave set, so a test that
// depends on the namespace must pass one. A non-nil ns must be registered with
// addTestNamespace, and the command runs in it. runCmd returns the responses
// of all hosts in the order they arrive. It fails the test when cmd does not
// compile or is empty. It does not look at response errors.
func runCmd(t testing.TB, ns *Namespace, cmd string) minicli.Responses {
	t.Helper()

	if ns != nil {
		registered := false
		for _, n := range allNamespaces() {
			if n == ns {
				registered = true
			}
		}

		if !registered {
			t.Fatalf("namespace %q is not registered; call addTestNamespace first", ns.Name)
		}
	}

	c, err := minicli.Compile(minicli.ExpandAliases(cmd))
	if err != nil {
		t.Fatalf("%q does not compile: %v", cmd, err)
	}
	if c == nil {
		t.Fatalf("%q is empty", cmd)
	}

	if hasCommand(c, "read") {
		c.SetRecord(false)
	}
	if ns != nil {
		c.SetNamespace(ns.Name)
	}

	var resps minicli.Responses
	for r := range runCommands(c) {
		resps = append(resps, r...)
	}

	return resps
}

// runCmdOK is runCmd that also fails the test when a response has an error.
func runCmdOK(t testing.TB, ns *Namespace, cmd string) minicli.Responses {
	t.Helper()

	resps := runCmd(t, ns, cmd)
	for _, r := range resps {
		if r.Error != "" {
			t.Fatalf("%q failed on %v: %v", cmd, r.Host, r.Error)
		}
	}

	return resps
}

// runCmdErr is runCmd that returns the first response error, and fails the
// test when no response has one.
func runCmdErr(t testing.TB, ns *Namespace, cmd string) string {
	t.Helper()

	for _, r := range runCmd(t, ns, cmd) {
		if r.Error != "" {
			return r.Error
		}
	}

	t.Fatalf("%q succeeded, want an error", cmd)
	return ""
}

// fatalRecorder is a testing.TB whose Fatalf records the message and ends the
// goroutine, so a test can check the failure paths of a helper.
type fatalRecorder struct {
	testing.TB
	fatal string
}

func (r *fatalRecorder) Helper() {}

func (r *fatalRecorder) Fatalf(format string, args ...any) {
	r.fatal = fmt.Sprintf(format, args...)
	runtime.Goexit()
}

// recordFatal runs fn with a fatalRecorder on a new goroutine and returns the
// result of fn and the fatal message.
func recordFatal(t *testing.T, fn func(tb testing.TB) string) (got, fatal string) {
	t.Helper()

	r := &fatalRecorder{TB: t}
	done := make(chan struct{})
	go func() {
		defer close(done)
		got = fn(r)
	}()
	<-done

	return got, r.fatal
}

func TestRunCmd(t *testing.T) {
	ns := &Namespace{Name: "runcmd-test", Hosts: map[string]bool{}, Bridges: map[string]uint32{}}
	addTestNamespace(t, ns)

	const delBridgeErr = "bridge is not associated with namespace"

	for _, tc := range []struct {
		name      string
		run       func(tb testing.TB) string
		want      string
		wantFatal string
	}{
		{
			name: "echo",
			run: func(tb testing.TB) string {
				r := runCmd(tb, nil, "echo hello world")
				return fmt.Sprintf("%d %s %s", len(r), r[0].Host, r[0].Response)
			},
			want: fmt.Sprintf("1 %s hello world", hostname),
		},
		{
			name: "response error is returned",
			run: func(tb testing.TB) string {
				return runCmd(tb, ns, "ns del-bridge missing")[0].Error
			},
			want: delBridgeErr,
		},
		{
			name: "does not compile",
			run: func(tb testing.TB) string {
				runCmd(tb, nil, "no-such-command")
				return ""
			},
			wantFatal: fmt.Sprintf("%q does not compile: invalid command: %s", "no-such-command", "`no-such-command`"),
		},
		{
			name: "empty",
			run: func(tb testing.TB) string {
				runCmd(tb, nil, "")
				return ""
			},
			wantFatal: `"" is empty`,
		},
		{
			name: "unregistered namespace",
			run: func(tb testing.TB) string {
				runCmd(tb, &Namespace{Name: "runcmd-unregistered"}, "echo x")
				return ""
			},
			wantFatal: `namespace "runcmd-unregistered" is not registered; call addTestNamespace first`,
		},
		{
			name: "OK in namespace",
			run: func(tb testing.TB) string {
				return runCmdOK(tb, ns, "echo x")[0].Response
			},
			want: "x",
		},
		{
			name: "OK fails on error",
			run: func(tb testing.TB) string {
				runCmdOK(tb, ns, "ns del-bridge missing")
				return ""
			},
			wantFatal: fmt.Sprintf("%q failed on %v: %s", "ns del-bridge missing", hostname, delBridgeErr),
		},
		{
			name: "Err returns error",
			run: func(tb testing.TB) string {
				return runCmdErr(tb, ns, "ns del-bridge missing")
			},
			want: delBridgeErr,
		},
		{
			name: "Err fails on success",
			run: func(tb testing.TB) string {
				return runCmdErr(tb, nil, "echo x")
			},
			wantFatal: `"echo x" succeeded, want an error`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, fatal := recordFatal(t, tc.run)
			if got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
			if fatal != tc.wantFatal {
				t.Errorf("fatal: got %q, want %q", fatal, tc.wantFatal)
			}
		})
	}

	for _, n := range allNamespaces() {
		if n.Name == "runcmd-unregistered" {
			t.Errorf("runCmd created the unregistered namespace %q", n.Name)
		}
	}
}

func TestRunCmdAlias(t *testing.T) {
	const alias = "runcmd-alias"

	t.Cleanup(func() {
		runCmdOK(t, nil, ".unalias "+alias)
	})
	runCmdOK(t, nil, ".alias "+alias+"=echo")

	r := runCmdOK(t, nil, alias+" hello alias")
	if len(r) != 1 {
		t.Fatalf("got %v responses, want 1", len(r))
	}
	if r[0].Response != "hello alias" {
		t.Errorf("got %q, want %q", r[0].Response, "hello alias")
	}
}

func TestRunCmdRecord(t *testing.T) {
	ns := &Namespace{Name: "runcmd-record-test", Hosts: map[string]bool{}, Bridges: map[string]uint32{}}
	addTestNamespace(t, ns)

	file := filepath.Join(t.TempDir(), "empty.mm")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name   string
		cmd    string
		record bool
	}{
		{name: "read is not recorded", cmd: "read " + file},
		{name: "echo is recorded", cmd: "echo runcmd-record", record: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// start from an empty history, which has a length limit
			minicli.ClearHistory()
			runCmdOK(t, ns, tc.cmd)

			want := ""
			if tc.record {
				want = tc.cmd
			}
			if got := minicli.History(); got != want {
				t.Errorf("history after %q: got %q, want %q", tc.cmd, got, want)
			}
		})
	}
}
