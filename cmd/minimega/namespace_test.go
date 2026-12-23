package main

import (
	"testing"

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
