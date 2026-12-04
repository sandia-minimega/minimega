package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// ron sets cc_active while it holds its client lock, so the write must not
// wait for a VM operation that holds the VM lock.
func TestSetCCActiveDoesNotTakeVMLock(t *testing.T) {
	vm := &KvmVM{BaseVM: &BaseVM{}}

	vm.lock.Lock()
	defer vm.lock.Unlock()

	done := make(chan bool, 1)
	go func() {
		vm.SetCCActive(true)
		done <- vm.HasCC()
	}()

	select {
	case active := <-done:
		if !active {
			t.Fatal("HasCC() = false after SetCCActive(true)")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("SetCCActive waited for the VM lock")
	}
}

// A VM that errored before launch created the namespace alias must still be
// flushable: removed from the VM map, with its instance directory cleaned up.
func TestVMsFlushErroredBeforeAlias(t *testing.T) {
	vms := flushableVMs(t, 1)
	vm := vms.m[0].(*AndroidVM)

	if err := os.Remove(filepath.Join(*f_base, "namespaces", "ns", vm.UUID)); err != nil {
		t.Fatal(err)
	}

	if err := vms.Flush("0", nil); err != nil {
		t.Fatalf("flush failed: %v", err)
	}
	if len(vms.m) != 0 {
		t.Fatalf("VM still in map after flush")
	}
	if _, err := os.Stat(vm.instancePath); !os.IsNotExist(err) {
		t.Fatalf("instance path leaked: %v", err)
	}
}
