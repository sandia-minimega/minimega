// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestRKVMFailedInstanceDirectory(t *testing.T) {
	config := NewVMConfig()
	config.VNCHost = "localhost"
	vm, err := NewRKVM("console", &Namespace{Name: DefaultNamespace}, config)
	if err != nil {
		t.Fatal(err)
	}

	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, nil, 0600); err != nil {
		t.Fatal(err)
	}
	vm.instancePath = filepath.Join(blocker, "instance")
	err = vm.Launch()
	if err == nil {
		t.Fatal("launch succeeded with an unavailable instance directory")
	}
	if vm.State != VM_ERROR || vm.Tags["error"] != err.Error() {
		t.Fatalf("launch failure left state %v and tags %v", vm.State, vm.Tags)
	}
}

func TestRKVMConfigRoundTrip(t *testing.T) {
	config := NewVMConfig()
	config.RKVMConfig = RKVMConfig{VNCHost: "2001:db8::1", VNCPort: 5912}
	var data bytes.Buffer
	if err := config.WriteConfig(&data); err != nil {
		t.Fatal(err)
	}
	restored := NewVMConfig()
	if err := restored.ReadConfig(bytes.NewReader(data.Bytes()), DefaultNamespace); err != nil {
		t.Fatal(err)
	}
	if restored.RKVMConfig != config.RKVMConfig {
		t.Fatalf("restored RKVM config = %+v, want %+v", restored.RKVMConfig, config.RKVMConfig)
	}
}

func TestRKVMAffinitySkipsProxy(t *testing.T) {
	config := NewVMConfig()
	config.VNCHost = "localhost"
	vm, err := NewRKVM("console", &Namespace{Name: DefaultNamespace}, config)
	if err != nil {
		t.Fatal(err)
	}
	ns := &Namespace{affinityCPUSets: map[string][]int{"0": {}}}
	if err := ns.addAffinity(vm); err != nil {
		t.Fatal(err)
	}
	if len(ns.affinityCPUSets["0"]) != 0 {
		t.Fatalf("proxy PID was added to affinity set: %v", ns.affinityCPUSets)
	}
}
