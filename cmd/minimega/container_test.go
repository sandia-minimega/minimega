// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/sandia-minimega/minimega/v2/internal/testenv"
)

// launch() runs on every relaunch of a quit/errored container and the fifos
// from the previous run are still on disk.
func TestMkfifosRelaunch(t *testing.T) {
	dir := t.TempDir()
	for run := 0; run < 2; run++ {
		if err := mkfifos(dir, 2); err != nil {
			t.Fatalf("run %d: %v", run, err)
		}
	}
	for _, n := range []string{"fifo0", "fifo1"} {
		fi, err := os.Stat(filepath.Join(dir, n))
		if err != nil || fi.Mode()&os.ModeNamedPipe == 0 {
			t.Fatalf("%v: %v %v", n, fi, err)
		}
	}
}

// TestContainerMountsSkipMissingPaths checks that masked and read-only /proc
// paths missing from the kernel, such as /proc/kcore without CONFIG_PROC_KCORE
// or /proc/sysrq-trigger without CONFIG_MAGIC_SYSRQ, do not fail the launch.
func TestContainerMountsSkipMissingPaths(t *testing.T) {
	testenv.RequirePrivileged(t)

	fsPath := t.TempDir()

	if err := containerMaskPaths(fsPath); err != nil {
		t.Errorf("containerMaskPaths: %v", err)
	}

	if err := containerRemountReadOnly(fsPath); err != nil {
		t.Errorf("containerRemountReadOnly: %v", err)
	}
}
