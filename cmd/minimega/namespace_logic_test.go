// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/sandia-minimega/minimega/v2/internal/meshage"
)

// nsTRegistry gives the test its own namespaces, folders, and mesh with no
// peers, and host tools that fail.
func nsTRegistry(t *testing.T) {
	t.Helper()
	setTestHostname()

	base, iomBase, node := *f_base, *f_iomBase, meshageNode
	*f_base = t.TempDir()
	*f_iomBase = filepath.Join(*f_base, "files")
	meshageNode = &meshage.Node{}
	t.Cleanup(func() { *f_base, *f_iomBase, meshageNode = base, iomBase, node })

	nsTTool(t, "ovs-vsctl", "exit 1")
	nsTTool(t, "kvm", "exit 1")

	namespaceLock.Lock()
	all, active := namespaces, namespace
	namespaces, namespace = map[string]*Namespace{}, DefaultNamespace
	namespaceLock.Unlock()

	t.Cleanup(func() {
		namespaceLock.Lock()
		defer namespaceLock.Unlock()

		for name, ns := range namespaces {
			// the kill of a fake VM panics
			ns.VMs.m = map[int]VM{}
			ns.scheduleStats = nil
			if err := ns.Destroy(); err != nil {
				t.Errorf("destroy namespace %v: %v", name, err)
			}
		}
		namespaces, namespace = all, active
	})
}

// nsTTool puts a script with the name of a host tool first on PATH.
func nsTTool(t *testing.T, name, script string) {
	t.Helper()

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
}

// nsTTaskset puts a fake taskset first on PATH.
func nsTTaskset(t *testing.T, script string) {
	t.Helper()
	nsTTool(t, "taskset", script)
}

// nsTNew returns a new namespace in a registry of its own.
func nsTNew(t *testing.T, name string) *Namespace {
	t.Helper()
	nsTRegistry(t)

	return GetOrCreateNamespace(name)
}

// nsTVM returns a fake paused container.
func nsTVM(id int, ns, name string) *ContainerVM {
	return &ContainerVM{BaseVM: &BaseVM{
		ID:         id,
		Name:       name,
		Namespace:  ns,
		Host:       hostname,
		Type:       CONTAINER,
		State:      VM_PAUSED,
		BaseConfig: nsTBase(),
	}}
}

// nsTBase returns the default VM configuration with a UUID.
func nsTBase() BaseConfig {
	c := NewVMConfig().BaseConfig
	c.UUID = generateUUID()
	return c
}

// nsTKVM adds a VM with a fake QMP server to ns. A nil handler gives each QMP
// command an empty reply.
func nsTKVM(t *testing.T, ns *Namespace, id int, name string, state VMState, handler func(map[string]interface{}) interface{}) (*KvmVM, *qmpRecorder) {
	t.Helper()

	if handler == nil {
		handler = func(map[string]interface{}) interface{} { return ret(map[string]interface{}{}) }
	}

	vm, rec := newTestKVM(t, handler)
	vm.ID, vm.Name, vm.Namespace, vm.Host, vm.Type, vm.State = id, name, ns.Name, hostname, KVM, state
	vm.BaseConfig, vm.KVMConfig = nsTBase(), NewVMConfig().KVMConfig
	// the server would dial the serial port until the VM is flushed
	vm.Backchannel = false
	ns.VMs.m[id] = vm

	return vm, rec
}

// nsTRace runs each function 200 times, each in its own goroutine.
func nsTRace(fns ...func(i int)) {
	var wg sync.WaitGroup
	for _, fn := range fns {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 200 {
				fn(i)
			}
		}()
	}
	wg.Wait()
}

// "ns save" of a namespace that is not active stopped the VMs of the active one.
func TestSaveUsesItsNamespace(t *testing.T) {
	saved := nsTNew(t, "saved")
	active := GetOrCreateNamespace("active")
	if err := SetNamespace(active.Name); err != nil {
		t.Fatal(err)
	}

	vm, rec := nsTKVM(t, active, 1, "x", VM_RUNNING, nil)
	_, savedRec := nsTKVM(t, saved, 2, "y", VM_RUNNING, nil)

	if err := runCmd(t, saved, "ns save one")[0].Error; err != "" {
		t.Errorf("ns save: %v", err)
	}
	if got := vm.GetState(); got != VM_RUNNING {
		t.Errorf("state of the VM in the active namespace = %v, want %v", got, VM_RUNNING)
	}
	if n := len(rec.executed("stop")); n != 0 {
		t.Errorf("the VM in the active namespace got %d stop commands, want 0", n)
	}
	if stop, migrate := len(savedRec.executed("stop")), len(savedRec.executed("migrate")); stop != 1 || migrate != 1 {
		t.Errorf("the saved VM got %d stop and %d migrate commands, want 1 of each", stop, migrate)
	}
}
