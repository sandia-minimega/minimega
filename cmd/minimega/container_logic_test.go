// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/sandia-minimega/minimega/v2/internal/vlans"
)

// ctrTContainer returns an unlocked container in the state, below a temporary
// -base, with its instance folder and its cgroup v1 folders of plain files.
func ctrTContainer(t *testing.T, state VMState) *ContainerVM {
	t.Helper()

	setCgroup(t, t.TempDir())
	vm := testContainer(t, false)
	vm.lock.Unlock()
	vm.State = state
	for _, dir := range append(cgroupDirs(strconv.Itoa(vm.ID)), vm.instancePath) {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	return vm
}

// Bug: a container that does not run kept its old VLAN alias after vm net
// connect and vm net disconnect, so its saved configuration had the old VLAN.
func TestStoppedContainerNetAlias(t *testing.T) {
	for _, tt := range []struct{ cmds, alias, saved string }{
		{"vm net connect ct0 0 lan2", "lan2", "br1,lan2"},
		{"vm net connect ct0 0 other//lan3 br2", "other//lan3", "br2,other//lan3"},
		{"vm net connect ct0 0 104", "104", "br1,104"},
		{"vm net disconnect ct0 0", "", ""},
		// on the default bridge, which the configuration does not name
		{"vm net disconnect ct0 0; vm net connect ct0 0 lan2", "lan2", "lan2"},
	} {
		t.Run(tt.cmds, func(t *testing.T) {
			original := vlans.Default
			t.Cleanup(func() { vlans.Default = original })
			vlans.Default = vlans.NewVLANs()
			for i, a := range [][2]string{{"ctr", "lan1"}, {"ctr", "lan2"}, {"other", "lan3"}} {
				if err := vlans.Default.AddAlias(a[0], a[1], 101+i); err != nil {
					t.Fatal(err)
				}
			}

			vm := ctrTContainer(t, VM_QUIT)
			vm.Name, vm.Namespace = "ct0", "ctr"
			vm.Networks = NetConfigs{{Alias: "lan1", VLAN: 101, Bridge: "br1"}}
			ns := &Namespace{Name: "ctr", Hosts: map[string]bool{hostname: true}, VMs: VMs{m: map[int]VM{vm.ID: vm}}}
			addTestNamespace(t, ns)
			for _, cmd := range strings.Split(tt.cmds, "; ") {
				runCmdOK(t, ns, cmd)
			}

			if got := vm.GetNetworks()[0].Alias; got != tt.alias {
				t.Errorf("alias %q, want %q", got, tt.alias)
			}
			if tt.saved == "" {
				return
			}
			if config, _ := savedBonds(t, vm.instancePath); !strings.Contains(config, "vm config networks "+tt.saved+"\n") {
				t.Errorf("saved configuration %q, want the network %v", config, tt.saved)
			}
		})
	}
}
