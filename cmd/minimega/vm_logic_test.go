// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/internal/ron"
	"github.com/sandia-minimega/minimega/v2/internal/vlans"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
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
		{"name like an option", BondConfig{Name: "off", Mode: "active-backup", LACP: "active", Fallback: true, Interfaces: []int{0, 1}}, "0,1,active-backup,active,off"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vm := vmTKVM(t, 1, "vm0", NetConfig{Alias: "100", VLAN: 100}, NetConfig{Alias: "100", VLAN: 100})
			vm.Bonds = BondConfigs{tc.bond.Copy()}
			ns := vmcTNamespace(t, vm)

			runCmdOK(t, ns, "vm config clone vm0")
			want, err := ParseBondConfig(tc.want)
			if err != nil {
				t.Fatal(err)
			}
			want.Raw = tc.want
			if d := cmp.Diff(BondConfigs{*want}, ns.vmConfig.Bonds, vmcTConfigOpts); d != "" {
				t.Errorf("bonds of the clone (-want +got):\n%s", d)
			}
			if d := cmp.Diff(BondConfigs{tc.bond}, vm.Bonds, vmcTConfigOpts); d != "" {
				t.Errorf("bonds of the VM (-want +got):\n%s", d)
			}

			// a failed clone must not leave a bond that a launch does not create
			vm.Networks[0].Alias = ""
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
			if d := cmp.Diff(want, got.Networks); d != "" {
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

func TestVMTypes(t *testing.T) {
	vmcTNamespace(t)

	for _, want := range []VMType{KVM, CONTAINER, ANDROID} {
		got, err := findVMType(map[string]bool{"other": true, want.String(): true})
		if got != want || err != nil {
			t.Errorf("type of %q = %v, error %v", want, got, err)
		}
	}
	if _, err := findVMType(map[string]bool{"KVM": true}); err == nil || err.Error() != "invalid VMType" {
		t.Errorf("unknown type: error %v", err)
	}
	if vm, err := NewVM("x", "vmc-test", 0, NewVMConfig()); vm != nil || err == nil || err.Error() != "unknown VM type" {
		t.Errorf("new VM of type 0 = %v, error %v", vm, err)
	}

	old := validMACPrefix
	validMACPrefix = nil
	t.Cleanup(func() { validMACPrefix = old })
	cfg := NewVMConfig()
	cfg.Networks = NetConfigs{{VLAN: 100}}
	_, err := NewVM("x", "vmc-test", CONTAINER, cfg)
	wantErr(t, err, "no usable MAC prefixes")
}

// A VM keeps the record of its interfaces when an interface or its bridge is not
// usable. The bond is only a record, because minimega has no bridge br1.
func TestVMNetworkErrors(t *testing.T) {
	nets := NetConfigs{{VLAN: 1, Bridge: "br1", Tap: "t0"}, {VLAN: 1, Bridge: "br2", Tap: "t1"}, {VLAN: DisconnectedVLAN, Tap: "t2"}}

	vm := vmTKVM(t, 1, "vm0", nets...)
	vm.Bonds = BondConfigs{{Name: "b0", Bridge: "br1", Interfaces: []int{0}}}
	ns := vmcTNamespace(t, vm)
	nsTTool(t, "ovs-vsctl", "echo no switch; exit 1")

	for _, tc := range []struct{ cmd, err string }{
		{"vm net connect vm0 3 100", "no network 3, VM only has 3 networks"},
		{"vm net connect vm0 0 100", "no switch"},
		{"vm net connect vm0 2 100", "no switch"},
		{"vm net connect vm0 0 5000", "invalid VLAN"},
		{"vm net disconnect vm0 -1", "no network -1, VM only has 3 networks"},
		{"vm net disconnect vm0 0", "no switch"},
		{"vm net disconnect vm0 2", ""},
		{"vm net bond vm0 0,1 active-backup active", "interfaces being bonded are not on the same bridge"},
		{"vm net bond vm0 0,9 active-backup active", "interface 9 not found for vm vm0"},
		{"vm net bond vm0 0 active-backup active", "no switch"},
		{"vm net bond vm0 0,1 active-backup active name QinQ", "invalid bond name: QinQ"},
		{"vm net bond vm0 0,1 active-backup active no-lacp-fallback name no-lacp-fallback", "invalid bond name: no-lacp-fallback"},
		{"vm net bond vm0 0,1 active-backup active name a,b", "invalid bond name: a,b"},
		{"clear vm net bond vm0 nosuch", "bond nosuch doesn't exist on VM vm0"},
		{"clear vm net bond vm0", ""},
		{"qos add vm0 3 loss 5", "invalid tap index specified: 3"},
		{"qos add vm0 0 loss 5", "no switch"},
		{"clear qos vm0 3", "invalid tap index specified: 3"},
		{"clear qos vm0 0", "no switch"},
		{"clear qos vm0 all", "no switch"},
	} {
		if got := runCmd(t, ns, tc.cmd)[0].Error; (got == "") != (tc.err == "") || !strings.Contains(got, tc.err) {
			t.Errorf("%q: error %q, want %q", tc.cmd, got, tc.err)
		}
	}

	if d := cmp.Diff(nets, vm.Networks); d != "" {
		t.Errorf("networks (-want +got):\n%s", d)
	}
	if len(vm.Bonds) != 0 {
		t.Errorf("bonds after the clear: %v, want none", vm.Bonds)
	}
}

// The path of the state, of the disks, and each other path of a saved
// configuration can have a space.
func TestSavedPathsWithSpace(t *testing.T) {
	vmcTNamespace(t)

	const p = "/my dir/a  b"
	want := NewVMConfig()
	for _, path := range []*string{&want.QemuPath, &want.KernelPath, &want.InitrdPath, &want.CdromPath, &want.MigratePath,
		&want.TpmSocketPath, &want.FilesystemPath, &want.Preinit,
		&want.SDKPath, &want.EmulatorPath, &want.ADBPath, &want.AVDDir} {
		*path = p
	}
	want.Disks = DiskConfigs{{Path: p}, {Path: p + "2"}}

	written := vmcTWrite(t, want)
	if d := cmp.Diff(want, vmcTRead(t, written), vmcTConfigOpts); d != "" {
		t.Errorf("read of the file (-want +got):\n%s\nwritten:\n%s", d, written)
	}
}

func TestKillEndedVM(t *testing.T) {
	vm := vmTKVM(t, 1, "vm0")
	vm.State = VM_QUIT
	wantErr(t, vm.Kill(), "invalid VM state to kill: 1 QUIT")
}

func TestVMInfoQinQ(t *testing.T) {
	vm := vmTKVM(t, 1, "vm0", NetConfig{Tap: "t0", VLAN: 1, QinQ: true}, NetConfig{Tap: "t1", VLAN: 2},
		NetConfig{Tap: "t2", VLAN: 3, QinQ: true}, NetConfig{Tap: "t3", VLAN: 4})
	vm.Bonds = BondConfigs{{Name: "b0", VLAN: 3, QinQ: true, Interfaces: []int{1, 2}}, {Name: "b1", VLAN: 4, Interfaces: []int{3}}}

	if got, err := vm.Info("qinq"); got != "[t0 (1), b0 (3)]" || err != nil {
		t.Errorf("qinq column %q, error %v, want the free interface and the bond", got, err)
	}
}

func TestVMConflictWarning(t *testing.T) {
	ring := vmcTLog(t, log.WARN)
	const mac = "00:00:00:00:00:0a"
	a, b, c := vmTKVM(t, 1, "a", NetConfig{MAC: mac, VLAN: 1}), vmTKVM(t, 2, "b", NetConfig{MAC: mac, VLAN: 2}), vmTKVM(t, 3, "c", NetConfig{MAC: mac, VLAN: 1})
	a.UUID, b.UUID, c.UUID = "a", "b", "c"

	for _, tc := range []struct {
		vm   *KvmVM
		want bool
	}{{b, false}, {c, true}} {
		if err := a.conflicts(tc.vm.BaseVM); err != nil {
			t.Errorf("VM %v: %v", tc.vm.Name, err)
		}
		if got := strings.Contains(strings.Join(ring.Dump(), ""), "duplicate MAC/VLAN: "+mac); got != tc.want {
			t.Errorf("VM %v: warning %v, want %v", tc.vm.Name, got, tc.want)
		}
	}
}

// The files of a VM that cannot be written or removed are errors.
func TestVMFileErrors(t *testing.T) {
	vm := vmTKVM(t, 1, "vm0")
	vmcTNamespace(t)
	vm.UUID, vm.instancePath = "u", filepath.Join(*f_base, "gone")
	alias := filepath.Join(*f_base, "namespaces", vm.Namespace, vm.UUID)

	wantErr(t, vm.writeTaps(), "write instance taps file")
	wantErr(t, writeVMConfig(vm), "no such file")

	if err := os.WriteFile(filepath.Join(*f_base, "namespaces"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	wantErr(t, vm.createInstancePathAlias(), "unable to create namespace dir")
	if err := os.Remove(filepath.Join(*f_base, "namespaces")); err != nil {
		t.Fatal(err)
	}

	if err := vm.createInstancePathAlias(); err != nil {
		t.Fatal(err)
	}
	if got, err := os.Readlink(alias); got != vm.instancePath || err != nil {
		t.Errorf("alias %q, error %v, want %q", got, err, vm.instancePath)
	}
	// the alias has no target
	wantErr(t, vm.createInstancePathAlias(), "file exists")
	if err := os.Mkdir(vm.instancePath, 0o755); err != nil {
		t.Fatal(err)
	}
	wantErr(t, vm.createInstancePathAlias(), "already exists")

	// the os package refuses to remove a path that ends with a dot
	vm.instancePath += "/."
	wantErr(t, vm.Flush(), "invalid argument")
}

// A start that makes the missing folder of a VM removes the alias of the old
// folder, but not an alias to the folder of another VM.
func TestMakeInstancePathAlias(t *testing.T) {
	for _, tc := range []struct {
		name, folder string
		kept         bool
	}{
		{"own folder", "1", false},
		{"folder of another VM", "2", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vm := vmTKVM(t, 1, "vm0")
			vmcTNamespace(t)
			vm.State, vm.UUID, vm.instancePath = VM_ERROR, "u", filepath.Join(*f_base, "1")

			alias := filepath.Join(*f_base, "namespaces", vm.Namespace, vm.UUID)
			if err := os.MkdirAll(filepath.Dir(alias), 0o755); err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(*f_base, tc.folder)
			if err := os.Symlink(target, alias); err != nil {
				t.Fatal(err)
			}

			if made, err := vm.makeInstancePath(); !made || err != nil {
				t.Fatalf("makeInstancePath() = %v, %v, want a new folder", made, err)
			}
			got, err := os.Readlink(alias)
			if tc.kept && (got != target || err != nil) {
				t.Errorf("alias %q, error %v, want %q", got, err, target)
			}
			if !tc.kept && !errors.Is(err, os.ErrNotExist) {
				t.Errorf("alias %q, error %v, want no alias", got, err)
			}
		})
	}
}

// vmTStuckVM is a VM that cannot leave cc.
type vmTStuckVM struct{ *vmcTVM }

func (v *vmTStuckVM) Disconnect(*ron.Server) error { return errors.New("stuck") }

// A flush keeps a VM that cannot leave cc.
func TestFlushDisconnectError(t *testing.T) {
	for _, cmd := range []string{"vm flush vm0", "vm flush all", "vm flush"} {
		rec := &vmcTCalls{}
		k := vmTKVM(t, 1, "vm0")
		k.State = VM_QUIT
		ns := vmcTNamespace(t, &vmTStuckVM{&vmcTVM{KvmVM: k, rec: rec}})

		if got := runCmdErr(t, ns, cmd); got != "stuck" || len(rec.calls) != 0 || len(vmcTIDs(ns)) != 1 {
			t.Errorf("%v: error %q, calls %q, VMs %v", cmd, got, rec.calls, vmcTIDs(ns))
		}
	}
}
