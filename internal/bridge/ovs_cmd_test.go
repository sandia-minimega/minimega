// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package bridge

import (
	"errors"
	"os/exec"
	"testing"
)

// The error of a missing ovs-vsctl did not say that it is missing.
func TestCheckOVSMissing(t *testing.T) {
	t.Setenv("PATH", t.TempDir())

	if err := CheckOVS(); !errors.Is(err, exec.ErrNotFound) {
		t.Errorf("CheckOVS() = %v, want %v", err, exec.ErrNotFound)
	}
}
