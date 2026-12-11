// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

// Package polltest waits in tests for a condition that other goroutines bring
// about. It is imported only by tests, as net/http/httptest is.
package polltest

import (
	"testing"
	"time"
)

// timeout is how long Until waits for its condition and Within waits for its
// work. It is a variable only so that tests can shorten it.
var timeout = 5 * time.Second

// Until polls cond until it holds, failing the test, with what naming the
// condition, if it does not hold within a few seconds.
func Until(tb testing.TB, what string, cond func() bool) {
	tb.Helper()

	until(tb, what, cond, timeout)
}

// UntilWithin is Until with a wait of its own, for a condition that a loaded machine can bring about only slowly.
func UntilWithin(tb testing.TB, what string, wait time.Duration, cond func() bool) {
	tb.Helper()

	until(tb, what, cond, wait)
}

func until(tb testing.TB, what string, cond func() bool, wait time.Duration) {
	tb.Helper()

	deadline := time.Now().Add(wait)

	for !cond() {
		if time.Now().After(deadline) {
			tb.Fatalf("timed out waiting until %s", what)
		}

		time.Sleep(time.Millisecond)
	}
}

// Within fails the test, with what naming the work, if fn does not return
// within timeout. Within cannot stop fn: after a timeout, fn runs on in its
// goroutine until it returns, so fn must not block forever.
func Within(tb testing.TB, what string, fn func()) {
	tb.Helper()

	within(tb, what, fn, timeout)
}

func within(tb testing.TB, what string, fn func(), wait time.Duration) {
	tb.Helper()

	done := make(chan struct{})

	go func() {
		defer close(done)

		fn()
	}()

	select {
	case <-done:
	case <-time.After(wait):
		tb.Fatalf("%s took longer than %v", what, wait)
	}
}
