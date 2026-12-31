// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"context"
	"fmt"
	"testing"
	"time"
)

func TestTick(t *testing.T) {
	for _, tt := range []struct {
		mean, stddev, min, max, want time.Duration
	}{
		{0, 0, 0, time.Hour, 0},
		{2 * time.Millisecond, 0, 0, time.Hour, 2 * time.Millisecond},
		// Bug: a mean below 1 ms was full speed, and a longer one lost its part of a ms.
		{500 * time.Microsecond, 0, 0, time.Hour, 500 * time.Microsecond},
		{2*time.Millisecond + 7, 0, 0, time.Hour, 2*time.Millisecond + 7},
		{0, 0, 3 * time.Millisecond, time.Hour, 3 * time.Millisecond},
		{time.Hour, time.Minute, 0, 3 * time.Millisecond, 3 * time.Millisecond},
	} {
		out := logOutput(t)
		before := time.Now()
		if !NewEventTicker(tt.mean, tt.stddev, tt.min, tt.max).Tick(context.Background()) {
			t.Errorf("%v: Tick reports a stop", tt)
		}
		if got := time.Since(before); got < tt.want {
			t.Errorf("%v: Tick takes %v, want %v", tt, got, tt.want)
		}
		waitLog(t, out, fmt.Sprintf("tick time %v\n", tt.want))
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, mean := range []time.Duration{0, time.Hour} {
		if NewEventTicker(mean, 0, 0, time.Hour).Tick(ctx) {
			t.Errorf("mean %v: Tick reports no stop", mean)
		}
	}
}

// A server can run with no hosts.
func TestRandomHostNone(t *testing.T) {
	targets(t)
	if host, original := randomHost(); host != "" || original != "" {
		t.Errorf("randomHost() = %q, %q", host, original)
	}
}
