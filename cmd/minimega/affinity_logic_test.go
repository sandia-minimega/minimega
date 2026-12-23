// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"runtime"
	"testing"
)

// "optimize affinity" read the CPU sets while "optimize affinity true" made them.
func TestAffinityStatusRace(t *testing.T) {
	ns := nsTNew(t, "affinity")
	nsTTaskset(t, "exit 0")
	ns.VMs.m[1] = pidVM{VM: nsTVM(1, ns.Name, "a"), pid: 1000}

	runCmdOK(t, ns, "optimize affinity true")
	nsTRace(
		func(int) { runCmdOK(t, ns, "optimize affinity true") },
		func(int) {
			if n := len(runCmdOK(t, ns, "optimize affinity")[0].Tabular); n != runtime.NumCPU() {
				t.Errorf("status has %d CPUs, want %d", n, runtime.NumCPU())
			}
		},
		func(int) {
			if got := runCmdOK(t, ns, "optimize")[0].Tabular[0][2]; got != "enabled" {
				t.Errorf("affinity = %q, want enabled", got)
			}
		},
	)
}

// "optimize affinity" commands at the same time wrote the filter and the state
// without a lock.
func TestAffinityCommandRace(t *testing.T) {
	for _, tc := range []string{"filter [0]", "false"} {
		t.Run(tc, func(t *testing.T) {
			ns := nsTNew(t, "affinityrace")
			nsTTaskset(t, "exit 0")
			ns.VMs.m[1] = pidVM{VM: nsTVM(1, ns.Name, "a"), pid: 1000}

			nsTRace(
				func(int) { runCmd(t, ns, "optimize affinity true") },
				func(int) { runCmd(t, ns, "optimize affinity "+tc) },
			)

			runCmdOK(t, ns, "optimize affinity true")
			if !ns.affinityOn() {
				t.Error("affinity is not enabled")
			}
		})
	}
}
