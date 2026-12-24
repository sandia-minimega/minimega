// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"math"
	"strings"
	"testing"
	"time"
)

// Defect: -msa=0 was accepted and made the mesh loops spin and drop each client.
func TestMeshageStartRejectsInvalidInput(t *testing.T) {
	// Each row has a broadcast IP that is not valid, so meshageStart returns
	// before it starts a node. A row with a bad MSA timeout is safe because
	// the MSA checks are first.
	// the largest count of seconds that fits in a time.Duration after
	// internal/meshage doubles it
	const maxSeconds = uint(math.MaxInt64 / int64(2*time.Second))

	tests := []struct {
		name       string
		msaTimeout uint
		want       string
	}{
		{name: "zero MSA timeout", msaTimeout: 0, want: "invalid MSA timeout 0 for meshage: -msa must be at least 1"},
		{name: "largest MSA timeout", msaTimeout: maxSeconds, want: "invalid broadcast IP not-an-ip for meshage"},
		// Defect: a count of seconds that does not fit in a time.Duration wrapped to a deadline in the past.
		{name: "MSA timeout past the largest", msaTimeout: maxSeconds + 1, want: "invalid MSA timeout 4611686019 for meshage: -msa must be at most 4611686018"},
		{name: "MSA timeout that wraps to 0", msaTimeout: 1 << 55, want: "invalid MSA timeout 36028797018963968 for meshage: -msa must be at most 4611686018"},
		{name: "largest uint", msaTimeout: math.MaxUint, want: "for meshage: -msa must be at most 4611686018"},
		{name: "bad broadcast IP", msaTimeout: 10, want: "invalid broadcast IP not-an-ip for meshage"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			orig := meshageNode
			t.Cleanup(func() { meshageNode = orig })

			err := meshageStart("host", "minimega", 0, tt.msaTimeout, "not-an-ip", 9000)
			if err == nil {
				t.Fatalf("meshageStart() = nil, want error %q", tt.want)
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("meshageStart() = %q, want %q", err, tt.want)
			}
			if meshageNode != orig {
				t.Errorf("meshageNode changed to %p, want %p", meshageNode, orig)
			}
		})
	}
}
