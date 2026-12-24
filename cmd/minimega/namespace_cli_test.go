package main

import (
	"testing"
)

// After del-bridge succeeds the bridge must no longer be tracked, otherwise
// `clear namespace` re-runs del-bridge for it and fails on the missing bridge.
func TestNamespaceDelBridgeUntracksBridge(t *testing.T) {
	ns := &Namespace{
		Name:    "del-bridge-untracks",
		Hosts:   map[string]bool{},
		Bridges: map[string]uint32{"br0": 1},
	}
	addTestNamespace(t, ns)

	runCmdOK(t, ns, "ns del-bridge br0")

	if _, ok := ns.Bridges["br0"]; ok {
		t.Fatal("bridge still tracked after del-bridge")
	}

	want := "bridge is not associated with namespace"
	if got := runCmdErr(t, ns, "ns del-bridge br0"); got != want {
		t.Errorf("second del-bridge: got %q, want %q", got, want)
	}
}
