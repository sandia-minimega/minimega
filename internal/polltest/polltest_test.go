// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package polltest

import (
	"fmt"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
)

// recorder is a [testing.TB] that records a fatal message and then stops its
// goroutine, as a real test does.
type recorder struct {
	testing.TB

	fatal string
}

func (r *recorder) Helper() {}

func (r *recorder) Fatalf(format string, args ...any) {
	r.fatal = fmt.Sprintf(format, args...)

	runtime.Goexit()
}

// run calls fn with a new recorder on its own goroutine and returns the fatal
// message, or "" when fn ends without a failure.
func run(t *testing.T, fn func(r *recorder)) string {
	t.Helper()

	r := &recorder{TB: t, fatal: ""}
	done := make(chan struct{})

	go func() {
		defer close(done)

		fn(r)
	}()

	<-done

	return r.fatal
}

// runFor is run, but it fails t when fn has not ended after limit.
func runFor(t *testing.T, limit time.Duration, fn func(r *recorder)) string {
	t.Helper()

	got := make(chan string, 1)

	go func() { got <- run(t, fn) }()

	select {
	case fatal := <-got:
		return fatal
	case <-time.After(limit):
		t.Fatalf("the wait did not end within %v", limit)

		return ""
	}
}

// Until returns when its condition holds, and fails with the condition's name
// when it does not hold in time.
func TestUntil(t *testing.T) {
	t.Parallel()

	var polls atomic.Int32

	holdsLater := func() bool { return polls.Add(1) >= 3 }

	tests := map[string]struct {
		cond func() bool
		want string
	}{
		"holds at once": {cond: func() bool { return true }, want: ""},
		"holds later":   {cond: holdsLater, want: ""},
		"never holds":   {cond: func() bool { return false }, want: "timed out waiting until the flag is set"},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			got := run(t, func(r *recorder) { until(r, "the flag is set", tc.cond, 20*time.Millisecond) })

			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("until() fatal message mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

// Within returns when its work returns, and fails with the work's name and
// the timeout when the work takes too long.
func TestWithin(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	t.Cleanup(func() { close(release) })

	tests := map[string]struct {
		fn   func()
		want string
	}{
		"returns":     {fn: func() {}, want: ""},
		"never ready": {fn: func() { <-release }, want: "the work took longer than 20ms"},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			got := run(t, func(r *recorder) { within(r, "the work", tc.fn, 20*time.Millisecond) })

			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("within() fatal message mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

// The exported Until and Within return without a failure when the condition
// holds or the work returns, after polling or running it.
func TestExportedWaits(t *testing.T) {
	t.Parallel()

	t.Run("Until", func(t *testing.T) {
		t.Parallel()

		var polls atomic.Int32

		got := run(t, func(r *recorder) { Until(r, "the third poll", func() bool { return polls.Add(1) >= 3 }) })

		if diff := cmp.Diff("", got); diff != "" {
			t.Errorf("Until() fatal message mismatch (-want +got):\n%s", diff)
		}

		if n := polls.Load(); n != 3 {
			t.Errorf("Until() polled %d times, want 3", n)
		}
	})

	t.Run("UntilWithin", func(t *testing.T) {
		t.Parallel()

		var polls atomic.Int32

		got := run(t, func(r *recorder) {
			UntilWithin(r, "the third poll", time.Second, func() bool { return polls.Add(1) >= 3 })
		})

		if diff := cmp.Diff("", got); diff != "" {
			t.Errorf("UntilWithin() fatal message mismatch (-want +got):\n%s", diff)
		}

		if n := polls.Load(); n != 3 {
			t.Errorf("UntilWithin() polled %d times, want 3", n)
		}

		got = runFor(t, 2*time.Second, func(r *recorder) {
			UntilWithin(r, "the flag is set", 20*time.Millisecond, func() bool { return false })
		})

		if diff := cmp.Diff("timed out waiting until the flag is set", got); diff != "" {
			t.Errorf("UntilWithin() on a false condition fatal message mismatch (-want +got):\n%s", diff)
		}
	})

	t.Run("Within", func(t *testing.T) {
		t.Parallel()

		var ran atomic.Bool

		got := run(t, func(r *recorder) { Within(r, "the work", func() { ran.Store(true) }) })

		if diff := cmp.Diff("", got); diff != "" {
			t.Errorf("Within() fatal message mismatch (-want +got):\n%s", diff)
		}

		if !ran.Load() {
			t.Error("Within() returned without running its work")
		}
	})
}

// Until sleeps between polls, so it does not spin while it waits.
func TestUntilSleeps(t *testing.T) {
	t.Parallel()

	var polls atomic.Int32

	start := time.Now()

	got := run(t, func(r *recorder) {
		Until(r, "20ms to pass", func() bool {
			polls.Add(1)

			return time.Since(start) >= 20*time.Millisecond
		})
	})

	if diff := cmp.Diff("", got); diff != "" {
		t.Errorf("Until() fatal message mismatch (-want +got):\n%s", diff)
	}

	if n := polls.Load(); n >= 1000 {
		t.Errorf("Until() polled %d times in 20ms, want fewer than 1000", n)
	}
}

// The exported Until and Within fail when the condition does not hold or the
// work does not return within timeout. It changes timeout, so it does not run
// in parallel.
func TestExportedTimeouts(t *testing.T) {
	old := timeout
	timeout = 20 * time.Millisecond

	t.Cleanup(func() { timeout = old })

	release := make(chan struct{})
	t.Cleanup(func() { close(release) })

	got := runFor(t, 2*time.Second, func(r *recorder) { Until(r, "the flag is set", func() bool { return false }) })

	if diff := cmp.Diff("timed out waiting until the flag is set", got); diff != "" {
		t.Errorf("Until() on a false condition fatal message mismatch (-want +got):\n%s", diff)
	}

	got = runFor(t, 2*time.Second, func(r *recorder) { Within(r, "the work", func() { <-release }) })

	if diff := cmp.Diff("the work took longer than 20ms", got); diff != "" {
		t.Errorf("Within() on stuck work fatal message mismatch (-want +got):\n%s", diff)
	}
}
