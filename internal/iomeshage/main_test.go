// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package iomeshage

import (
	"testing"

	"go.uber.org/goleak"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m,
		// New starts handleMessages, which runs for the life of the process and has no stop
		goleak.IgnoreAnyFunction("github.com/sandia-minimega/minimega/v2/internal/iomeshage.(*IOMeshage).handleMessages"),
		// newMeshIOM starts a real mesh node, which has no stop
		goleak.IgnoreAnyFunction("github.com/sandia-minimega/minimega/v2/internal/meshage.(*Node).connectionListener"),
		goleak.IgnoreAnyFunction("github.com/sandia-minimega/minimega/v2/internal/meshage.(*Node).broadcastListener"),
		goleak.IgnoreAnyFunction("github.com/sandia-minimega/minimega/v2/internal/meshage.(*Node).messageHandler"),
		goleak.IgnoreAnyFunction("github.com/sandia-minimega/minimega/v2/internal/meshage.(*Node).periodicMSA"),
		goleak.IgnoreAnyFunction("github.com/sandia-minimega/minimega/v2/internal/meshage.(*Node).periodicEffectiveNetwork"),
	)
}
