// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import "testing"

func TestVMInfoSaveColumn(t *testing.T) {
	vm := &KvmVM{BaseVM: &BaseVM{}, KVMConfig: KVMConfig{MigratePath: "/state/vm0.state"}}

	got, err := vm.Info("save")
	if err != nil {
		t.Fatalf("Info(save): %v", err)
	}
	if got != "/state/vm0.state" {
		t.Fatalf("Info(save) = %q, want %q", got, "/state/vm0.state")
	}
}

func TestVMInfoFifoColumn(t *testing.T) {
	vm := &ContainerVM{BaseVM: &BaseVM{}, ContainerConfig: ContainerConfig{Fifos: 3}}

	got, err := vm.Info("fifo")
	if err != nil {
		t.Fatalf("Info(fifo): %v", err)
	}
	if got != "3" {
		t.Fatalf("Info(fifo) = %q, want %q", got, "3")
	}
}

func TestVMInfoEveryColumnAnswered(t *testing.T) {
	vms := []VM{
		&KvmVM{BaseVM: &BaseVM{}},
		&ContainerVM{BaseVM: &BaseVM{}},
		&AndroidVM{BaseVM: &BaseVM{}},
		&RKVMVM{BaseVM: &BaseVM{}},
	}

	for _, field := range vmInfo {
		var answered bool
		for _, vm := range vms {
			if _, err := vm.Info(field); err == nil {
				answered = true
				break
			}
		}

		if !answered {
			t.Errorf("no VM type answers vm info column %q", field)
		}
	}
}
