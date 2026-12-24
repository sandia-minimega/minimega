// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/sandia-minimega/minimega/v2/internal/testenv"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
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

// A bond after a bond that the reader skipped got the name of the skipped bond.
func TestNameBondsAfterSkippedBond(t *testing.T) {
	const good1, good2 = "0,1,active-backup", "2,3,balance-slb"

	for _, tc := range []struct {
		name  string
		specs string   // the bonds of the configuration
		names string   // the bonds file
		want  []string // nil for a mismatch
	}{
		{"no bad bond", good1 + " " + good2, "b0\nb1", []string{"b0", "b1"}},
		{"interface twice", "0,0,active-backup " + good1 + " " + good2, "b0\nb1\nb2", []string{"b1", "b2"}},
		{"fallback name", good1 + " 0,1,active-backup,no-lacp-fallback " + good2, "b0\nb1\nb2", []string{"b0", "b2"}},
		{"line end after the names", good1, "b0\n", []string{"b0"}},
		{"no name for the last bond", "0,0,active-backup " + good1, "b0", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vmcTNamespace(t)

			config := "vm config qemu no-such-qemu\nvm config networks br,100 br,100 br,100 br,100\nvm config bonds " + tc.specs + "\n"
			bonds := vmcTRead(t, []byte(config)).Bonds

			if ok := nameBonds(bonds, strings.Split(tc.names, "\n")); ok != (tc.want != nil) {
				t.Fatalf("nameBonds() = %v, want %v", ok, !ok)
			} else if !ok {
				return
			}

			var got []string
			for _, b := range bonds {
				got = append(got, b.Name)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("names = %q, want %q", got, tc.want)
			}
		})
	}
}

// recoverTBonds recovers VM 7, which does not run, from the bonds in its
// configuration and the names in its bonds file. It returns the VM, or nil if
// the recovery failed. With no names, the bonds file is a folder.
func recoverTBonds(t *testing.T, specs, names string) (*KvmVM, error) {
	t.Helper()

	if runtime.GOOS != "linux" {
		testenv.Skipf(t, "recovery reads /proc")
	}

	ns := vmcTNamespace(t)
	newVMIDs(t)

	instance := filepath.Join(*f_base, "7")
	links := filepath.Join(*f_base, "namespaces", ns.Name)
	for _, dir := range []string{instance, links} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for file, body := range map[string]string{
		"name":   "vm7",
		"state":  "QUIT",
		"config": "vm config bonds " + specs + "\n",
		"bonds":  names,
	} {
		if err := os.WriteFile(filepath.Join(instance, file), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if names == "" {
		blockBondsFile(t, instance)
	}
	if err := os.Symlink(instance, filepath.Join(links, generateUUID())); err != nil {
		t.Fatal(err)
	}

	err := recoverState()
	vm, _ := ns.VMs.m[7].(*KvmVM)

	return vm, err
}

// A recovery with fewer names than saved bonds gave a bond the name of another.
func TestRecoverBondMismatch(t *testing.T) {
	_, err := recoverTBonds(t, "0,0,active-backup 0,1,active-backup", "b0")
	if want := "mismatch between bond name and bond count for vm 7"; err == nil || err.Error() != want {
		t.Errorf("recover = %v, want %q", err, want)
	}
}

// After a recovery that skipped a bond, the next write of the configuration
// left out the bond, but the bonds file kept its name. The recovery after that
// gave the name to the next bond.
func TestRecoverSavesBonds(t *testing.T) {
	vm, err := recoverTBonds(t, "0,0,active-backup", "b0")
	if err != nil {
		t.Fatal(err)
	}
	if config, bonds := savedBonds(t, vm.instancePath); bonds != "" {
		t.Errorf("saved bonds = %q, want none in %q", bonds, config)
	}
	if names, err := os.ReadFile(vm.path("bonds")); err != nil || len(names) != 0 {
		t.Errorf("bonds file = %q, %v; want an empty file", names, err)
	}

	// the bonds are not saved, but the recovery goes on
	ring := vmcTLog(t, log.WARN)
	if vm, err := recoverTBonds(t, "0,0,active-backup", ""); err != nil || vm == nil {
		t.Errorf("recover with no bonds file = %v, %v; want VM 7", vm, err)
	}
	if got := strings.Join(ring.Dump(), ""); !strings.Contains(got, "unable to save the bonds of vm 7") {
		t.Errorf("warnings = %q, want one about the bonds", got)
	}
}

// The second recovery reads what the first one saved.
func TestSaveRecoveredBonds(t *testing.T) {
	const good1, good2 = "0,1,active-backup", "2,3,balance-slb"

	for _, tc := range []struct {
		name  string
		specs string
		names string
		want  []string
	}{
		{"first", "0,0,active-backup " + good1 + " " + good2, "b0\nb1\nb2", []string{"b1", "b2"}},
		{"middle", good1 + " 0,0,active-backup " + good2, "b0\nb1\nb2", []string{"b0", "b2"}},
		{"last", good1 + " " + good2 + " 0,0,active-backup", "b0\nb1\nb2", []string{"b0", "b1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ns := vmcTNamespace(t)

			dir := filepath.Join(*f_base, "7")
			if err := os.Mkdir(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			config := []byte("vm config qemu no-such-qemu\nvm config networks br,100 br,100 br,100 br,100\nvm config bonds " + tc.specs + "\n")
			names := []byte(tc.names)
			if err := os.WriteFile(filepath.Join(dir, "bonds"), names, 0o644); err != nil {
				t.Fatal(err)
			}

			for run := 1; run <= 2; run++ {
				cfg := vmcTRead(t, config)
				if !nameBonds(cfg.Bonds, strings.Split(string(names), "\n")) {
					t.Fatalf("recovery %d: a bond has no name in %q", run, names)
				}

				var got []string
				for _, b := range cfg.Bonds {
					got = append(got, b.Name)
				}
				if !slices.Equal(got, tc.want) {
					t.Errorf("recovery %d: names = %q, want %q", run, got, tc.want)
				}

				vm, err := NewKVM("vm7", ns.Name, cfg)
				if err != nil {
					t.Fatal(err)
				}
				if err := vm.Recover("7", 0); err != nil {
					t.Fatal(err)
				}
				if err := saveRecoveredBonds(vm); err != nil {
					t.Fatal(err)
				}

				// a command such as "vm net add" writes only the configuration
				if err := writeVMConfig(vm); err != nil {
					t.Fatal(err)
				}

				if config, err = os.ReadFile(vm.path("config")); err != nil {
					t.Fatal(err)
				}
				if names, err = os.ReadFile(vm.path("bonds")); err != nil {
					t.Fatal(err)
				}
			}
		})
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
