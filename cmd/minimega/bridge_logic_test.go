// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"os"
	"path/filepath"
	"testing"
)

// Bug: recoverHostTaps left the taps file open on each call.
func TestRecoverTapsClosesFile(t *testing.T) {
	setupClearVLANsBlacklist(t)
	path := cliTWrite(t, *f_base, "taps", "Bridge Tap VLAN Namespace\n")

	for range 5 {
		if err := recoverHostTaps(); err != nil {
			t.Fatal(err)
		}
	}

	fds, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}

	open := 0
	for _, fd := range fds {
		if dst, err := os.Readlink(filepath.Join("/proc/self/fd", fd.Name())); err == nil && dst == path {
			open++
		}
	}
	if open != 0 {
		t.Errorf("%d descriptors of %v are open, want 0", open, path)
	}
}
