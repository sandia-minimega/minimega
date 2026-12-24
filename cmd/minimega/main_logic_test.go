// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"os"
	"os/signal"
	"sync"
	"syscall"
	"testing"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
)

// sysTShutdown gives the test a channel for one Shutdown.
func sysTShutdown(t *testing.T) {
	t.Helper()

	old := shutdown
	shutdown = make(chan os.Signal, 1)
	t.Cleanup(func() {
		signal.Stop(shutdown)
		signal.Stop(teardownSignals)
		shutdown = old
		shutdownMu = sync.Mutex{}
	})
}

// Bug: after a "quit" from the mesh during the start, a signal was a send on a closed channel.
func TestSignalAfterEarlyShutdown(t *testing.T) {
	sysTShutdown(t)

	go Shutdown("test")
	<-shutdown
	notifyShutdown()

	if err := syscall.Kill(os.Getpid(), syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	polltest.Within(t, "the signal", func() { <-teardownSignals })
}
