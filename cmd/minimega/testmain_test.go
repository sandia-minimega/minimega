// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"testing"

	"go.uber.org/goleak"
)

func TestMain(m *testing.M) {
	ctrTRunShim()

	goleak.VerifyTestMain(m,
		// init, package variables, and cliSetup start loops that run for the life of the process
		goleak.IgnoreCurrent(),
		// Shutdown blocks forever by design; TestSignalAfterShutdownDoesNotPanic calls it
		goleak.IgnoreAnyFunction("github.com/sandia-minimega/minimega/v2/cmd/minimega.Shutdown"),
		// iomeshage.New starts handleMessages, which runs for the life of the process and has no stop
		goleak.IgnoreAnyFunction("github.com/sandia-minimega/minimega/v2/internal/iomeshage.(*IOMeshage).handleMessages"),
		// bridge.NewBridges starts the tap name, bond name, and bandwidth stats loops; they have no stop
		goleak.IgnoreAnyFunction("github.com/sandia-minimega/minimega/v2/internal/bridge.NewBridges.func1"),
		goleak.IgnoreAnyFunction("github.com/sandia-minimega/minimega/v2/internal/bridge.NewBridges.func2"),
		goleak.IgnoreAnyFunction("github.com/sandia-minimega/minimega/v2/internal/bridge.NewBridges.func3"),
	)
}
