// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package miniplumber

import (
	"testing"

	"go.uber.org/goleak"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m,
		// TestHandleMessagesSurvivesUnknownTID starts handleMessages, which has no stop
		goleak.IgnoreAnyFunction("github.com/sandia-minimega/minimega/v2/internal/miniplumber.(*Plumber).handleMessages"),
		// the tests of a replaced pipe start a real mesh node, which has no stop
		goleak.IgnoreAnyFunction("github.com/sandia-minimega/minimega/v2/internal/meshage.(*Node).connectionListener"),
		goleak.IgnoreAnyFunction("github.com/sandia-minimega/minimega/v2/internal/meshage.(*Node).broadcastListener"),
		goleak.IgnoreAnyFunction("github.com/sandia-minimega/minimega/v2/internal/meshage.(*Node).messageHandler"),
		goleak.IgnoreAnyFunction("github.com/sandia-minimega/minimega/v2/internal/meshage.(*Node).periodicMSA"),
		goleak.IgnoreAnyFunction("github.com/sandia-minimega/minimega/v2/internal/meshage.(*Node).periodicEffectiveNetwork"),
	)
}
