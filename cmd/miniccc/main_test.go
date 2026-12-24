// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"testing"
	"time"

	"go.uber.org/goleak"
)

func TestMain(m *testing.M) {
	// Set here and not in a test: a heartbeat goroutine can read it until it ends.
	HeartbeatRate = 20 * time.Millisecond

	goleak.VerifyTestMain(m)
}

// setVar sets a variable until the test ends.
func setVar[T any](t *testing.T, p *T, v T) {
	t.Helper()

	old := *p
	*p = v
	t.Cleanup(func() { *p = old })
}
