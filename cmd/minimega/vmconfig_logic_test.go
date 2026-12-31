// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bytes"
	"encoding/gob"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/iotest"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/internal/vlans"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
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
			ct.Networks = NetConfigs{{Alias: "100", VLAN: 100}, {Alias: "100", VLAN: 100}}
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
		{"vm net bond vm0 0,00 active-backup active", "interface index 0 appears twice"},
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

	// a container that does not run has checks of its own
	for _, cmd := range []string{"vm net connect ct0 -1 100", "vm net disconnect ct0 -1"} {
		t.Run(cmd, func(t *testing.T) {
			vm := testVM(CONTAINER, VM_QUIT).(*ContainerVM)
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

// vmcTDeepCopy copies c without VMConfig.Copy, which is under test.
func vmcTDeepCopy(t *testing.T, c VMConfig) VMConfig {
	t.Helper()

	var b bytes.Buffer
	if err := gob.NewEncoder(&b).Encode(c); err != nil {
		t.Fatal(err)
	}

	var res VMConfig
	if err := gob.NewDecoder(&b).Decode(&res); err != nil {
		t.Fatal(err)
	}

	return res
}

// Only one of schedule and colocate can be set, and a host must be in the namespace.
func TestVMConfigPlacement(t *testing.T) {
	ns := vmcTNamespace(t)
	ns.Hosts["host2"] = true

	for _, tc := range []struct{ cmd, err, schedule, colocate string }{
		{"vm config schedule nosuch", "host is not in namespace: nosuch", "", ""},
		{"vm config schedule localhost", "", "localhost", ""},
		{"vm config schedule host2", "", "host2", ""},
		{"vm config colocate vm9", "cannot specify colocate and schedule in the same config", "host2", ""},
		{"clear vm config schedule", "", "", ""},
		{"vm config colocate vm9", "", "", "vm9"},
		{"vm config schedule localhost", "cannot specify schedule and colocate in the same config", "", "vm9"},
		{"clear vm config colocate", "", "", ""},
		{"vm config schedule localhost", "", "localhost", ""},
	} {
		got := ""
		for _, r := range runCmd(t, ns, tc.cmd) {
			got += r.Error
		}
		if got != tc.err {
			t.Errorf("%q: error %q, want %q", tc.cmd, got, tc.err)
		}
		if ns.vmConfig.Schedule != tc.schedule || ns.vmConfig.Colocate != tc.colocate {
			t.Errorf("after %q: schedule %q and colocate %q, want %q and %q",
				tc.cmd, ns.vmConfig.Schedule, ns.vmConfig.Colocate, tc.schedule, tc.colocate)
		}
	}
}

// A saved config, the active config, and a restored config share no data.
func TestVMConfigSaveRestore(t *testing.T) {
	ns := vmcTNamespace(t)

	set := func(v string) {
		t.Helper()
		for _, cmd := range []string{
			"vm config memory 10" + v,
			"vm config tags k " + v,
			"vm config volume /k /" + v,
			"vm config append a" + v,
			"vm config qemu-append -a" + v,
			"vm config init /i" + v,
			"vm config android-extra-args -e" + v,
			"vm config disks /d" + v,
			"vm config networks 10" + v,
			"vm config bonds 0,1,active-backup,b" + v,
			"vm config qemu-override a" + v + " b",
		} {
			runCmdOK(t, ns, cmd)
		}
	}
	check := func(what string, want, got VMConfig) {
		t.Helper()
		if d := cmp.Diff(want, got, vmcTConfigOpts); d != "" {
			t.Errorf("%v (-want +got):\n%s", what, d)
		}
	}

	if got, want := runCmdErr(t, ns, "vm config restore"), "no vm configs saved"; got != want {
		t.Errorf("list of no configs: error %q, want %q", got, want)
	}

	set("1")
	runCmdOK(t, ns, "vm config save a")
	a := vmcTDeepCopy(t, ns.vmConfig)

	set("2")
	runCmdOK(t, ns, "vm config save b")
	b := vmcTDeepCopy(t, ns.vmConfig)
	if cmp.Equal(a, b, vmcTConfigOpts) {
		t.Fatal("the two configs are equal, so the test proves nothing")
	}

	runCmdOK(t, ns, "vm config restore a")
	check("restored config", a, ns.vmConfig)

	set("3")
	runCmdOK(t, ns, "clear vm config tag k")
	active := vmcTDeepCopy(t, ns.vmConfig)
	check("saved config a after a change", a, ns.savedVMConfig["a"])
	check("saved config b after a change", b, ns.savedVMConfig["b"])

	if got, want := runCmdErr(t, ns, "vm config restore nosuch"), "config nosuch does not exist"; got != want {
		t.Errorf("unknown config: error %q, want %q", got, want)
	}

	if got := runCmdOK(t, ns, "vm config restore")[0].Response; got != "a\nb\n" {
		t.Errorf("list of the configs = %q, want a and b", got)
	}
	check("active config after the list and the unknown name", active, ns.vmConfig)
}

func TestVMConfigClone(t *testing.T) {
	base := func(id int, name string) BaseConfig {
		c := NewVMConfig().BaseConfig
		c.UUID = "u-" + name
		c.Memory = uint64(4096 + id)
		c.Tags["k"] = name
		// the VLAN of a network and the text of a bond are stale
		c.Networks = NetConfigs{
			{VLAN: 5, Alias: "100", Bridge: DefaultBridge, Tap: "t0", MAC: "00:00:00:00:00:01", GeneratedMAC: true, Driver: DefaultKVMDriver, IP4: "10.0.0.1", IP6: "fe80::1"},
			{VLAN: 6, Alias: "200", Bridge: "br1", Tap: "t1", MAC: "00:00:00:00:00:02", Driver: "virtio-net-pci", QinQ: true},
			{VLAN: DisconnectedVLAN, Alias: "gone", Bridge: "br2", Tap: "t2", MAC: "00:00:00:00:00:03", Driver: DefaultKVMDriver},
		}
		c.Bonds = BondConfigs{{Mode: "active-backup", LACP: "off", Fallback: true, Interfaces: []int{0, 1}, Raw: "0,1,2,balance-slb,active"}}
		return c
	}
	kvmConfig := NewVMConfig().KVMConfig
	kvmConfig.QemuPath = "no-such-qemu"
	kvmConfig.Disks = DiskConfigs{{Path: "/d", SnapshotPath: "/snap"}}

	k, c, a := testVM(KVM, VM_RUNNING).(*KvmVM), testVM(CONTAINER, VM_RUNNING).(*ContainerVM), testVM(ANDROID, VM_RUNNING).(*AndroidVM)
	k.ID, k.Name, k.BaseConfig = 1, "k1", base(1, "k1")
	k.KVMConfig = kvmConfig.Copy()
	k.KernelPath = "/kernel"
	c.ID, c.Name, c.BaseConfig = 2, "c1", base(2, "c1")
	c.ContainerConfig = NewVMConfig().ContainerConfig
	c.FilesystemPath = "/fs"
	c.VolumePaths = map[string]string{"/v": "/w"}
	a.ID, a.Name, a.BaseConfig = 3, "a1", base(3, "a1")
	a.KVMConfig = kvmConfig.Copy()
	a.AndroidConfig = NewVMConfig().AndroidConfig
	a.AVDName = "avd"

	for _, tc := range []struct {
		target, name string
		config       func() VMConfig // of the VM
	}{
		{"k1", "k1", func() VMConfig { return VMConfig{BaseConfig: k.BaseConfig, KVMConfig: k.KVMConfig} }},
		{"1", "k1", func() VMConfig { return VMConfig{BaseConfig: k.BaseConfig, KVMConfig: k.KVMConfig} }},
		{"c1", "c1", func() VMConfig { return VMConfig{BaseConfig: c.BaseConfig, ContainerConfig: c.ContainerConfig} }},
		{"2", "c1", func() VMConfig { return VMConfig{BaseConfig: c.BaseConfig, ContainerConfig: c.ContainerConfig} }},
		{"a1", "a1", func() VMConfig {
			return VMConfig{BaseConfig: a.BaseConfig, KVMConfig: a.KVMConfig, AndroidConfig: a.AndroidConfig}
		}},
		{"3", "a1", func() VMConfig {
			return VMConfig{BaseConfig: a.BaseConfig, KVMConfig: a.KVMConfig, AndroidConfig: a.AndroidConfig}
		}},
	} {
		t.Run(tc.target, func(t *testing.T) {
			ns := vmcTNamespace(t, k, c, a)
			ns.vmConfig.Hostname = "keep"
			vmConfig := vmcTDeepCopy(t, tc.config())

			// the parts of the config that the type of the VM does not have stay
			want := vmcTDeepCopy(t, ns.vmConfig)
			want.BaseConfig = vmConfig.BaseConfig
			switch tc.name {
			case "k1":
				want.KVMConfig = vmConfig.KVMConfig
			case "c1":
				want.ContainerConfig = vmConfig.ContainerConfig
			case "a1":
				want.KVMConfig, want.AndroidConfig = vmConfig.KVMConfig, vmConfig.AndroidConfig
			}
			want = vmcTDeepCopy(t, want)
			want.UUID = ""
			for i := range want.Disks {
				want.Disks[i].SnapshotPath = ""
			}
			want.Networks = NetConfigs{
				{Alias: "100", VLAN: 100, Bridge: DefaultBridge, Driver: DefaultKVMDriver},
				{Alias: "200", VLAN: 200, Bridge: "br1", MAC: "00:00:00:00:00:02", Driver: "virtio-net-pci", QinQ: true},
				{VLAN: DisconnectedVLAN, MAC: "00:00:00:00:00:03", Driver: DefaultKVMDriver},
			}
			want.Bonds = BondConfigs{{Mode: "active-backup", LACP: "off", Fallback: true, Interfaces: []int{0, 1}, Raw: "0,1,active-backup,off"}}

			runCmdOK(t, ns, "vm config clone "+tc.target)
			if d := cmp.Diff(want, ns.vmConfig, vmcTConfigOpts); d != "" {
				t.Errorf("clone (-want +got):\n%s", d)
			}

			runCmdOK(t, ns, "vm config tags k changed")
			runCmdOK(t, ns, "vm config volume /v /changed")
			ns.vmConfig.Networks[0].VLAN = 1
			ns.vmConfig.Bonds[0].Interfaces[0] = 7
			if d := cmp.Diff(vmConfig, tc.config(), vmcTConfigOpts); d != "" {
				t.Errorf("a change of the clone changed the VM (-want +got):\n%s", d)
			}
		})
	}

	ns := vmcTNamespace(t, k, c, a)
	want := vmcTDeepCopy(t, ns.vmConfig)
	for _, target := range []string{"nosuch", "9", "001", "+1"} {
		if got := runCmdErr(t, ns, "vm config clone "+target); got != "vm not found: "+target {
			t.Errorf("error %q, want %q", got, "vm not found: "+target)
		}
	}
	if d := cmp.Diff(want, ns.vmConfig, vmcTConfigOpts); d != "" {
		t.Errorf("the clone of an unknown VM changed the config (-want +got):\n%s", d)
	}
}

// The second override matches the result of the first.
func TestVMConfigQemuOverride(t *testing.T) {
	ns := vmcTNamespace(t)

	show := func() (table, before, after string) {
		t.Helper()
		s := runCmdOK(t, ns, "vm config qemu-override")[0].Response
		table, rest, ok := strings.Cut(s, "\nBefore overrides:\n")
		before, after, ok2 := strings.Cut(rest, "\nAfter overrides:\n")
		if !ok || !ok2 {
			t.Fatalf("the response has no args before and after the overrides: %q", s)
		}
		return table, strings.TrimSpace(before), strings.TrimSpace(after)
	}

	const header = "id\tmatch\treplacement\n"

	table, plain, after := show()
	if table != header || after != plain || !strings.Contains(plain, "-m 2048 ") {
		t.Errorf("no override: table %q, args %q, then %q", table, plain, after)
	}

	runCmdOK(t, ns, `vm config qemu-override "-m 2048" "-m 111"`)
	runCmdOK(t, ns, `vm config qemu-override "-m 111" "-m 222"`)

	table, before, after := show()
	want := header + "0\t\"-m 2048\"\t\"-m 111\"\n1\t\"-m 111\"\t\"-m 222\"\n"
	if table != want {
		t.Errorf("table = %q, want %q", table, want)
	}
	if before != plain {
		t.Errorf("args before the overrides = %q, want %q", before, plain)
	}
	if want := strings.Replace(plain, "-m 2048", "-m 222", 1); after != want {
		t.Errorf("args after the overrides = %q, want %q", after, want)
	}

	runCmdOK(t, ns, "clear vm config qemu-override")
	if table, _, after := show(); table != header || after != plain {
		t.Errorf("after the clear: table %q and args %q", table, after)
	}

	// a result that does not split shows the error
	runCmdOK(t, ns, `vm config qemu-override -nographic "\""`)
	if _, before, after := show(); before != plain || after != "unable to apply qemu-override: a double quote has no end" {
		t.Errorf("open quote: args %q, then %q", before, after)
	}
	runCmdOK(t, ns, "clear vm config qemu-override")

	// the snapshot setting changes only a cache mode that is not given
	runCmdOK(t, ns, "vm config disks /a,virtio /b,writethrough /c,virtio,none")
	for snapshot, cache := range map[string]string{"true": "unsafe", "false": "writeback"} {
		runCmdOK(t, ns, "vm config snapshot "+snapshot)
		want := " -drive file=/a,media=disk,if=virtio,cache=" + cache +
			" -drive file=/b,media=disk,if=ide,cache=writethrough -drive file=/c,media=disk,if=virtio,cache=none "
		if _, args, _ := show(); !strings.Contains(args, want) {
			t.Errorf("snapshot %v: no %q in %q", snapshot, want, args)
		}
	}
}

func TestVMConfigString(t *testing.T) {
	labels := map[string]string{
		"uuid":                      "UUID",
		"vcpus":                     "VCPUs",
		"memory":                    "Memory",
		"snapshot":                  "Snapshot",
		"schedule":                  "Schedule host",
		"colocate":                  "Colocate",
		"coschedule":                "Coschedule limit",
		"backchannel":               "Backchannel",
		"networks":                  "Networks",
		"bonds":                     "Bonds",
		"qemu":                      "QEMU Path",
		"kernel":                    "Kernel Path",
		"initrd":                    "Initrd Path",
		"cdrom":                     "CDROM Path",
		"state":                     "State Path",
		"migrate":                   "State Path",
		"cpu":                       "CPU",
		"sockets":                   "Sockets",
		"cores":                     "Cores",
		"threads":                   "Threads",
		"machine":                   "Machine",
		"baremetal":                 "Bare metal",
		"baremetal-network-driver":  "Bare metal network driver",
		"serial-ports":              "Serial Ports",
		"virtio-ports":              "Virtio-Serial Ports",
		"vga":                       "VGA",
		"append":                    "Kernel Append",
		"disks":                     "Disks",
		"usb-use-xhci":              "Usb Use XHCI",
		"tpm-socket":                "TPM Socket",
		"bidirectional-copy-paste":  "Bidirectional Copy Paste",
		"qemu-append":               "QEMU Append",
		"filesystem":                "Filesystem Path",
		"hostname":                  "Hostname",
		"init":                      "Init",
		"preinit":                   "Pre-init",
		"fifos":                     "FIFOs",
		"android-sdk":               "SDK Path",
		"android-emulator":          "Emulator Path",
		"android-adb":               "ADB Path",
		"android-avd":               "AVD Name",
		"android-avd-dir":           "AVD Dir",
		"android-no-window":         "No Window",
		"android-console-base-port": "Console Base Port",
		"android-extra-args":        "Extra Args",
		"android-writable-system":   "Writable System",
		"android-grpc-base-port":    "GRPC Base Port",
	}

	// value returns the value on the line of label in the output of "vm config"
	value := func(out, label string) string {
		for _, line := range strings.Split(out, "\n") {
			if v, ok := strings.CutPrefix(line, label+":"); ok {
				return strings.TrimSpace(v)
			}
		}
		return "no line for " + label
	}

	for _, tc := range vmcTFields {
		t.Run(tc.name, func(t *testing.T) {
			ns := vmcTNamespace(t)
			ns.vmConfig.QemuPath = vmcTFakeQEMU(t)
			runCmdOK(t, ns, "vm config "+tc.name+" "+tc.set)

			out := strings.ReplaceAll(runCmdOK(t, ns, "vm config")[0].Response, *f_iomBase, "FILES")
			if got := value(out, labels[tc.name]); got != tc.shown {
				t.Errorf("%q shows %q, want %q", labels[tc.name], got, tc.shown)
			}
		})
	}

	ns := vmcTNamespace(t)
	runCmdOK(t, ns, "vm config tags k v")
	runCmdOK(t, ns, "vm config volume /k /v")
	out := runCmdOK(t, ns, "vm config")[0].Response
	if got := value(out, "Tags"); got != `{"k":"v"}` {
		t.Errorf("tags = %q", got)
	}
	if !strings.Contains(out, " /k -> /v\n") {
		t.Errorf("the volume is not in the output:\n%s", out)
	}

	if got := value((&BaseConfig{}).String(""), "Tags"); got != "{}" {
		t.Errorf("nil tags = %q, want {}", got)
	}
}

// vmcTSeeker is a reader that cannot go back to its start.
type vmcTSeeker struct{ io.Reader }

func (vmcTSeeker) Seek(int64, int) (int64, error) { return 0, errors.New("no seek") }

// vmcTFullWriter is a writer that always fails.
type vmcTFullWriter struct{}

func (vmcTFullWriter) Write([]byte) (int, error) { return 0, errors.New("no space") }

func TestVMConfigReadErrors(t *testing.T) {
	vmcTNamespace(t)

	broken := filepath.Join(t.TempDir(), "qemu")
	if err := os.WriteFile(broken, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	const qemu = "vm config qemu no-such-qemu\n"

	for _, tc := range []struct{ name, in, err string }{
		{"network", qemu + "vm config networks a,b,c,d,e,f\n", `invalid network "a,b,c,d,e,f": malformed netspec`},
		{"VLAN", qemu + "vm config networks br,\n", `invalid VLAN "": VLAN must be non-empty string`},
		{"QEMU", "vm config qemu " + broken + "\nvm config networks 100\n", "exit status 1"},
		{"override", "vm config qemu-override a\n", "malformed qemu-override line"},
		{"bond on two bridges", qemu + "vm config networks a,100 b,100\nvm config bonds 0,1,active-backup\n",
			"interfaces being bonded are not on the same bridge"},
	} {
		c := NewVMConfig()
		if err := c.ReadConfig(strings.NewReader(tc.in), "vmc-test"); err == nil || !strings.Contains(err.Error(), tc.err) {
			t.Errorf("%v: error %v, want %q", tc.name, err, tc.err)
		}
	}

	// an unknown alias does not end the read
	vmTVLANs(t)
	c := NewVMConfig()
	err := c.ReadConfig(strings.NewReader(qemu+"vm config networks br,gone1 100 br,gone2,qinq\nvm config bonds 0,2,active-backup\n"+
		"vm config uuid u-1\nvm config filesystem /rootfs\n"), "vmc-test")
	if want := `invalid VLAN "gone1": unallocated`; !errors.Is(err, vlans.ErrUnallocated) || err.Error() != want {
		t.Errorf("unknown aliases: error %v, want %q", err, want)
	}
	want := NetConfigs{
		{Alias: "gone1", VLAN: UnknownVLAN, Bridge: "br", Driver: DefaultKVMDriver},
		{Alias: "100", VLAN: 100, Bridge: DefaultBridge, Driver: DefaultKVMDriver},
		{Alias: "gone2", VLAN: UnknownVLAN, Bridge: "br", Driver: DefaultKVMDriver, QinQ: true},
	}
	if d := cmp.Diff(want, c.Networks); d != "" {
		t.Errorf("networks after an unknown alias (-want +got):\n%s", d)
	}
	if len(c.Bonds) != 1 || c.Bonds[0].Bridge != "br" || c.Bonds[0].VLAN != UnknownVLAN {
		t.Errorf("bonds after an unknown alias = %+v, want one on br with VLAN %v", c.Bonds, UnknownVLAN)
	}
	if c.UUID != "u-1" || c.FilesystemPath != "/rootfs" {
		t.Errorf("UUID %q and filesystem %q after an unknown alias, want u-1 and /rootfs", c.UUID, c.FilesystemPath)
	}

	c = NewVMConfig()
	if err := c.ReadConfig(vmcTSeeker{strings.NewReader("")}, "vmc-test"); err == nil || err.Error() != "no seek" {
		t.Errorf("failed seek: error %v", err)
	}

	// each reader returns the error of its input
	for name, read := range map[string]func(r io.Reader) error{
		"base":      func(r io.Reader) error { return c.BaseConfig.ReadConfig(r, "vmc-test", &c) },
		"KVM":       func(r io.Reader) error { return c.KVMConfig.ReadConfig(r, "vmc-test", &c) },
		"container": func(r io.Reader) error { return c.ContainerConfig.ReadConfig(r, "vmc-test", &c) },
		"android":   func(r io.Reader) error { return c.AndroidConfig.ReadConfig(r, "vmc-test", &c) },
		"networks":  func(r io.Reader) error { return c.BaseConfig.ReadFieldConfig(r, "networks", "vmc-test", nil) },
		"bonds":     func(r io.Reader) error { return c.BaseConfig.ReadFieldConfig(r, "bonds", "vmc-test", nil) },
	} {
		if err := read(iotest.ErrReader(errors.New("no input"))); err == nil || err.Error() != "no input" {
			t.Errorf("failed read of %v: error %v", name, err)
		}
	}

	for name, set := range map[string]func(c *VMConfig){
		"networks":  func(c *VMConfig) { c.Networks = NetConfigs{{Alias: "100"}} },
		"bonds":     func(c *VMConfig) { c.Bonds = BondConfigs{{Mode: "active-backup"}} },
		"disks":     func(c *VMConfig) { c.Disks = DiskConfigs{{Path: "/d"}} },
		"overrides": func(c *VMConfig) { c.QemuOverride = QemuOverrides{{"a", "b"}} },
	} {
		c := NewVMConfig()
		set(&c)
		if err := c.WriteConfig(vmcTFullWriter{}); err == nil || err.Error() != "no space" {
			t.Errorf("failed write of %v: error %v", name, err)
		}
	}
}

// A bond with an unknown interface, or with interfaces on two VLANs, is only a warning.
func TestVMConfigReadBondWarnings(t *testing.T) {
	for _, tc := range []struct{ name, networks, spec, warning string }{
		{"unknown interface", "br1,100", "0,5,active-backup", "no such interface 5 for vm u-1"},
		{"two VLANs", "br1,100 br1,200,qinq", "0,1,active-backup", "interface 1 on vm u-1 is not on VLAN 100"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vmcTNamespace(t)
			ring := vmcTLog(t, log.WARN)

			c := vmcTRead(t, []byte("vm config qemu no-such-qemu\nvm config uuid u-1\nvm config networks "+tc.networks+"\nvm config bonds "+tc.spec+"\n"))
			if len(c.Bonds) != 1 {
				t.Fatalf("bonds = %+v, want one bond", c.Bonds)
			}

			b := c.Bonds[0]
			if b.Raw != tc.spec || b.Bridge != "br1" || b.VLAN != 100 || b.QinQ != strings.Contains(tc.networks, "qinq") {
				t.Errorf("bond = %+v", b)
			}
			if got := strings.Join(ring.Dump(), ""); !strings.Contains(got, tc.warning) {
				t.Errorf("warnings %q, want %q", got, tc.warning)
			}
		})
	}
}

// A file that an older version wrote has no quotes around a value with a space,
// and it has the quotes of a value as they are.
func TestSavedFormOldVersion(t *testing.T) {
	for _, tc := range []struct {
		line string
		set  func(c *VMConfig)
	}{
		{"hostname a b", func(c *VMConfig) { c.Hostname = "a" }},
		{`hostname "x"`, func(c *VMConfig) { c.Hostname = `"x"` }},
		{`hostname "a`, func(c *VMConfig) { c.Hostname = `"a` }},
		{"vga ", func(c *VMConfig) { c.Vga = "" }},
		{`append color=#fff "x y"`, func(c *VMConfig) { c.Append = []string{"color=#fff", "x y"} }},
		{`append C:\new it's a"b "x y"`, func(c *VMConfig) { c.Append = []string{`C:\new`, "it's", `a"b`, "x y"} }},
		{`append "a\u00a0b"`, func(c *VMConfig) { c.Append = []string{"a\u00a0b"} }},
		{`append "a b"c`, func(c *VMConfig) { c.Append = []string{`"a`, `b"c`} }},
		{"append `a b`", func(c *VMConfig) { c.Append = []string{"`a", "b`"} }},
		{"append ", func(c *VMConfig) { c.Append = []string{""} }},
		{"qemu-override a b c", func(c *VMConfig) { c.QemuOverride = QemuOverrides{{"a", "b"}} }},
		{`qemu-override "" "\"\""`, func(c *VMConfig) { c.QemuOverride = QemuOverrides{{"", `""`}} }},
		{"disks /a b", func(c *VMConfig) { c.Disks = DiskConfigs{{Path: "/a"}, {Path: filepath.Join(*f_iomBase, "b")}} }},
		{"bonds 0,1,active-backup 2,3,balance-slb,off,up", func(c *VMConfig) {
			c.Bonds = BondConfigs{
				{Mode: "active-backup", LACP: "active", Fallback: true, Interfaces: []int{0, 1}, VLAN: -1, Raw: "0,1,active-backup"},
				{Mode: "balance-slb", LACP: "off", Fallback: true, Interfaces: []int{2, 3}, VLAN: -1, Name: "up", Raw: "2,3,balance-slb,off,up"},
			}
		}},
	} {
		t.Run(tc.line, func(t *testing.T) {
			vmcTNamespace(t)

			want := NewVMConfig()
			tc.set(&want)
			if d := cmp.Diff(want, vmcTRead(t, []byte("vm config "+tc.line+"\n")), vmcTConfigOpts); d != "" {
				t.Errorf("config (-want +got):\n%s", d)
			}
		})
	}
}

// Bug: a saved value with a space, a quote, or a newline did not come back, or
// its line was not the same command.
func TestSavedFormExact(t *testing.T) {
	cliTMesh(t)

	for _, s := range []string{
		"/a b", "/a\tb", "/a\nvm kill all", "/a\r", `/a"b`, `/a\nb`, "/a\u00a0b", "/a'b", "/a#b", `"/x"`, "", " ",
	} {
		t.Run(fmt.Sprintf("%q", s), func(t *testing.T) {
			ns := vmcTNamespace(t)

			want := NewVMConfig()
			want.QemuPath = "no-such-qemu"
			want.KernelPath, want.Vga, want.Hostname = s, s, s
			want.Append, want.Init = []string{s, "x", s}, []string{s}
			want.Tags = map[string]string{"k" + s: s}
			want.VolumePaths = map[string]string{"/k" + s: "/v" + s}
			want.QemuOverride = QemuOverrides{{Match: s, Repl: s}}
			if filepath.IsAbs(s) {
				want.Disks = DiskConfigs{{Path: s, Interface: "virtio"}, {Path: "/z"}}
			}
			want.Networks = NetConfigs{
				{Alias: "100", VLAN: 100, Bridge: "br", Driver: DefaultKVMDriver},
				{Alias: "100", VLAN: 100, Bridge: "br", Driver: DefaultKVMDriver},
			}
			want.Bonds = BondConfigs{{Mode: "active-backup", LACP: "active", Fallback: true, Interfaces: []int{0, 1}, Bridge: "br", VLAN: 100, Name: "n" + s}}

			written := vmcTWrite(t, want)
			if d := cmp.Diff(want, vmcTRead(t, written), vmcTConfigOpts, vmcTIgnoreRaw); d != "" {
				t.Errorf("read of the file (-want +got):\n%s\nwritten:\n%s", d, written)
			}

			for _, line := range strings.Split(strings.TrimSuffix(string(written), "\n"), "\n") {
				// a command makes a relative path absolute
				if strings.HasPrefix(line, "vm config qemu ") {
					continue
				}
				if strings.HasPrefix(line, "vm config kernel ") && !filepath.IsAbs(s) {
					ns.vmConfig.KernelPath = s
					continue
				}
				runCmdOK(t, ns, line)
			}
			// the launch sets the bridge and the VLAN of a bond
			for i := range ns.vmConfig.Bonds {
				ns.vmConfig.Bonds[i].Bridge, ns.vmConfig.Bonds[i].VLAN = "br", 100
			}
			if d := cmp.Diff(want, ns.vmConfig, vmcTConfigOpts, vmcTIgnoreRaw); d != "" {
				t.Errorf("run of the commands (-want +got):\n%s\nwritten:\n%s", d, written)
			}
		})
	}
}

// The QEMU path has its own test, because a command makes it absolute.
func TestSavedQemuPath(t *testing.T) {
	vmcTNamespace(t)

	want := NewVMConfig()
	want.QemuPath = "/opt/my qemu/kvm"

	written := vmcTWrite(t, want)
	if got := vmcTRead(t, written).QemuPath; got != want.QemuPath {
		t.Errorf("read back %q, want %q\nwritten:\n%s", got, want.QemuPath, written)
	}
}

func TestParseMapConfig(t *testing.T) {
	for _, tc := range []struct{ line, key, value string }{
		{"vm config tags", "", ""},
		{"vm config", "", ""},
		{`vm config tags "a b" "c \"d\""`, "a b", `c "d"`},
		{`vm config tags "a b"`, "a b", ""},
		{`vm config tags "a" b c`, "a", "b c"},
		{"vm config tags a", "a", ""},
		{"vm config tags a b  c", "a", "b  c"},
		{`vm config tags 'a' "b"`, "'a'", `"b"`},
		{`vm config tags "a"b c`, `"a"b`, "c"},
		{"vm\tconfig\ttags\ta\tb c ", "a", "b c"},
		{"vm config tags\t\"a\"\t\"b\"", "a", "b"},
	} {
		if key, value := parseMapConfig(tc.line); key != tc.key || value != tc.value {
			t.Errorf("%q: key %q and value %q, want %q and %q", tc.line, key, value, tc.key, tc.value)
		}
	}
}

// With no config, the NIC drivers come from the QEMU of the namespace.
func TestReadNetworksNamespaceConfig(t *testing.T) {
	ns := vmcTNamespace(t)
	ns.vmConfig.QemuPath = vmcTFakeQEMU(t)

	var c BaseConfig
	if err := c.ReadFieldConfig(strings.NewReader("vm config networks 100,e1000\n"), "networks", ns.Name, nil); err != nil {
		t.Fatal(err)
	}

	// without the drivers, the spec is the bridge 100 and the VLAN e1000
	want := NetConfigs{{Alias: "100", VLAN: 100, Bridge: DefaultBridge, Driver: "e1000"}}
	if d := cmp.Diff(want, c.Networks); d != "" {
		t.Errorf("networks (-want +got):\n%s", d)
	}
}
