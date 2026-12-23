// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"os"
	"path/filepath"
	"testing"
)

// vmTDevices returns a namespace with the VM a that has a CD and a hotplug
// disk, the VM b that has none, and a container.
func vmTDevices(t *testing.T) (*Namespace, *KvmVM, *qmpRecorder) {
	t.Helper()

	ns := nsTNew(t, "devices")
	handler := func(cmd map[string]interface{}) interface{} {
		if cmd["execute"] == "human-monitor-command" {
			return ret("")
		}
		return ret(map[string]interface{}{})
	}
	a, rec := nsTKVM(t, ns, 1, "a", VM_RUNNING, handler)
	a.CdromPath, a.hotplug = "/old.iso", map[int]vmHotplug{0: {"/usb", "1.1"}}
	nsTKVM(t, ns, 2, "b", VM_RUNNING, handler)
	ns.VMs.m[3] = nsTVM(3, ns.Name, "ct")

	return ns, a, rec
}

func TestVMCdromTargets(t *testing.T) {
	ns, a, rec := vmTDevices(t)
	iso := filepath.Join(t.TempDir(), "new.iso")
	if err := os.WriteFile(iso, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	runCmdOK(t, ns, "vm cdrom eject all")
	if got := runCmdErr(t, ns, "vm cdrom eject b"); got != "no cdrom inserted" {
		t.Errorf("eject of a VM with no CD: error %q", got)
	}
	runCmdOK(t, ns, "vm cdrom change all "+iso)
	for _, cmd := range []string{"vm cdrom eject ct", "vm cdrom change ct " + iso} {
		if got := runCmdErr(t, ns, cmd); got != "VM state error: ct" {
			t.Errorf("%q: error %q", cmd, got)
		}
	}
	if got := ns.VMs.m[2].(*KvmVM).CdromPath; a.CdromPath != iso || got != iso {
		t.Errorf("CDs %q and %q, want %q", a.CdromPath, got, iso)
	}
	if e, c := len(rec.executed("eject")), len(rec.executed("blockdev-change-medium")); e != 1 || c != 1 {
		t.Errorf("VM a got %v ejects and %v changes, want 1 of each", e, c)
	}
}
