// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
)

// A script with a namespace name that is not valid ended the daemon, or left a
// namespace with that name.
func TestReadInvalidNamespace(t *testing.T) {
	cliTFresh(t)
	ns := cliTNamespace(t, "read-invalid-ns")
	nameErr := "|" + validNameErr.Error()

	for _, tc := range []struct {
		name string
		want []string
	}{
		{"a b", []string{nameErr, nameErr}},
		{"a/b", []string{nameErr, nameErr}},
		{"a\u00a0b", []string{nameErr, "|f.mm:2 unexpected escaped character: u"}},
	} {
		got := cliTFlat(cliTRead(t, ns, "namespace \""+tc.name+"\"\necho one\n"))
		if diff := cmp.Diff(tc.want, got); diff != "" {
			t.Errorf("name %q: responses (-want +got):\n%s", tc.name, diff)
		}

		for _, n := range allNamespaces() {
			if n.Name == tc.name {
				t.Errorf("read created the namespace %q", tc.name)
			}
		}
	}
}

// Parallel starts and stops of the CPU profile were a data race, which could
// end the daemon.
func TestDebugCPUParallel(t *testing.T) {
	cliTFiles(t)
	ns := cliTNamespace(t, "debug-cpu-parallel")

	cliTParallel(5, func(i int) {
		runCmd(t, ns, fmt.Sprintf("debug cpu start c%d", i))
	}, func(int) {
		runCmd(t, ns, "debug cpu stop")
	})

	// fails when the last of the parallel commands was a stop
	runCmd(t, ns, "debug cpu stop")

	cpuProfileLock.Lock()
	defer cpuProfileLock.Unlock()

	if cpuProfileOut != nil {
		t.Error("the CPU profile is still open after the last stop")
	}
}

// "debug" reported success for a profile that it did not write, and an empty
// file name left a CPU profile that no stop could end.
func TestDebugReportsWriteErrors(t *testing.T) {
	cliTFiles(t)
	ns := cliTNamespace(t, "debug-write-errors")

	const (
		invalid = "|invalid argument"
		full    = "|write /dev/full: no space left on device"
	)

	for _, tc := range []struct {
		cmds []string
		want []string
	}{
		{[]string{"debug memory /dev/full"}, []string{full}},
		{[]string{"debug goroutine /dev/full"}, []string{full}},
		{[]string{"debug cpu start /dev/full", "debug cpu stop"}, []string{"|", full}},
		{[]string{`debug memory ""`}, []string{invalid}},
		{[]string{`debug goroutine ""`}, []string{invalid}},
		{[]string{`debug cpu start ""`, "debug cpu stop"}, []string{invalid, "|CPU profile not running"}},
	} {
		t.Run(tc.cmds[0], func(t *testing.T) {
			var got []string
			for _, cmd := range tc.cmds {
				got = append(got, cliTFlat(runCmd(t, ns, cmd))...)
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("responses (-want +got):\n%s", diff)
			}

			runCmdOK(t, ns, "debug cpu start next")
			runCmdOK(t, ns, "debug cpu stop")
		})
	}
}

// cliTProfileOpen reports whether a CPU profile runs.
func cliTProfileOpen() bool {
	cpuProfileLock.Lock()
	defer cpuProfileLock.Unlock()

	return cpuProfileOut != nil
}

func TestStopCPUProfileAtExit(t *testing.T) {
	base := cliTFiles(t)
	ns := cliTNamespace(t, "debug-cpu-exit")

	// with no profile, and then with one
	stopCPUProfileAtExit()
	runCmdOK(t, ns, "debug cpu start c")
	stopCPUProfileAtExit()

	if cliTProfileOpen() {
		t.Error("the CPU profile is still open")
	}
	if b, err := os.ReadFile(filepath.Join(base, "c")); err != nil || !strings.HasPrefix(string(b), "\x1f\x8b") {
		t.Errorf("profile starts with %q, %v; want a gzip header", b[:min(len(b), 10)], err)
	}
}

// TestStopCPUProfileAtExitBlocked checks that a debug command that keeps the
// lock does not stop the teardown.
func TestStopCPUProfileAtExitBlocked(t *testing.T) {
	cliTFiles(t)
	ns := cliTNamespace(t, "debug-cpu-exit-blocked")

	old := cpuProfileExitWait
	cpuProfileExitWait = 20 * time.Millisecond
	t.Cleanup(func() { cpuProfileExitWait = old })

	runCmdOK(t, ns, "debug cpu start c")

	func() {
		cpuProfileLock.Lock()
		defer cpuProfileLock.Unlock()

		polltest.Within(t, "the stop at exit", stopCPUProfileAtExit)
		if cpuProfileOut == nil {
			t.Error("the stop at exit changed the profile without the lock")
		}
	}()

	runCmdOK(t, ns, "debug cpu stop")
}

// The teardown did not wait for a "debug cpu stop" in progress, so the exit
// left an empty profile.
func TestStopCPUProfileAtExitWaits(t *testing.T) {
	cliTFiles(t)
	ns := cliTNamespace(t, "debug-cpu-exit-waits")

	old := cpuProfileExitWait
	cpuProfileExitWait = time.Minute
	t.Cleanup(func() { cpuProfileExitWait = old })

	runCmdOK(t, ns, "debug cpu start c")

	done := make(chan struct{})
	func() {
		cpuProfileLock.Lock()
		defer cpuProfileLock.Unlock()

		go func() {
			defer close(done)
			stopCPUProfileAtExit()
		}()

		select {
		case <-done:
			t.Error("the stop at exit did not wait for the lock")
		case <-time.After(100 * time.Millisecond):
		}
	}()

	polltest.Within(t, "the stop at exit", func() { <-done })
	if cliTProfileOpen() {
		t.Error("the CPU profile is still open")
		runCmdOK(t, ns, "debug cpu stop")
	}
}

// "status updates" read the period without its lock, which was a data race.
func TestStatusUpdatesParallel(t *testing.T) {
	ns := cliTNamespace(t, "status-updates-parallel")
	cliTStatusPeriod(t)

	cliTParallel(20, func(int) {
		runCmdOK(t, ns, "status updates 5s")
	}, func(int) {
		got := runCmdOK(t, ns, "status updates")[0].Response
		if got != "status update frequency: 3s" && got != "status update frequency: 5s" {
			t.Errorf("status updates = %q", got)
		}
	})
}

// cliTStatusPeriod sets the status period to its default and restores it when
// the test ends.
func cliTStatusPeriod(t *testing.T) {
	t.Helper()

	set := func(d time.Duration) time.Duration {
		meshageStatusLock.Lock()
		defer meshageStatusLock.Unlock()

		old := meshageStatusPeriod
		meshageStatusPeriod = d

		return old
	}

	old := set(3 * time.Second)
	t.Cleanup(func() { set(old) })
}
