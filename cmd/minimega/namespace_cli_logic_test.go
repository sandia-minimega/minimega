// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"fmt"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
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

// "ns bridge" read the hosts while "ns add-hosts" and "ns del-hosts" changed them.
func TestNamespaceBridgeHostsRace(t *testing.T) {
	ns := nsTNew(t, "bridgehosts")
	ns.Hosts = map[string]bool{}

	// "ns add-hosts" accepts only hosts of the mesh
	nsTRace(
		func(int) {
			// a set is much faster than a command
			for i := range 1000 {
				ns.setHosts([]map[string]bool{{"192.0.2.1": true, "192.0.2.2": true}, {}}[i%2])
			}
		},
		func(int) { runCmdOK(t, ns, "ns bridge br") },
	)
}

// "ns add-hosts" and "ns del-hosts" changed the hosts while each broadcast
// command read them.
func TestNamespaceHostsRace(t *testing.T) {
	ns := nsTNew(t, "hosts")

	nsTRace(
		func(i int) { runCmdOK(t, ns, []string{"ns del-hosts localhost", "ns add-hosts localhost"}[i%2]) },
		func(int) { runCmdOK(t, ns, "vm info") },
		// the result of these depends on the hosts at that time
		func(int) { runCmd(t, ns, "cc mount") },
		func(int) { runCmd(t, ns, "vm config schedule localhost") },
		func(int) { runCmd(t, ns, "ns schedule") },
		func(int) {
			if err := ns.schedule(nil, nil); err != nil {
				t.Error(err)
			}
		},
		func(int) {
			if got := runCmdOK(t, ns, "ns hosts")[0].Response; got != "" && got != hostname {
				t.Errorf("hosts = %q, want %q or no host", got, hostname)
			}
		},
	)

	if got := runCmdOK(t, ns, "ns hosts")[0].Response; got != hostname {
		t.Errorf("hosts = %q, want %q", got, hostname)
	}
}

// "ns queueing" and "ns load" read the setting while the same command set it.
func TestNamespaceSettingsRace(t *testing.T) {
	ns := nsTNew(t, "settings")

	for _, tc := range []struct{ cmd, value, old string }{
		{"ns queueing", "true", "false"},
		{"ns load", "netcommit", "cpucommit"},
	} {
		t.Run(strings.Fields(tc.cmd)[1], func(t *testing.T) {
			nsTRace(
				func(int) { runCmdOK(t, ns, tc.cmd+" "+tc.value) },
				func(int) {
					if got := runCmdOK(t, ns, tc.cmd)[0].Response; got != tc.value && got != tc.old {
						t.Errorf("%v = %q, want %q or %q", tc.cmd, got, tc.value, tc.old)
					}
				},
			)
			if got := runCmdOK(t, ns, tc.cmd)[0].Response; got != tc.value {
				t.Errorf("%v = %q, want %q", tc.cmd, got, tc.value)
			}
		})
	}
}

// "vm launch" read the queueing setting while "ns queueing" set it.
func TestLaunchQueueingRace(t *testing.T) {
	ns := nsTNew(t, "launchrace")
	ns.Hosts = map[string]bool{} // so that no VM launches

	nsTRace(
		func(i int) { runCmd(t, ns, fmt.Sprintf("vm launch kvm a%d", i)) },
		func(int) { runCmdOK(t, ns, "ns queueing true") },
	)

	if n := len(ns.queued()); n != 200 {
		t.Errorf("the queue has %d entries, want 200", n)
	}
}

func TestCCMountList(t *testing.T) {
	ns := nsTNew(t, "mountlist")
	ns.ccMounts = map[string]ccMount{"uuid-a": {Name: "a", Addr: "addr", Path: "/no/such/mount"}}
	t.Cleanup(func() { ns.ccMounts = nil })

	for _, hosts := range []map[string]bool{{hostname: true}, {}} {
		ns.setHosts(hosts)

		// this host answers one time, also when it is not in the namespace
		r := runCmdOK(t, ns, "cc mount")
		if len(r) != 1 {
			t.Fatalf("hosts %v: got %d responses, want 1", hosts, len(r))
		}
		if diff := cmp.Diff([][]string{{"a", "uuid-a", "addr", "/no/such/mount"}}, r[0].Tabular); diff != "" {
			t.Errorf("hosts %v: mounts (-want +got):\n%s", hosts, diff)
		}
	}
}
