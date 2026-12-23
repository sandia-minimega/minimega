// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
)

// vmcTNamespace registers a namespace with vms, whose files are under a temp folder.
func vmcTNamespace(t *testing.T, vms ...VM) *Namespace {
	t.Helper()

	setTestHostname()

	oldBase, oldIOM := *f_base, *f_iomBase
	*f_base = t.TempDir()
	*f_iomBase = filepath.Join(*f_base, "files")
	t.Cleanup(func() { *f_base, *f_iomBase = oldBase, oldIOM })

	ns := &Namespace{
		Name:          "vmc-test",
		Hosts:         map[string]bool{hostname: true},
		VMs:           VMs{m: map[int]VM{}},
		vmConfig:      NewVMConfig(),
		savedVMConfig: map[string]VMConfig{},
	}
	ns.vmConfig.QemuPath = "no-such-qemu" // a missing name is only a warning
	for _, vm := range vms {
		ns.VMs.m[vm.GetID()] = vm
	}
	addTestNamespace(t, ns)

	return ns
}

// Bug: the vm config commands used the active config with no lock.
func TestVMConfigConcurrentCommands(t *testing.T) {
	const runs = 200

	for _, tc := range []struct {
		name string
		cmds [2]string // %v is the number of the run
	}{
		{"tags and tags", [2]string{"vm config tags a%v x", "vm config tags b%v x"}},
		{"tags and save", [2]string{"vm config tags a%v x", "vm config save s%v"}},
		{"memory and show", [2]string{"vm config memory 1%v", "vm config"}},
		{"disks and save", [2]string{"vm config disks /a%v", "vm config save s%v"}},
		{"bonds and save", [2]string{"vm config bonds 0,1,active-backup,x%v", "vm config save s%v"}},
		{"clear tag and tags", [2]string{"clear vm config tag a%v", "vm config tags b%v x"}},
		{"qemu-override and save", [2]string{"vm config qemu-override a%v x", "vm config save s%v"}},
		{"tags and show", [2]string{"vm config tags a%v x", "vm config"}},
		{"snapshot and disks", [2]string{"vm config snapshot false", "vm config disks /a%v"}},
		{"memory and networks", [2]string{"vm config memory 1%v", "vm config networks 100"}},
		{"disks and show disks", [2]string{"vm config disks /a%v", "vm config disks"}},
		{"networks and show networks", [2]string{"vm config networks 1%v", "vm config networks"}},
		{"bonds and show bonds", [2]string{"vm config bonds 0,1,active-backup,x%v", "vm config bonds"}},
		{"bonds and clone", [2]string{"vm config bonds 0,1,active-backup,x%v", "vm config clone ct0"}},
		{"hostname and save", [2]string{"vm config hostname h%v", "vm config save s%v"}},
		{"append and save", [2]string{"vm config append a%v", "vm config save s%v"}},
		{"snapshot and save", [2]string{"vm config snapshot false", "vm config save s%v"}},
		{"cpu and save", [2]string{"vm config cpu cpu1", "vm config save s%v"}},
		{"cpu and show cpu", [2]string{"vm config cpu cpu1", "vm config cpu"}},
		{"machine and show machine", [2]string{"vm config machine mach1", "vm config machine"}},
		{"cpu and machine", [2]string{"vm config cpu cpu1", "vm config machine mach1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ct := testVM(CONTAINER, VM_QUIT).(*ContainerVM)
			ct.ID, ct.Name = 1, "ct0"
			ct.Networks = NetConfigs{{Raw: "100"}, {Raw: "100"}}
			ct.Bonds = BondConfigs{{Raw: "0,1,active-backup"}}
			ns := vmcTNamespace(t, ct)
			ns.vmConfig.QemuPath = vmcTFakeQEMU(t)

			var wg sync.WaitGroup
			for _, format := range tc.cmds {
				wg.Add(1)
				go func() {
					defer wg.Done()

					for i := range runs {
						cmd := strings.ReplaceAll(format, "%v", fmt.Sprint(i))
						for _, r := range runCmd(t, ns, cmd) {
							if r.Error != "" {
								t.Errorf("%q: %v", cmd, r.Error)
							}
						}
					}
				}()
			}
			wg.Wait()

			if tc.name == "tags and tags" && len(ns.vmConfig.Tags) != 2*runs {
				t.Errorf("%v tags, want %v", len(ns.vmConfig.Tags), 2*runs)
			}
		})
	}
}

// Bug: the suggestions read the active config with no lock.
func TestVMConfigConcurrentSuggest(t *testing.T) {
	ns := vmcTNamespace(t)
	ns.vmConfig.QemuPath = vmcTFakeQEMU(t)
	cmd := "vm config qemu " + ns.vmConfig.QemuPath

	var wg sync.WaitGroup
	for _, fn := range []func(){
		func() {
			for _, r := range runCmd(t, ns, cmd) {
				if r.Error != "" {
					t.Errorf("%q: %v", cmd, r.Error)
				}
			}
		},
		func() {
			if got := suggestMachine(ns, "", "mach"); !slices.Equal(got, []string{"mach1"}) {
				t.Errorf("machines = %q, want mach1", got)
			}
		},
		func() {
			if got := suggestCPU(ns, "", "cpu"); !slices.Equal(got, []string{"cpu1"}) {
				t.Errorf("CPUs = %q, want cpu1", got)
			}
		},
	} {
		wg.Add(1)
		go func() {
			defer wg.Done()

			for range 200 {
				fn()
			}
		}()
	}
	wg.Wait()
}

// Bug: a QEMU that hangs in the check of a value blocked each vm config command.
func TestVMConfigHungQEMU(t *testing.T) {
	for _, field := range []string{"cpu", "machine"} {
		t.Run(field, func(t *testing.T) {
			ns := vmcTNamespace(t)
			ns.vmConfig.Machine = "mach0"

			dir := t.TempDir()
			started, release := filepath.Join(dir, "started"), filepath.Join(dir, "release")
			if err := syscall.Mkfifo(release, 0o600); err != nil {
				t.Fatal(err)
			}
			// with both ends open, neither side waits for the other to open it
			fifo, err := os.OpenFile(release, os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			ns.vmConfig.QemuPath = filepath.Join(dir, "qemu")
			script := fmt.Sprintf("#!/bin/sh\n: > %v\nread x < %v\necho released\nexit 1\n", started, release)
			if err := os.WriteFile(ns.vmConfig.QemuPath, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}

			var wg sync.WaitGroup
			end := sync.OnceFunc(func() {
				if _, err := fifo.WriteString("\n"); err != nil {
					t.Error(err)
				}
				wg.Wait()
				fifo.Close()
			})
			t.Cleanup(end)

			var hung string
			wg.Add(1)
			go func() {
				defer wg.Done()
				for _, r := range runCmd(t, ns, "vm config "+field+" new") {
					hung += r.Error
				}
			}()
			polltest.Until(t, "QEMU runs", func() bool {
				_, err := os.Stat(started)
				return err == nil
			})

			wg.Add(1)
			polltest.Within(t, "a vm config command beside a hung QEMU", func() {
				defer wg.Done()
				for _, cmd := range []string{"vm config memory 512", "vm config " + field, "vm config"} {
					for _, r := range runCmd(t, ns, cmd) {
						if r.Error != "" {
							t.Errorf("%q: %v", cmd, r.Error)
						}
					}
				}
			})

			end()
			if !strings.Contains(hung, "released") {
				t.Errorf("vm config %v: error %q, want the output of QEMU", field, hung)
			}
			if ns.vmConfig.Memory != 512 || ns.vmConfig.CPU != "host" || ns.vmConfig.Machine != "mach0" {
				t.Errorf("memory %v, CPU %q, machine %q; want 512, host, mach0", ns.vmConfig.Memory, ns.vmConfig.CPU, ns.vmConfig.Machine)
			}
		})
	}
}

// Bug: the copies of a config shared the list of QEMU overrides.
func TestVMConfigOverrideCopy(t *testing.T) {
	ns := vmcTNamespace(t)
	for _, cmd := range []string{
		"vm config qemu-override a 1",
		"vm config qemu-override b 2",
		"vm config qemu-override c 3",
		"vm config save base",
		"vm config qemu-override d 4",
		"vm config save withD",
		"vm config restore base",
		"vm config qemu-override e 5",
	} {
		runCmdOK(t, ns, cmd)
	}

	want := QemuOverrides{{"a", "1"}, {"b", "2"}, {"c", "3"}, {"d", "4"}}
	if got := ns.savedVMConfig["withD"].QemuOverride; !slices.Equal(got, want) {
		t.Errorf("saved overrides = %v, want %v", got, want)
	}
}

// Bug: a negative interface index ended minimega.
func TestNegativeInterfaceIndex(t *testing.T) {
	for _, tc := range []struct{ cmd, err string }{
		{"vm net connect vm0 -1 100", "no network -1, VM only has 1 networks"},
		{"vm net disconnect vm0 -1", "no network -1, VM only has 1 networks"},
		{"vm net bond vm0 -1,0 active-backup active", "interface -1 not found for vm vm0"},
	} {
		t.Run(tc.cmd, func(t *testing.T) {
			vm := testVM(KVM, VM_QUIT).(*KvmVM)
			vm.Name = "vm0"
			vm.instancePath = t.TempDir()
			vm.Networks = NetConfigs{{VLAN: 100, Bridge: "b", Tap: "t"}}
			ns := vmcTNamespace(t, vm)

			if got := runCmdErr(t, ns, tc.cmd); got != tc.err {
				t.Errorf("error %q, want %q", got, tc.err)
			}
			if len(vm.Bonds) != 0 {
				t.Errorf("the VM has the bonds %v", vm.Bonds)
			}
		})
	}

	// a container that did not start has checks of its own
	for _, cmd := range []string{"vm net connect ct0 -1 100", "vm net disconnect ct0 -1"} {
		t.Run(cmd, func(t *testing.T) {
			vm := testVM(CONTAINER, VM_BUILDING).(*ContainerVM)
			vm.Name = "ct0"
			vm.instancePath = t.TempDir()
			vm.Networks = NetConfigs{{VLAN: 100, Bridge: "b"}}
			ns := vmcTNamespace(t, vm)

			if got, want := runCmdErr(t, ns, cmd), "no network -1, container only has 1 networks"; got != want {
				t.Errorf("error %q, want %q", got, want)
			}
		})
	}

	const line = "vm config bonds -1,0,active-backup"

	t.Run(line, func(t *testing.T) {
		ns := vmcTNamespace(t)
		runCmdOK(t, ns, "vm config bonds 0,1,active-backup")

		want := "invalid interface index -1 provided in bondspec"
		if got := runCmdErr(t, ns, line); got != want {
			t.Errorf("error %q, want %q", got, want)
		}
		if b := ns.vmConfig.Bonds; len(b) != 1 || b[0].Raw != "0,1,active-backup" {
			t.Errorf("bonds = %+v, want the bonds from before", b)
		}
	})

	t.Run("read", func(t *testing.T) {
		vmcTNamespace(t)

		c := vmcTRead(t, []byte("vm config qemu no-such-qemu\nvm config networks 100\n"+line+"\n"))
		if len(c.Networks) != 1 || len(c.Bonds) != 0 {
			t.Errorf("read networks %v and bonds %v, want one network and no bond", c.Networks, c.Bonds)
		}
	})
}

// Bug: writeVMConfig returned no error when the disk was full.
func TestWriteVMConfigFullDisk(t *testing.T) {
	ns := vmcTNamespace(t)
	vm := testFlushableKVM(t, 0, "vm0", ns.Name, VM_QUIT)
	vm.Memory = 4096

	name := filepath.Join(vm.instancePath, "config")
	if err := writeVMConfig(vm); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}

	var want bytes.Buffer
	if err := vm.WriteConfig(&want); err != nil {
		t.Fatal(err)
	}
	if string(got) != want.String() || !strings.Contains(string(got), "vm config memory 4096\n") {
		t.Errorf("the file holds %q, want %q", got, want.String())
	}

	if err := os.Remove(name); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/dev/full", name); err != nil {
		t.Fatal(err)
	}
	if err := writeVMConfig(vm); !errors.Is(err, syscall.ENOSPC) {
		t.Errorf("full disk: error %v, want %v", err, syscall.ENOSPC)
	}
}
