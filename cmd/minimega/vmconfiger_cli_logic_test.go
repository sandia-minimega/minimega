// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"os"
	"path/filepath"
	"testing"
)

// vmcTFakeQEMU writes a QEMU that knows one machine, one CPU, and one NIC.
// internal/qemu caches by path, so each test needs its own.
func vmcTFakeQEMU(t *testing.T) string {
	t.Helper()

	p := filepath.Join(t.TempDir(), "qemu")
	script := `#!/bin/sh
case "$*" in
"-M help") printf 'Supported machines are:\nmach1 a machine\n' ;;
*"-cpu help") printf 'Available CPUs:\n  cpu1\n' ;;
*"-device help") printf 'Network devices:\nname "e1000", bus PCI\n' ;;
*) exit 1 ;;
esac
`
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	return p
}
