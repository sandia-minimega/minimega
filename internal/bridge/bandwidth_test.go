// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package bridge

import "testing"

// The stats loop of NewBridges runs while a caller sets NoSnoop, so the loop
// must not read that field. With a value receiver it copied the whole struct,
// and the race detector failed tests that set NoSnoop after NewBridges.
func TestUpdateBandwidthStatsLeavesNoSnoop(t *testing.T) {
	b := &Bridges{bridges: map[string]*Bridge{}}

	done := make(chan struct{})
	go func() {
		defer close(done)

		b.updateBandwidthStats()
	}()

	b.NoSnoop = true
	<-done
}
