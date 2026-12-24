// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
)

// A program with a write lease on the file, such as Samba, gets time to end it.
func TestOpenFileLease(t *testing.T) {
	name := filepath.Join(t.TempDir(), "f")
	lease, err := os.Create(name)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	if _, err := unix.FcntlInt(lease.Fd(), unix.F_SETLEASE, unix.F_WRLCK); err != nil {
		t.Fatal(err)
	}

	opened := make(chan error, 1)
	go func() {
		f, err := openFile(name)
		if err == nil {
			f.Close()
		}
		opened <- err
	}()
	select {
	case err := <-opened:
		t.Fatalf("openFile during a lease = %v, want a wait", err)
	case <-time.After(50 * time.Millisecond):
	}

	if _, err := unix.FcntlInt(lease.Fd(), unix.F_SETLEASE, unix.F_UNLCK); err != nil {
		t.Fatal(err)
	}
	polltest.Within(t, "the open after the lease", func() {
		if err := <-opened; err != nil {
			t.Errorf("openFile after the lease = %v", err)
		}
	})
}
