// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package meshage

import (
	"testing"

	"github.com/google/go-cmp/cmp"
)

// Bug F1: a MSA whose body is not a client list panics in handleMSA.
func TestDispatchDropsMSAWithoutClientList(t *testing.T) {
	quiet(t)

	tests := []struct {
		name string
		body any
		ok   bool
	}{
		{name: "nil", body: nil},
		{name: "string", body: "x"},
		{name: "mesh", body: mesh{"x": {"y"}}},
		{name: "ints", body: []int{1}},
		{name: "client list", body: []string{"y"}, ok: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			n := testNode(t, "a")

			n.dispatch(&Message{Command: MSA, Source: "x", Instance: 77, ID: 1, Body: tt.body, CurrentRoute: []string{"x"}})
			waitGoroutines(t)

			n.sequenceLock.Lock()
			seq := n.sequences[77]
			n.sequenceLock.Unlock()

			n.meshLock.Lock()
			got, stored := n.network["x"]
			n.meshLock.Unlock()

			if !tt.ok {
				if seq != 0 || stored {
					t.Errorf("bad MSA kept: sequence %v, network[x] = %v", seq, got)
				}

				return
			}

			if seq != 1 {
				t.Errorf("sequence = %v, want 1", seq)
			}
			if diff := cmp.Diff([]string{"y"}, got); diff != "" {
				t.Errorf("network[x] (-want +got):\n%s", diff)
			}
		})
	}
}
