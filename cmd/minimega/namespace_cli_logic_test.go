// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"fmt"
	"testing"
)

// Two commands at the same time wrote the map of the bridges.
func TestNamespaceBridgeRace(t *testing.T) {
	ns := nsTNew(t, "bridges")
	ns.Hosts = map[string]bool{}
	for i := range 200 {
		ns.Bridges[fmt.Sprintf("old%d", i)] = 1
	}

	nsTRace(
		func(i int) { runCmdOK(t, ns, fmt.Sprintf("ns bridge a%d", i)) },
		func(i int) { runCmdOK(t, ns, fmt.Sprintf("ns bridge b%d", i)) },
		func(i int) { runCmdOK(t, ns, fmt.Sprintf("ns del-bridge old%d", i)) },
	)

	if n := len(ns.Bridges); n != 400 {
		t.Errorf("the namespace has %d bridges, want 400", n)
	}
	if _, ok := ns.Bridges["old0"]; ok {
		t.Error("the namespace has a bridge that del-bridge removed")
	}
}

// "clear namespace" read the map of the bridges while "ns bridge" wrote it.
func TestClearNamespaceBridgeRace(t *testing.T) {
	ns := nsTNew(t, "clearrace")
	ns.Hosts = map[string]bool{}
	// the namespace stays, so that each clear reads its map
	ns.scheduleStats = []*scheduleStat{{state: SchedulerRunning}}

	clearNS := func(int) {
		if got, want := runCmdErr(t, nil, "clear namespace clearrace"), "scheduler still running for namespace"; got != want {
			t.Errorf("error = %q, want %q", got, want)
		}
	}
	nsTRace(clearNS, func(i int) {
		runCmdOK(t, nil, fmt.Sprintf("namespace clearrace ns bridge b%d", i))
	})

	clearNS(0)
	if len(ns.Bridges) != 0 {
		t.Errorf("bridges after a clear = %v, want none", ns.Bridges)
	}
}
