// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package meshage

import (
	"net"
	"testing"
)

// TestBroadcastRecipientsSeesNewPeer checks that BroadcastRecipients includes a
// peer as soon as its MSA arrives, before the periodic refresh that Mesh waits
// for; iomeshage relies on this to decide whether it is alone in the mesh.
func TestBroadcastRecipientsSeesNewPeer(t *testing.T) {
	n := newNode("a", t.Name(), 0, DEFAULT_MSA_TIMEOUT, net.IPv4(127, 0, 0, 1), 0, "test")

	// a is connected to b, and b's MSA says it is connected to a
	n.network["a"] = []string{"b"}
	n.handleMSA(&Message{Source: "b", Body: []string{"a"}})

	if got := n.Mesh(); len(got) != 1 {
		t.Fatalf("Mesh() = %v before the periodic refresh, want only a", got)
	}

	got := n.BroadcastRecipients()
	if len(got) != 1 || got[0] != "b" {
		t.Fatalf("BroadcastRecipients() = %v, want [b]", got)
	}
}
