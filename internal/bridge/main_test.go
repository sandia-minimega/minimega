// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package bridge

import (
	"testing"

	"go.uber.org/goleak"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m,
		// NewBridges starts the tap name, bond name, and bandwidth stats loops; they have no stop
		goleak.IgnoreAnyFunction("github.com/sandia-minimega/minimega/v2/internal/bridge.NewBridges.func1"),
		goleak.IgnoreAnyFunction("github.com/sandia-minimega/minimega/v2/internal/bridge.NewBridges.func2"),
		goleak.IgnoreAnyFunction("github.com/sandia-minimega/minimega/v2/internal/bridge.NewBridges.func3"),
	)
}
