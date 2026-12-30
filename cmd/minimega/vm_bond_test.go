// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"

	"github.com/sandia-minimega/minimega/v2/internal/bridge"
	"github.com/sandia-minimega/minimega/v2/internal/testenv"
	"github.com/sandia-minimega/minimega/v2/internal/vlans"
)

// Bug: an interface that vm net connect or vm net disconnect took out of its
// bond stayed in the bond in vm info and in the saved configuration.
func TestVMNetLeavesBond(t *testing.T) {
	testenv.RequirePrivileged(t, "ovs-vsctl")

	const br1, br2 = "mmbond_br1", "mmbond_br2"

	originalVLANs, originalBase := vlans.Default, *f_base
	t.Cleanup(func() { vlans.Default, *f_base = originalVLANs, originalBase })
	*f_base = t.TempDir()

	const writeErr = "unable to write bonds"
	blockBonds := func(vm *KvmVM) { blockBondsFile(t, vm.instancePath) }

	for _, tt := range []struct {
		name    string
		prepare func(vm *KvmVM)
		cmds    []string
		wantErr string // of the last command
		info    string // the bond column of vm info
		saved   string // the bonds in the configuration
		nets    string // the networks in the configuration, if not empty
		names   string // the bonds file
		members []string
		port    string // the VLANs of the ports of the taps on the bridge
	}{
		{name: "no change", info: "[b0 (mmbond0 mmbond1)]", saved: "0,1,active-backup,b0", names: "b0",
			members: []string{"mmbond0", "mmbond1"}},
		{name: "disconnect", cmds: []string{"vm net disconnect vm0 0"},
			info: "[b0 (mmbond1)]", saved: "1,active-backup,active,b0", names: "b0", members: []string{"mmbond1"}},
		{name: "connect to another bridge", cmds: []string{"vm net connect vm0 0 lan2 " + br2},
			info: "[b0 (mmbond1)]", saved: "1,active-backup,active,b0", nets: br2 + ",lan2 " + br1 + ",lan1", names: "b0", members: []string{"mmbond1"}},
		{name: "connect to the same VLAN", cmds: []string{"vm net connect vm0 1 lan1"},
			info: "[b0 (mmbond0)]", saved: "0,active-backup,active,b0", names: "b0", members: []string{"mmbond0"}},
		{name: "connect all", cmds: []string{"vm net connect vm0 0 lan2", "vm net connect vm0 1 lan2"}, info: "[]"},
		{name: "clear", cmds: []string{"vm net connect vm0 0 lan2", "clear vm net bond vm0"}, info: "[]", port: "102 101"},
		{name: "remove fails", prepare: func(vm *KvmVM) { vm.Networks[0].Tap = "mmnone" },
			cmds: []string{"vm net disconnect vm0 0"}, wantErr: "unknown tap: mmnone",
			info: "[b0 (mmnone mmbond1)]", saved: "0,1,active-backup,b0", names: "b0",
			members: []string{"mmbond0", "mmbond1"}},
		{name: "connect fails after the remove", prepare: func(*KvmVM) {
			// the bridge refuses a tap that it already has
			br, _ := bridges.Lookup(br2)
			br.RecoverTap("mmbond0", "", 0, false)
			br.RecoverTap("mmbond1", "", 0, false)
		}, cmds: []string{"vm net disconnect vm0 1", "vm net connect vm0 0 lan2 " + br2},
			wantErr: "tap already on bridge", info: "[]"},
		{name: "disconnect fails to write the bonds", prepare: blockBonds,
			cmds: []string{"vm net disconnect vm0 0"}, wantErr: writeErr,
			info: "[b0 (mmbond1)]", saved: "1,active-backup,active,b0", nets: `"" ` + br1 + ",lan1",
			members: []string{"mmbond1"}},
		{name: "connect fails to write the bonds", prepare: blockBonds,
			cmds: []string{"vm net connect vm0 0 lan2"}, wantErr: writeErr,
			info: "[b0 (mmbond1)]", saved: "1,active-backup,active,b0", nets: br1 + ",lan2 " + br1 + ",lan1",
			members: []string{"mmbond1"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			const vlan = 101
			vlans.Default = vlans.NewVLANs()
			for i, alias := range []string{"lan1", "lan2"} {
				if err := vlans.Default.AddAlias("bond", alias, vlan+i); err != nil {
					t.Fatal(err)
				}
			}

			dir := filepath.Join(t.TempDir(), "1")
			if err := os.Mkdir(dir, 0755); err != nil {
				t.Fatal(err)
			}
			cfg := NewVMConfig()
			vm := &KvmVM{BaseVM: &BaseVM{BaseConfig: cfg.BaseConfig, ID: 1, Name: "vm0", Namespace: "bond",
				Type: KVM, State: VM_RUNNING, instancePath: dir}, KVMConfig: cfg.KVMConfig}
			vm.Tags = map[string]string{}
			ns := &Namespace{Name: "bond", Hosts: map[string]bool{hostname: true}, VMs: VMs{m: map[int]VM{1: vm}}}
			addTestNamespace(t, ns)

			// runs after the destroy of the bridges, which keeps a tap that left them
			t.Cleanup(func() {
				bridge.DestroyTap("mmbond0")
				bridge.DestroyTap("mmbond1")
			})
			for _, name := range []string{br1, br2} {
				t.Cleanup(func() {
					if err := bridges.DestroyBridge(name); err != nil {
						t.Errorf("destroy %v: %v", name, err)
					}
				})
				if _, err := bridges.Get(name); err != nil {
					t.Fatal(err)
				}
			}

			br, _ := bridges.Lookup(br1)
			for _, tap := range []string{"mmbond0", "mmbond1"} {
				if _, err := br.CreateTap(tap, "", vlan); err != nil {
					t.Fatal(err)
				}
				vm.Networks = append(vm.Networks, NetConfig{Alias: "lan1", VLAN: vlan, Bridge: br1, Tap: tap})
			}

			runCmdOK(t, ns, "vm net bond vm0 0,1 active-backup active name b0")
			if tt.prepare != nil {
				tt.prepare(vm)
			}
			for i, cmd := range tt.cmds {
				if tt.wantErr == "" || i < len(tt.cmds)-1 {
					runCmdOK(t, ns, cmd)
				} else if err := runCmdErr(t, ns, cmd); !strings.Contains(err, tt.wantErr) {
					t.Errorf("%q: got error %q, want %q", cmd, err, tt.wantErr)
				}
			}

			if got, err := vm.Info("bond"); err != nil || got != tt.info {
				t.Errorf("bond column: got %q, error %v, want %q", got, err, tt.info)
			}

			config, saved := savedBonds(t, dir)
			if saved != tt.saved {
				t.Errorf("saved bonds: got %q, want %q", saved, tt.saved)
			}
			if tt.nets != "" && !strings.Contains(config, "vm config networks "+tt.nets+"\n") {
				t.Errorf("saved configuration: got %q, want the networks %q", config, tt.nets)
			}

			if tt.wantErr != writeErr {
				if names, err := os.ReadFile(filepath.Join(dir, "bonds")); err != nil || string(names) != tt.names {
					t.Errorf("bonds file: got %q, error %v, want %q", names, err, tt.names)
				}
			}

			for _, info := range bridges.Info() {
				if info.Name != br1 {
					continue
				}
				members := info.Bonds["b0"]
				slices.Sort(members)
				if diff := cmp.Diff(tt.members, members); diff != "" {
					t.Errorf("members of the bond on the bridge (-want +got):\n%v", diff)
				}
			}

			if tt.port != "" {
				if got, err := processWrapper("ovs-vsctl", "get", "Port", "mmbond0", "tag", "--", "get", "Port", "mmbond1", "tag"); err != nil ||
					strings.Join(strings.Fields(got), " ") != tt.port {
					t.Errorf("tags of the ports: got %q, error %v, want %q", got, err, tt.port)
				}
			}

			// recovery and a new launch read this configuration
			if tt.name == "connect to another bridge" {
				cfg := NewVMConfig()
				if err := cfg.ReadConfig(strings.NewReader(config), ns.Name); err != nil {
					t.Fatalf("read the configuration: %v", err)
				}
				if len(cfg.Bonds) != 1 || cfg.Bonds[0].Bridge != br1 || !slices.Equal(cfg.Bonds[0].Interfaces, []int{1}) {
					t.Errorf("bonds after the read: %+v, want interface 1 on %v", cfg.Bonds, br1)
				}

				runCmdOK(t, ns, "clear vm net bond vm0")
				launchBonds(t, cfg)
			}
		})
	}
}

// launchBonds creates the taps and the bond of cfg, as a launch does, and checks
// that the bond b0 has the tap of interface 1 and the settings of cfg.
func launchBonds(t *testing.T, cfg VMConfig) {
	t.Helper()

	vm := &KvmVM{BaseVM: &BaseVM{BaseConfig: cfg.BaseConfig, ID: 2, Name: "vm1", Namespace: "bond", Type: KVM, instancePath: t.TempDir()}}
	vm.Tags = map[string]string{}
	if err := vm.createTaps(); err != nil {
		t.Fatal(err)
	}
	if err := vm.createBonds(); err != nil {
		t.Fatalf("launch with the saved bond: %v", err)
	}

	got, err := processWrapper("ovs-vsctl", "get", "Port", "b0", "tag", "bond_mode", "lacp", "other_config")
	if want := `101 active-backup active {lacp-fallback-ab="true"}`; err != nil || strings.Join(strings.Fields(got), " ") != want {
		t.Errorf("port of the bond: got %q, error %v, want %q", got, err, want)
	}
	if got, err := vm.Info("bond"); err != nil || got != "[b0 ("+vm.Networks[1].Tap+")]" {
		t.Errorf("bond column after the launch: got %q, error %v", got, err)
	}
}

// The VMs of one vm net bond command share the interfaces of the bond, so a
// VM that leaves its bond must not change the bond of another VM.
func TestLeaveBondsSharedInterfaces(t *testing.T) {
	interfaces := []int{0, 1, 2}
	bonds := func() BondConfigs {
		return BondConfigs{{Name: "b0", Interfaces: interfaces}, {Name: "b1", Interfaces: []int{3}}}
	}
	a := &BaseVM{BaseConfig: BaseConfig{Bonds: bonds()}, instancePath: t.TempDir()}
	b := &BaseVM{BaseConfig: BaseConfig{Bonds: bonds()}}

	for _, pos := range []int{0, 3, 4} {
		if err := a.leaveBonds(pos); err != nil {
			t.Fatal(err)
		}
	}

	if diff := cmp.Diff(BondConfigs{{Name: "b0", Interfaces: []int{1, 2}}}, a.Bonds, cmpopts.IgnoreUnexported(BondConfig{})); diff != "" {
		t.Errorf("bonds of the VM (-want +got):\n%v", diff)
	}
	if diff := cmp.Diff(bonds(), b.Bonds, cmpopts.IgnoreUnexported(BondConfig{})); diff != "" || !slices.Equal(interfaces, []int{0, 1, 2}) {
		t.Errorf("interfaces %v, bonds of the other VM (-want +got):\n%v", interfaces, diff)
	}
}

// blockBondsFile puts a folder in the place of the bonds file of the VM with the
// instance path dir, so that a write of the file fails.
func blockBondsFile(t *testing.T, dir string) {
	t.Helper()

	path := filepath.Join(dir, "bonds")
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0755); err != nil {
		t.Fatal(err)
	}
}

func TestLeaveBondsWriteError(t *testing.T) {
	vm := &BaseVM{BaseConfig: BaseConfig{Bonds: BondConfigs{{Name: "b0", Interfaces: []int{0, 1}}}, Tags: map[string]string{}},
		State: VM_RUNNING, instancePath: t.TempDir()}
	blockBondsFile(t, vm.instancePath)

	if err := vm.leaveBonds(0); err == nil || !strings.Contains(err.Error(), "unable to write bonds") {
		t.Errorf("got error %v, want one about the write of the bonds", err)
	}
	// Bug: the state was ERROR, but the VM still ran.
	if vm.State != VM_RUNNING {
		t.Errorf("state: got %v, want %v", vm.State, VM_RUNNING)
	}
}

// Bug: vm net disconnect did not save the configuration when the write of the
// bonds file failed, so the saved bond still had the interface.
func TestNetChangeSavedAfterWriteError(t *testing.T) {
	for _, cmd := range []string{"vm net disconnect ct0 0", "vm net connect ct0 0 101 br2"} {
		t.Run(cmd, func(t *testing.T) {
			dir := t.TempDir()
			cfg := NewVMConfig()
			vm := &ContainerVM{BaseVM: &BaseVM{BaseConfig: cfg.BaseConfig, ID: 1, Name: "ct0", Namespace: "bond",
				Type: CONTAINER, State: VM_QUIT, instancePath: dir}, ContainerConfig: cfg.ContainerConfig}
			vm.Tags = map[string]string{}
			vm.Networks = NetConfigs{{VLAN: 101, Bridge: "br1", Tap: "t0"}, {VLAN: 101, Bridge: "br1", Tap: "t1"}}
			vm.Bonds = BondConfigs{{Name: "b0", Mode: "active-backup", LACP: "active", Fallback: true, Interfaces: []int{0, 1}, Bridge: "br1", VLAN: 101}}
			ns := &Namespace{Name: "bond", Hosts: map[string]bool{hostname: true}, VMs: VMs{m: map[int]VM{1: vm}}}
			addTestNamespace(t, ns)

			if err := writeVMConfig(vm); err != nil {
				t.Fatal(err)
			}
			blockBondsFile(t, dir)

			if err := runCmdErr(t, ns, cmd); !strings.Contains(err, "unable to write bonds") {
				t.Errorf("got error %q, want one about the write of the bonds", err)
			}
			if vm.State != VM_QUIT {
				t.Errorf("state: got %v, want %v", vm.State, VM_QUIT)
			}

			config, saved := savedBonds(t, dir)
			if want := "1,active-backup,active,b0"; saved != want {
				t.Errorf("saved bonds: got %q, want %q", saved, want)
			}
			if strings.Contains(config, "vm config networks br1,") {
				t.Errorf("interface 0 is still on br1 in the saved configuration: %q", config)
			}
		})
	}
}

// Bug: an interface that vm net connect or vm net disconnect took off a
// container that does not run stayed in the bond of the container.
func TestStoppedContainerLeavesBond(t *testing.T) {
	originalVLANs, originalBase := vlans.Default, *f_base
	t.Cleanup(func() { vlans.Default, *f_base = originalVLANs, originalBase })
	*f_base = t.TempDir()
	vlans.Default = vlans.NewVLANs()
	if err := vlans.Default.AddAlias("bond", "lan1", 101); err != nil {
		t.Fatal(err)
	}

	for _, tt := range []struct {
		name  string
		cmds  []string
		info  string // the bond column of vm info
		saved string // the bonds in the configuration
		names string // the bonds file
	}{
		{"connect to another bridge", []string{"vm net connect ct0 0 101 br2"}, "[b0 (t1)]", "1,active-backup,active,b0", "b0"},
		{"disconnect", []string{"vm net disconnect ct0 1"}, "[b0 (t0)]", "0,active-backup,active,b0", "b0"},
		{"all", []string{"vm net disconnect ct0 0", "vm net connect ct0 1 101 br2"}, "[]", "", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			cfg := NewVMConfig()
			vm := &ContainerVM{BaseVM: &BaseVM{BaseConfig: cfg.BaseConfig, ID: 1, Name: "ct0", Namespace: "bond",
				Type: CONTAINER, State: VM_QUIT, instancePath: dir}, ContainerConfig: cfg.ContainerConfig}
			vm.Tags = map[string]string{}
			vm.Networks = NetConfigs{{Alias: "lan1", VLAN: 101, Bridge: "br1", Tap: "t0"}, {Alias: "lan1", VLAN: 101, Bridge: "br1", Tap: "t1"}}
			vm.Bonds = BondConfigs{{Name: "b0", Mode: "active-backup", LACP: "active", Fallback: true, Interfaces: []int{0, 1}, Bridge: "br1", VLAN: 101}}
			ns := &Namespace{Name: "bond", Hosts: map[string]bool{hostname: true}, VMs: VMs{m: map[int]VM{1: vm}}}
			addTestNamespace(t, ns)

			for _, cmd := range tt.cmds {
				runCmdOK(t, ns, cmd)
			}

			if got, err := vm.Info("bond"); err != nil || got != tt.info {
				t.Errorf("bond column: got %q, error %v, want %q", got, err, tt.info)
			}
			config, saved := savedBonds(t, dir)
			if saved != tt.saved {
				t.Errorf("saved bonds: got %q, want %q", saved, tt.saved)
			}
			if names, err := os.ReadFile(filepath.Join(dir, "bonds")); err != nil || string(names) != tt.names {
				t.Errorf("bonds file: got %q, error %v, want %q", names, err, tt.names)
			}

			if tt.name == "connect to another bridge" {
				read := NewVMConfig()
				if err := read.ReadConfig(strings.NewReader(config), ns.Name); err != nil {
					t.Fatalf("read the configuration: %v", err)
				}
				if len(read.Bonds) != 1 || read.Bonds[0].Bridge != "br1" || !slices.Equal(read.Bonds[0].Interfaces, []int{1}) {
					t.Errorf("bonds after the read: %+v, want interface 1 on br1", read.Bonds)
				}
			}
		})
	}
}

// Bug: vm net bond of a container that does not run used the bridge, which has
// no taps of the container.
func TestStoppedContainerAddsBond(t *testing.T) {
	nsTTool(t, "ovs-vsctl", "echo no switch; exit 1")

	for _, state := range []VMState{VM_QUIT, VM_ERROR} {
		t.Run(state.String(), func(t *testing.T) {
			vm := &ContainerVM{BaseVM: vmTKVM(t, 1, "ct0",
				NetConfig{Alias: "lan1", VLAN: 101, Bridge: "br1", Tap: "t0"},
				NetConfig{Alias: "lan1", VLAN: 101, Bridge: "br1", Tap: "t1", QinQ: true},
				NetConfig{Alias: "lan1", VLAN: 101, Bridge: "br2", Tap: "t2"},
				NetConfig{Alias: "lan1", VLAN: 101, Bridge: "br2", Tap: "t3"},
				NetConfig{VLAN: DisconnectedVLAN, Tap: "t4"},
			).BaseVM}
			vm.Type, vm.State = CONTAINER, state
			ns := vmcTNamespace(t, vm)

			const b0 = "0,1,active-backup,qinq,b0"
			for _, tc := range []struct{ cmd, err, saved, names string }{
				{"vm net bond ct0 0,1 active-backup active name b0", "", b0, "b0"},
				{"vm net bond ct0 2,3 active-backup active name b0", "bond b0 already exists on VM ct0", b0, "b0"},
				{"vm net bond ct0 1,2 active-backup active name b1", "not on the same bridge", b0, "b0"},
				{"vm net bond ct0 2,5 active-backup active name b1", "interface 5 not found for vm ct0", b0, "b0"},
				{"vm net bond ct0 4,2 active-backup active name b1", "interface 4 is not connected", b0, "b0"},
				{"vm net bond ct0 1 active-backup active name b1", "interface 1 is in bond b0", b0, "b0"},
				{"vm net bond ct0 2 active-backup active", "", b0 + " 2,active-backup,active", "b0\n"},
				{"vm net bond ct0 3 active-backup active", "", b0 + " 2,active-backup,active 3,active-backup,active", "b0\n\n"},
				{"clear vm net bond ct0", "", "", ""},
			} {
				if got := runCmd(t, ns, tc.cmd)[0].Error; (got == "") != (tc.err == "") || !strings.Contains(got, tc.err) {
					t.Errorf("%q: error %q, want %q", tc.cmd, got, tc.err)
				}
				if _, saved := savedBonds(t, vm.instancePath); saved != tc.saved {
					t.Errorf("%q: saved bonds %q, want %q", tc.cmd, saved, tc.saved)
				}
				if names, err := os.ReadFile(vm.path("bonds")); err != nil || string(names) != tc.names {
					t.Errorf("%q: bonds file %q, error %v, want %q", tc.cmd, names, err, tc.names)
				}
			}

			blockBondsFile(t, vm.instancePath)
			if got := runCmdErr(t, ns, "vm net bond ct0 0,1 active-backup active"); !strings.Contains(got, "unable to write bonds") {
				t.Errorf("error %q, want one about the bonds file", got)
			}
			if len(vm.Bonds) != 0 || vm.State != state {
				t.Errorf("bonds %v and state %v after the error, want none and %v", vm.Bonds, vm.State, state)
			}
		})
	}
}

// savedBonds returns the saved configuration of the VM with the instance path
// dir, and the bonds in it.
func savedBonds(t *testing.T, dir string) (config, bonds string) {
	t.Helper()

	data, err := os.ReadFile(filepath.Join(dir, "config"))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		if v, ok := strings.CutPrefix(line, "vm config bonds "); ok {
			bonds = v
		}
	}

	return string(data), bonds
}
