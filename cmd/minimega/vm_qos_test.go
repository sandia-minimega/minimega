// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/internal/bridge"
	"github.com/sandia-minimega/minimega/v2/internal/testenv"
)

// Bug: `clear qos <vm> all` stopped at the first tap that tc refused, so the
// taps after it kept their qos.
func TestClearAllQosContinuesAfterError(t *testing.T) {
	testenv.RequirePrivileged(t)

	originalBase := *f_base
	*f_base = t.TempDir()
	t.Cleanup(func() { *f_base = originalBase })

	bin := t.TempDir()
	for name, body := range map[string]string{
		"ovs-vsctl": "exit 0",
		"ovs-ofctl": "exit 0",
		"tc":        `case "$2 $4" in "del mmqos0" | "del mmqos2") printf "$4 refused"; exit 2 ;; esac`,
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))

	// the fake ovs-vsctl makes no bridge, so lo takes its place
	br, err := bridges.Get("lo")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := bridges.DestroyBridge("lo"); err != nil {
			t.Errorf("destroy the bridge: %v", err)
		}
	})

	vm := &KvmVM{BaseVM: &BaseVM{ID: 1, Name: "vm0", Namespace: "qos", Type: KVM, State: VM_RUNNING}}
	ns := &Namespace{Name: "qos", Hosts: map[string]bool{hostname: true}, VMs: VMs{m: map[int]VM{1: vm}}}
	addTestNamespace(t, ns)

	loss := []bridge.QosOption{{Type: bridge.Loss, Value: "5"}}
	taps := []string{"mmqos0", "mmqos1", "mmqos2", "mmqos3"}
	for _, tap := range taps {
		// a host tap has no device of its own to delete
		if err := br.RecoverTap(tap, "", 0, true); err != nil {
			t.Fatal(err)
		}
		if err := br.UpdateQos(tap, loss[0]); err != nil {
			t.Fatal(err)
		}
		vm.Networks = append(vm.Networks, NetConfig{Bridge: "lo", Tap: tap})
	}

	if got, want := runCmdErr(t, ns, "clear qos vm0 all"), "mmqos0 refused\nmmqos2 refused"; got != want {
		t.Errorf("error %q, want %q", got, want)
	}

	got := map[string][]bridge.QosOption{}
	for _, tap := range taps {
		got[tap] = br.GetQos(tap)
	}
	want := map[string][]bridge.QosOption{"mmqos0": loss, "mmqos1": nil, "mmqos2": loss, "mmqos3": nil}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("qos of the taps (-want +got):\n%s", diff)
	}
}
