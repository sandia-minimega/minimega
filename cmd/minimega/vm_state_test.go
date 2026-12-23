// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"os"
	"strings"
	"testing"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
)

// Bug: vm flush could not remove a VM whose launch failed at its bridge.
func TestKVMFlushAfterBridgeError(t *testing.T) {
	vm := kvmTNew(t, "exit 1", func(c *VMConfig) {
		c.Networks = NetConfigs{{Bridge: "br", VLAN: 1}, {Bridge: "br", VLAN: 2}}
	})
	ns := GetOrCreateNamespace(vm.Namespace)
	ns.VMs.m[vm.ID] = vm

	if err := vm.Launch(); err == nil {
		t.Fatal("the launch with no bridge succeeded")
	}
	runCmdOK(t, ns, "vm flush vm0")

	if len(ns.VMs.m) != 0 {
		t.Errorf("VMs after the flush: %v, want none", ns.VMs.m)
	}
	if _, err := os.Stat(vm.instancePath); !os.IsNotExist(err) {
		t.Errorf("instance folder after the flush: %v, want none", err)
	}
}

// Bug: a VM that started again kept the records of the drives of its old QEMU.
func TestKVMRelaunchHasNoHotplug(t *testing.T) {
	vm, _ := kvmTCanLaunch(t, "exec sleep 60", nil)
	if err := vm.Launch(); err != nil {
		t.Fatal(err)
	}
	if err := vm.Start(); err != nil {
		t.Fatal(err)
	}
	vm.lock.Lock()
	vm.hotplug[0] = vmHotplug{"/img", "1.1"}
	vm.lock.Unlock()

	if err := vm.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := vm.Start(); err != nil {
		t.Fatal(err)
	}
	if got := vm.HotplugInfo(); len(got) != 0 {
		t.Errorf("drives of the new QEMU: %v, want none", got)
	}
}

// Bug: the error of a bare-metal QEMU that refused its arguments had no output
// of QEMU, and did not name the log that has it.
func TestKVMLaunchBaremetalNoQMP(t *testing.T) {
	vm := kvmTNew(t, `echo "no such machine" >&2; echo > "$0.ready"; exit 1`, func(c *VMConfig) {
		c.Baremetal, c.KernelPath = true, "/kernel"
	})
	kvmTRefuseQMP(t, vm)

	var err error
	polltest.Within(t, "the launch to fail", func() { err = vm.Launch() })
	if want := "qmp timeout. qemu output: see " + vm.path("qemu.log"); err == nil || !strings.HasSuffix(err.Error(), want) {
		t.Errorf("launch error %v, want %q at its end", err, want)
	}
	if got, err := os.ReadFile(vm.path("qemu.log")); err != nil || string(got) != "no such machine\n" {
		t.Errorf("log of QEMU: %q, %v, want its error", got, err)
	}
}
