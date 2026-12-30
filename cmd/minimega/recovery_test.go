// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCounterSkipPast(t *testing.T) {
	c := NewCounter()
	defer c.Stop()

	if got := c.Next(); got != 0 {
		t.Fatalf("Next() = %v, want 0", got)
	}

	c.SkipPast(5)
	if got := c.Next(); got != 6 {
		t.Fatalf("Next() after SkipPast(5) = %v, want 6", got)
	}

	c.SkipPast(2)
	if got := c.Next(); got != 7 {
		t.Fatalf("Next() after SkipPast(2) = %v, want 7", got)
	}

	c.SkipPast(7)
	if got := c.Next(); got != 8 {
		t.Fatalf("Next() after SkipPast(7) = %v, want 8", got)
	}

	// n is the next value
	c.SkipPast(9)
	if got := c.Next(); got != 10 {
		t.Fatalf("Next() after SkipPast(9) = %v, want 10", got)
	}
}

func TestCounterSkipPastAfterStop(t *testing.T) {
	c := NewCounter()
	c.Stop()

	done := make(chan struct{})
	go func() {
		c.SkipPast(5)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("SkipPast after Stop did not return")
	}
}

// writeRecoveryVM writes the files that a previous minimega instance kept for
// a VM in dir, and links the VM from the namespaces directory of base.
func writeRecoveryVM(t *testing.T, base, namespace, uuid, link, dir string, cfg VMConfig) {
	t.Helper()

	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}

	f, err := os.Create(filepath.Join(dir, "config"))
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.WriteConfig(f); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	for file, body := range map[string]string{"name": uuid, "state": "QUIT"} {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}

	nsDir := filepath.Join(base, "namespaces", namespace)
	if err := os.MkdirAll(nsDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(link, filepath.Join(nsDir, uuid)); err != nil {
		t.Fatal(err)
	}
}

// TestSkipUsedVMIDs checks that a new VM does not get the ID of an entry that
// an earlier minimega process left in the base directory, and that the entries
// stay.
func TestSkipUsedVMIDs(t *testing.T) {
	oldBase, oldVMID := *f_base, vmID
	vmID = NewCounter()
	t.Cleanup(func() {
		vmID.Stop()
		*f_base, vmID = oldBase, oldVMID
	})

	newID := func() int {
		t.Helper()

		vm, err := NewBaseVM("", DefaultNamespace, NewVMConfig())
		if err != nil {
			t.Fatal(err)
		}
		vm.lock.Unlock()

		return vm.ID
	}

	*f_base = t.TempDir()
	if err := os.MkdirAll(filepath.Join(*f_base, "files"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := skipUsedVMIDs(); err != nil {
		t.Fatalf("skipUsedVMIDs() = %v", err)
	}
	if got := newID(); got != 0 {
		t.Errorf("first ID with an unused base directory = %v, want 0", got)
	}

	// No namespace links the instance directories.
	for _, name := range []string{"3", "12"} {
		if err := os.MkdirAll(filepath.Join(*f_base, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("/other/vm/9", filepath.Join(*f_base, "9")); err != nil {
		t.Fatal(err)
	}
	if err := skipUsedVMIDs(); err != nil {
		t.Fatalf("skipUsedVMIDs() = %v", err)
	}
	if got := newID(); got != 13 {
		t.Errorf("ID after the leftover directory 12 = %v, want 13", got)
	}
	for _, name := range []string{"3", "9", "12"} {
		if _, err := os.Lstat(filepath.Join(*f_base, name)); err != nil {
			t.Errorf("leftover %v: %v", name, err)
		}
	}

	*f_base = filepath.Join(*f_base, "missing")
	if err := skipUsedVMIDs(); err == nil {
		t.Error("skipUsedVMIDs() without a base directory = nil, want an error")
	}
}

// TestRecoverSkipsOtherTypes checks that recover takes back only the KVM VMs.
func TestRecoverSkipsOtherTypes(t *testing.T) {
	const namespace = "recovery-test"

	fcDir := fcResolve(t.TempDir())
	setFCJailGlobals(t, fcDir)

	oldBase, oldVMID := *f_base, vmID
	vmID = NewCounter()
	t.Cleanup(func() {
		vmID.Stop()
		*f_base, vmID = oldBase, oldVMID
	})

	base := fcResolve(t.TempDir())
	*f_base = base

	ns := &Namespace{Name: namespace, VMs: VMs{m: map[int]VM{}}}
	namespaceLock.Lock()
	namespaces[namespace] = ns
	namespaceLock.Unlock()
	t.Cleanup(func() {
		namespaceLock.Lock()
		delete(namespaces, namespace)
		namespaceLock.Unlock()
	})

	kvmDir := filepath.Join(base, "3")
	writeRecoveryVM(t, base, namespace, "kvm-3", kvmDir, kvmDir, NewVMConfig())

	fcInst := filepath.Join(fcDir, "vm", "7")
	fcLink := filepath.Join(base, "7")
	if err := os.MkdirAll(fcInst, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(fcInst, fcLink); err != nil {
		t.Fatal(err)
	}
	writeRecoveryVM(t, base, namespace, "fc-7", fcLink, fcInst, NewVMConfig())

	// A Firecracker VM of an earlier process with a different -firecracker-dir.
	otherInst := filepath.Join(fcResolve(t.TempDir()), "vm", "8")
	otherLink := filepath.Join(base, "8")
	if err := os.MkdirAll(otherInst, 0700); err != nil {
		t.Fatal(err)
	}
	if err := fcMarkInstanceDir(otherInst); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(otherInst, otherLink); err != nil {
		t.Fatal(err)
	}
	writeRecoveryVM(t, base, namespace, "fc-8", otherLink, otherInst, NewVMConfig())

	// A Firecracker VM whose instance directory could not be created. It has no
	// name file.
	errVM := &FirecrackerVM{BaseVM: &BaseVM{ID: 10, instancePath: filepath.Join(base, "10")}}
	errVM.UUID, errVM.Namespace = "fc-10", namespace
	if err := errVM.createErrorDir(); err != nil {
		t.Fatal(err)
	}
	if err := errVM.createInstancePathAlias(); err != nil {
		t.Fatal(err)
	}

	androidCfg := NewVMConfig()
	androidCfg.AndroidConfig.AVDName = "test-avd"
	androidDir := filepath.Join(base, "9")
	writeRecoveryVM(t, base, namespace, "android-9", androidDir, androidDir, androidCfg)

	if err := recover(); err != nil {
		t.Fatalf("recover() = %v, want nil", err)
	}

	if _, ok := ns.VMs.m[3]; !ok || len(ns.VMs.m) != 1 {
		t.Errorf("recovered %d VMs (VM 3 recovered: %v), want only VM 3", len(ns.VMs.m), ok)
	}
}
