// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"

	"github.com/sandia-minimega/minimega/v2/internal/testenv"
)

// newVMIDs replaces the counter of VM IDs with one that starts at 0, until the
// end of the test.
func newVMIDs(t *testing.T) {
	t.Helper()

	old := vmID
	vmID = NewCounter()

	t.Cleanup(func() {
		vmID.Stop()
		vmID = old
	})
}

// Defect: after a recovery that skipped a VM, the next VM got the ID and the instance folder of a recovered VM.
func TestRecoverReservesVMIDs(t *testing.T) {
	if runtime.GOOS != "linux" {
		testenv.Skipf(t, "recovery reads /proc")
	}

	originalBase := *f_base
	*f_base = t.TempDir()
	t.Cleanup(func() { *f_base = originalBase })

	newVMIDs(t)

	ns := &Namespace{Name: "recovered-ids", VMs: VMs{m: map[int]VM{}}}

	namespaceLock.Lock()
	namespaces[ns.Name] = ns
	namespaceLock.Unlock()
	t.Cleanup(func() {
		namespaceLock.Lock()
		delete(namespaces, ns.Name)
		namespaceLock.Unlock()
	})

	links := filepath.Join(*f_base, "namespaces", ns.Name)
	if err := os.MkdirAll(links, 0o755); err != nil {
		t.Fatal(err)
	}

	for _, id := range []string{"3", "12"} {
		instance := filepath.Join(*f_base, id)
		if err := os.Mkdir(instance, 0o755); err != nil {
			t.Fatal(err)
		}
		for file, body := range map[string]string{"name": "vm-" + id, "config": ""} {
			if err := os.WriteFile(filepath.Join(instance, file), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Symlink(instance, filepath.Join(links, generateUUID())); err != nil {
			t.Fatal(err)
		}
	}

	// a state file that is a folder cannot be read, so recover skips VM 3
	if err := os.Mkdir(filepath.Join(*f_base, "3", "state"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(*f_base, "12", "state"), []byte("QUIT"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := recoverState(); err != nil {
		t.Fatalf("recover: %v", err)
	}

	if len(ns.VMs.m) != 1 || ns.VMs.m[12] == nil {
		t.Fatalf("recovered VMs = %v, want only VM 12", ns.VMs.m)
	}

	vm, err := NewBaseVM("new", ns.Name, NewVMConfig())
	if err != nil {
		t.Fatal(err)
	}
	if vm.ID != 13 {
		t.Errorf("ID of the next VM = %d, want 13", vm.ID)
	}
}

func TestReserveVMIDsBaseFolder(t *testing.T) {
	originalBase := *f_base
	t.Cleanup(func() { *f_base = originalBase })

	newVMIDs(t)

	*f_base = filepath.Join(t.TempDir(), "base")
	if err := reserveVMIDs(); err != nil {
		t.Errorf("reserveVMIDs() with no base folder = %v, want nil", err)
	}

	// a file cannot be read as a folder
	if err := os.WriteFile(*f_base, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := reserveVMIDs(); !errors.Is(err, syscall.ENOTDIR) {
		t.Errorf("reserveVMIDs() with a file as the base folder = %v, want %v", err, syscall.ENOTDIR)
	}
}
