// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/internal/vlans"
)

// vmTKVM returns a running KVM VM with a temp instance folder.
func vmTKVM(t *testing.T, id int, name string, nets ...NetConfig) *KvmVM {
	t.Helper()

	cfg := NewVMConfig()
	cfg.Networks = nets
	return &KvmVM{BaseVM: &BaseVM{BaseConfig: cfg.BaseConfig, ID: id, Name: name, Namespace: "vmc-test", Type: KVM,
		State: VM_RUNNING, instancePath: t.TempDir()}, KVMConfig: cfg.KVMConfig}
}

// vmTVLANs gives the test its own VLAN table.
func vmTVLANs(t *testing.T) {
	t.Helper()

	old := vlans.Default
	vlans.Default = vlans.NewVLANs()
	t.Cleanup(func() { vlans.Default = old })
}

// Bug: "vm config clone" failed for a bond of "vm net bond", and it used the
// first text of a bond that an interface left later.
func TestCloneBondRecord(t *testing.T) {
	for _, tc := range []struct {
		name string
		bond BondConfig
		want string
	}{
		{"vm net bond", BondConfig{Name: "b0", Mode: "balance-slb", LACP: "off", Fallback: true, Interfaces: []int{0, 1}, Bridge: "br1", VLAN: 100, Created: true}, "0,1,balance-slb,off,b0"},
		{"generated name", BondConfig{Name: "mega_bond3", Mode: "active-backup", LACP: "active", Interfaces: []int{0, 1}, Created: true}, "0,1,active-backup,active,no-lacp-fallback"},
		{"an interface left", BondConfig{Mode: "active-backup", LACP: "active", Fallback: true, Interfaces: []int{1}, Raw: "0,1,active-backup"}, "1,active-backup,active"},
		{"qinq of an interface", BondConfig{Mode: "active-backup", LACP: "active", Fallback: true, QinQ: true, Interfaces: []int{0, 1}, Raw: "0,1,active-backup"}, "0,1,active-backup"},
		{"qinq of the bond", BondConfig{Mode: "active-backup", LACP: "active", Fallback: true, QinQ: true, Interfaces: []int{0, 1}, Raw: "0,1,active-backup,qinq"}, "0,1,active-backup,qinq"},
		{"qinq of vm net bond", BondConfig{Mode: "active-backup", LACP: "active", Fallback: true, QinQ: true, Interfaces: []int{0, 1}}, "0,1,active-backup,qinq"},
		{"name like a generated one", BondConfig{Name: "mega_bond_wan", Mode: "active-backup", LACP: "active", Fallback: true, Interfaces: []int{0, 1}}, "0,1,active-backup,mega_bond_wan"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vm := vmTKVM(t, 1, "vm0", NetConfig{Raw: "100"}, NetConfig{Raw: "100"})
			vm.Bonds = BondConfigs{tc.bond.Copy()}
			ns := vmcTNamespace(t, vm)

			runCmdOK(t, ns, "vm config clone vm0")
			want, err := ParseBondConfig(tc.want)
			if err != nil {
				t.Fatal(err)
			}
			want.Raw = strings.TrimSuffix(tc.want, ",mega_bond_wan") // the text of a bond never has such a name
			if d := cmp.Diff(BondConfigs{*want}, ns.vmConfig.Bonds, vmcTConfigOpts); d != "" {
				t.Errorf("bonds of the clone (-want +got):\n%s", d)
			}
			if d := cmp.Diff(BondConfigs{tc.bond}, vm.Bonds, vmcTConfigOpts); d != "" {
				t.Errorf("bonds of the VM (-want +got):\n%s", d)
			}

			// a failed clone must not leave a bond that a launch does not create
			vm.Networks[0].Raw = "a,b,c,d,e,f"
			runCmdErr(t, ns, "vm config clone vm0")
			if ns.vmConfig.Bonds[0].Created {
				t.Error("the bond of a failed clone counts as created")
			}
		})
	}
}

// vmTSlowVM is a VM whose first sample waits for release.
type vmTSlowVM struct {
	*KvmVM
	sampled, release chan struct{}
}

func (v *vmTSlowVM) ProcStats() (map[int]*ProcStats, error) {
	select {
	case v.sampled <- struct{}{}:
	default:
	}
	<-v.release
	return v.KvmVM.ProcStats()
}

// Bug: "vm top" held the lock of the VMs while it sampled, so no other VM
// command of the namespace could run.
func TestVMTopDoesNotBlock(t *testing.T) {
	slow := &vmTSlowVM{KvmVM: vmTKVM(t, 1, "slow"), sampled: make(chan struct{}, 1), release: make(chan struct{})}
	slow.Pid = os.Getpid()
	ns := vmcTNamespace(t, slow)
	release := sync.OnceFunc(func() { close(slow.release) })
	defer release()

	rows := make(chan [][]string, 1)
	go func() { rows <- runCmd(t, ns, "vm top 0")[0].Tabular }()
	polltest.Within(t, "the start of the sample", func() { <-slow.sampled })
	polltest.Within(t, "vm tag during the sample of vm top", func() { runCmd(t, ns, "vm tag slow k v") })
	release()

	if got := <-rows; len(got) != 1 || got[0][0] != "slow" || got[0][7] != "1" {
		t.Errorf("rows of vm top = %q, want one of the VM slow with 1 process", got)
	}
}

// Bug: the sample of "vm top" read the PID with no lock.
func TestProcStatsPIDRace(t *testing.T) {
	k := vmTKVM(t, 1, "k")
	a := &AndroidVM{BaseVM: vmTKVM(t, 2, "a").BaseVM}
	vms := &VMs{m: map[int]VM{1: k, 2: a}}

	nsTRace(func(int) { vms.ProcStats(0) }, func(int) {
		for _, vm := range []*BaseVM{k.BaseVM, a.BaseVM} {
			vm.lock.Lock()
			vm.Pid = os.Getpid()
			vm.lock.Unlock()
		}
	})
}

// Bug: a saved configuration with a disconnected interface did not load, or it
// loaded with the old VLAN of a container.
func TestSavedDisconnectedNetwork(t *testing.T) {
	cliTMesh(t)
	vmcTNamespace(t)
	vmTVLANs(t)

	const mac = "00:00:00:00:00:0a"
	for _, tc := range []struct {
		name string
		net  NetConfig
	}{
		{"nothing else", NetConfig{Driver: DefaultKVMDriver}},
		{"MAC", NetConfig{Driver: DefaultKVMDriver, MAC: mac}},
		{"MAC and QinQ", NetConfig{Driver: DefaultKVMDriver, MAC: mac, QinQ: true}},
		{"old alias", NetConfig{Driver: DefaultKVMDriver, MAC: mac, Alias: "old"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := NewVMConfig()
			c.QemuPath = vmcTFakeQEMU(t)
			tc.net.VLAN = DisconnectedVLAN
			c.Networks = NetConfigs{tc.net, {Alias: "100", VLAN: 100, Bridge: DefaultBridge, Driver: DefaultKVMDriver, MAC: mac}}

			want := slices.Clone(c.Networks)
			want[0].Alias = ""

			got := NewVMConfig()
			written := vmcTWrite(t, c)
			if err := got.ReadConfig(strings.NewReader(string(written)), "vmc-test"); err != nil {
				t.Fatalf("%v\nread from:\n%s", err, written)
			}
			if d := cmp.Diff(want, got.Networks, vmcTIgnoreRaw); d != "" {
				t.Errorf("networks (-want +got):\n%s", d)
			}
		})
	}
}

// Bug: "vm net connect" to a VLAN with no alias saved the alias BLACKLISTED,
// which is a different VLAN when it is read.
func TestVLANAlias(t *testing.T) {
	cliTMesh(t)
	vmcTNamespace(t)
	vmTVLANs(t)

	for alias, vlan := range map[string]int{"vmc-test//lan1": 101, "other//lan1": 102} {
		if err := vlans.Default.AddAlias("", alias, vlan); err != nil {
			t.Fatal(err)
		}
	}

	for _, tc := range []struct{ in, want string }{
		{"lan1", "lan1"}, {"other//lan1", "other//lan1"}, {"101", "lan1"}, {"103", "103"}, {"new", "new"}, {vlans.BlacklistedVLAN, vlans.BlacklistedVLAN},
	} {
		vlan, err := lookupVLAN("vmc-test", tc.in)
		if err != nil {
			t.Fatal(err)
		}
		alias := vlanAlias("vmc-test", vlan)
		if alias != tc.want {
			t.Errorf("alias of VLAN %q (%v) = %q, want %q", tc.in, vlan, alias, tc.want)
		}
		if got, err := lookupVLAN("vmc-test", alias); got != vlan || err != nil {
			t.Errorf("%q reads as VLAN %v, error %v, want %v", alias, got, err, vlan)
		}
	}
}

// vmTBondVM is a KVM VM that changes only its record. It fails for the bond
// "bad" after the change, as a VM does when the QinQ of a tap fails.
type vmTBondVM struct{ *KvmVM }

func (v *vmTBondVM) AddBond(b *BondConfig) error {
	v.Bonds = append(v.Bonds, *b)
	if b.Name == "bad" {
		return errors.New("bond failed")
	}
	return nil
}

func (v *vmTBondVM) ClearBond(name string) error {
	n := len(v.Bonds)
	v.Bonds = slices.DeleteFunc(v.Bonds, func(b BondConfig) bool { return b.Name == name })
	if len(v.Bonds) == n {
		return fmt.Errorf("no bond %v", name)
	}
	if name == "bad" {
		return errors.New("bond failed")
	}
	return nil
}

// Bug: a bond that failed after the change of the VM was missing in the saved
// configuration, or it stayed there.
func TestBondChangeSavedAfterError(t *testing.T) {
	vm := &vmTBondVM{vmTKVM(t, 1, "vm0")}
	ns := vmcTNamespace(t, vm)
	if err := writeVMConfig(vm); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct{ cmd, err, saved string }{
		{"vm net bond vm0 0,1 active-backup active name bad", "bond failed", "0,1,active-backup,bad"},
		{"clear vm net bond vm0 bad", "bond failed", ""},
		{"vm net bond vm0 0,1 active-backup active name b0", "", "0,1,active-backup,b0"},
		{"clear vm net bond vm0 nosuch", "no bond nosuch", "0,1,active-backup,b0"},
		{"clear vm net bond vm0 b0", "", ""},
		{"vm net bond vm0 2,3 active-backup active name bad", "bond failed", "2,3,active-backup,bad"},
		{"vm net bond vm0 0,1 active-backup active name b0", "", "2,3,active-backup,bad 0,1,active-backup,b0"},
		// the first error ends the clear of all bonds
		{"clear vm net bond vm0", "bond failed", "0,1,active-backup,b0"},
	} {
		if got := runCmd(t, ns, tc.cmd)[0].Error; got != tc.err {
			t.Errorf("%q: error %q, want %q", tc.cmd, got, tc.err)
		}
		if _, got := savedBonds(t, vm.instancePath); got != tc.saved {
			t.Errorf("%q: saved bonds %q, want %q", tc.cmd, got, tc.saved)
		}
	}
}

// Bug: "clear vm net bond" failed for a bond that no launch has made.
func TestClearBondNotMade(t *testing.T) {
	vm := vmTKVM(t, 1, "vm0")
	vm.Bonds = BondConfigs{{Mode: "active-backup", Interfaces: []int{0, 1}}, {Name: "b1", Mode: "active-backup", Interfaces: []int{2, 3}}}
	ns := vmcTNamespace(t, vm)
	nsTTool(t, "ovs-vsctl", "echo no switch; exit 1")

	runCmdOK(t, ns, "clear vm net bond vm0")
	names, err := os.ReadFile(vm.path("bonds"))
	if _, saved := savedBonds(t, vm.instancePath); saved != "" || len(names) != 0 || err != nil || len(vm.Bonds) != 0 {
		t.Errorf("bonds %v, saved bonds %q, bonds file %q, error %v, want none", vm.Bonds, saved, names, err)
	}

	// a clear that fails changes nothing
	vm.Bonds = BondConfigs{{Name: "b2", Mode: "active-backup", Interfaces: []int{0, 1}}}
	blockBondsFile(t, vm.instancePath)
	if got := runCmdErr(t, ns, "clear vm net bond vm0 b2"); !strings.Contains(got, "unable to write bonds") || vm.State != VM_RUNNING {
		t.Errorf("error %q and state %v, want an error about the bonds file and %v", got, vm.State, VM_RUNNING)
	}
	if _, saved := savedBonds(t, vm.instancePath); len(vm.Bonds) != 1 || vm.Bonds[0].Name != "b2" || !strings.Contains(saved, "b2") {
		t.Errorf("bonds %v and saved bonds %q after the error, want b2", vm.Bonds, saved)
	}
}

// Bug: "clear optimize" and "clear optimize affinity" reported success when the
// affinity of a running VM did not change.
func TestClearOptimizeAffinityError(t *testing.T) {
	ns := nsTNew(t, "optimize")
	nsTTaskset(t, "exit 0")
	ns.VMs.m[1] = pidVM{VM: nsTVM(1, ns.Name, "a"), pid: os.Getpid()}

	for _, cmd := range []string{"clear optimize affinity", "clear optimize"} {
		nsTTaskset(t, "exit 0")
		runCmdOK(t, ns, "optimize affinity true")
		nsTTaskset(t, "exit 1")
		if got := runCmd(t, ns, cmd)[0].Error; !strings.Contains(got, "unable to clear affinity") {
			t.Errorf("%q: error %q, want one about the affinity", cmd, got)
		}

		nsTTaskset(t, "exit 0")
		runCmdOK(t, ns, cmd)
		if ns.affinityOn() {
			t.Errorf("%q: affinity is still on", cmd)
		}
		// nothing to do is not an error
		runCmdOK(t, ns, cmd)
	}
}

// Bug: a line with one word or no words ended minimega, and a read error gave wrong values.
func TestHostStatsMemoryBadLines(t *testing.T) {
	for _, tc := range []struct {
		name, in    string
		total, used int
		err         string
	}{
		{"short lines", "MemTotal: 4096 kB\n\nMemFree: 1024 kB\nBuffers:\nCached: 1024 kB\n", 4, 2, ""},
		{"long line", "MemTotal: 4096 kB\n" + strings.Repeat("x", 1<<17) + "\nMemFree: 1024 kB\n", 0, 0, "reading meminfo"},
	} {
		vmTHostProc(t, map[string]string{"meminfo": tc.in})
		total, used, err := hostStatsMemory()
		if total != tc.total || used != tc.used || (err == nil) != (tc.err == "") || err != nil && !strings.Contains(err.Error(), tc.err) {
			t.Errorf("%v: %v and %v, error %v, want %v and %v, error %q", tc.name, total, used, err, tc.total, tc.used, tc.err)
		}
	}
}
