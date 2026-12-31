package main

import (
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"

	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
)

func TestVMNetAddParseFailureKeepsVMConfigNetworks(t *testing.T) {
	vm := &nicVM{KvmVM: &KvmVM{BaseVM: &BaseVM{ID: 0, Name: "vm0", Type: KVM, instancePath: t.TempDir()}}}
	ns := &Namespace{Name: "t", VMs: VMs{m: map[int]VM{0: vm}}}
	ns.vmConfig.QemuPath = "no-such-qemu" // missing qemu is only a warning
	ns.vmConfig.Networks = NetConfigs{{Alias: "100", VLAN: 100}, {Alias: "101", VLAN: 101}}

	c := &minicli.Command{
		BoolArgs:   map[string]bool{"add": true},
		StringArgs: map[string]string{"vm": "vm0"},
		ListArgs:   map[string][]string{"netspec": {"a,b,c,d,e,f"}},
	}

	if err := cliVMNetMod(ns, c, &minicli.Response{}); err == nil {
		t.Fatal("expected malformed netspec error")
	}
	if got := len(ns.vmConfig.Networks); got != 2 {
		t.Errorf("vm config networks = %d entries after failed vm net add, want 2", got)
	}
}

// The saved form of a disconnected interface has a MAC and no VLAN. Without the
// MAC it can be a mistake.
func TestVMConfigNetDisconnected(t *testing.T) {
	const mac = "00:00:00:00:00:0a"
	disconnected := NetConfigs{{VLAN: DisconnectedVLAN, MAC: mac, Driver: DefaultKVMDriver}}

	for _, tc := range []struct {
		spec string
		want NetConfigs // nil for an error
	}{
		{"," + mac, disconnected},
		{DefaultBridge + ",," + mac, disconnected},
		{"", nil},
		{",", nil},
		{",qinq", nil},
		{"br0,," + mac, nil},
	} {
		ns := vmcTNamespace(t)
		err := ns.processVMNets([]string{tc.spec})
		if tc.want == nil {
			if err == nil || err.Error() != "VLAN must be non-empty string" {
				t.Errorf("%q: error %v, want VLAN must be non-empty string", tc.spec, err)
			}
		} else if err != nil {
			t.Errorf("%q: %v", tc.spec, err)
		}
		if diff := cmp.Diff(tc.want, ns.vmConfig.Networks, cmpopts.EquateEmpty()); diff != "" {
			t.Errorf("%q: networks (-want +got):\n%s", tc.spec, diff)
		}
	}
}

// AddNIC cannot add an interface with no bridge.
func TestVMNetAddRefusesDisconnected(t *testing.T) {
	vm := &nicVM{KvmVM: vmTKVM(t, 1, "vm0"), calls: 1}
	ns := vmcTNamespace(t, vm)

	if got, want := runCmdErr(t, ns, "vm net add vm0 ,00:00:00:00:00:0a"), "VLAN must be non-empty string"; got != want {
		t.Errorf("error %q, want %q", got, want)
	}
	if vm.calls != 1 {
		t.Error("the command called AddNIC")
	}
}
