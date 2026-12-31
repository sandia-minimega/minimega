// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// newFCFaultServer starts an API server on socket that refuses each request
// whose path starts with prefix, except GET /.
func newFCFaultServer(t *testing.T, socket, prefix string) {
	t.Helper()

	ok := &fcTestServer{}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet || !strings.HasPrefix(r.URL.Path, prefix) {
			ok.ServeHTTP(w, r)
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"fault_message": "refused by the test"})
	}))
	srv.Listener.Close()
	srv.Listener = fcListen(t, socket)
	srv.Start()
	t.Cleanup(srv.Close)
}

// breakFCClient makes the API refuse each later request of vm.
func breakFCClient(t *testing.T, f *fcDriverFakes, vm *FirecrackerVM) {
	t.Helper()

	socket := filepath.Join(f.dir, "fault.sock")
	newFCFaultServer(t, socket, "/")

	vm.lock.Lock()
	defer vm.lock.Unlock()
	vm.client = newFCClient(socket)
}

// checkFCStopped checks that vm is in the ERROR state, and that its VMM exits
// and its jail goes away.
func checkFCStopped(t *testing.T, f *fcDriverFakes, vm *FirecrackerVM) {
	t.Helper()

	if got := vm.GetState(); got != VM_ERROR {
		t.Errorf("state = %v, want %v", got, VM_ERROR)
	}

	vm.lock.Lock()
	p := vm.vmm
	vm.lock.Unlock()

	select {
	case <-p.done:
	case <-time.After(5 * time.Second):
		t.Fatal("the VMM still runs")
	}
	checkFCNoJail(t, f, vm)
}

func checkFCNoJail(t *testing.T, f *fcDriverFakes, vm *FirecrackerVM) {
	t.Helper()

	dir := newFCJail(vm.ID, f.fcBin).Dir()
	if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("jail %v exists: %v", dir, err)
	}
}

func TestFCJailerStartFailure(t *testing.T) {
	f := setupFCDriver(t)
	vm := f.newVM(t, f.config(t))
	cleanupFCVM(t, vm)

	// A new VM holds its lock until the first launch.
	cc := &fcFakeCC{t: t, vm: vm}
	vm.cc = cc

	fcJailerCommand = func(string, []string) *exec.Cmd {
		return exec.Command(filepath.Join(f.dir, "missing"))
	}

	err := vm.Launch()
	skipNoFIFO(t, err)
	if err == nil || !strings.Contains(err.Error(), "unable to start jailer") {
		t.Fatalf("Launch() = %v, want a jailer start error", err)
	}
	if got := vm.GetState(); got != VM_ERROR {
		t.Errorf("state = %v, want %v", got, VM_ERROR)
	}

	// The listener closes before the jail goes away.
	checkFCNoJail(t, f, vm)
	path := newFCJail(vm.ID, f.fcBin).CCSocket()
	expectCCCalls(t, cc,
		fmt.Sprintf("listen %v %v %v", path, vm.UUID, fcVMUID(vm.ID)),
		fmt.Sprintf("close %v true", path))
}

func TestFCConfigureFailure(t *testing.T) {
	f := setupFCDriver(t)
	f.serve = false
	fcJailerCommand = func(bin string, args []string) *exec.Cmd {
		root := filepath.Join(fcArg(args, "--chroot-base-dir"), filepath.Base(f.fcBin), fcArg(args, "--id"), "root")
		newFCFaultServer(t, filepath.Join(root, "api.sock"), "/drives/")
		return f.command(bin, args)
	}

	vm := f.newVM(t, f.config(t))
	cleanupFCVM(t, vm)

	err := vm.Launch()
	skipNoFIFO(t, err)
	if err == nil || !strings.Contains(err.Error(), "refused by the test") {
		t.Fatalf("Launch() = %v, want the API fault", err)
	}
	checkFCStopped(t, f, vm)
}

func TestFCInstanceStartFailure(t *testing.T) {
	f := setupFCDriver(t)
	vm := f.newVM(t, f.config(t))
	cleanupFCVM(t, vm)

	err := vm.Launch()
	skipNoFIFO(t, err)
	if err != nil {
		t.Fatalf("Launch() = %v", err)
	}

	breakFCClient(t, f, vm)
	if err := vm.Start(); err == nil || !strings.Contains(err.Error(), "unable to start: ") {
		t.Errorf("Start() = %v, want a start error", err)
	}
	checkFCStopped(t, f, vm)
}

func TestFCResumeFailure(t *testing.T) {
	f := setupFCDriver(t)
	vm := launchFCRunning(t, f)
	if err := vm.Stop(); err != nil {
		t.Fatalf("Stop() = %v", err)
	}

	breakFCClient(t, f, vm)
	if err := vm.Start(); err == nil || !strings.Contains(err.Error(), "unable to resume: ") {
		t.Errorf("Start() from PAUSED = %v, want a resume error", err)
	}
	if got := vm.GetState(); got != VM_ERROR {
		t.Errorf("state = %v, want %v", got, VM_ERROR)
	}
}

func TestFCRestoreResumeFailure(t *testing.T) {
	x := setupFCClone(t, false)

	breakFCClient(t, x.f, x.vm)
	if err := x.vm.Start(); err == nil || !strings.Contains(err.Error(), "unable to resume: ") {
		t.Errorf("Start() of a restored VM = %v, want a resume error", err)
	}
	checkFCStopped(t, x.f, x.vm)
}

// TestFCFlushRunning flushes a VM whose VMM is alive. The exit handler then
// does nothing, so only Flush can remove the jail.
func TestFCFlushRunning(t *testing.T) {
	f := setupFCDriver(t)
	vm := f.newVM(t, f.config(t))

	err := vm.Launch()
	skipNoFIFO(t, err)
	if err != nil {
		t.Fatalf("Launch() = %v", err)
	}
	if err := vm.Start(); err != nil {
		t.Fatalf("Start() = %v", err)
	}

	if err := vm.Flush(); err != nil {
		t.Fatalf("Flush() = %v", err)
	}
	select {
	case <-vm.vmm.exited:
		<-vm.vmm.done
	default:
		t.Error("the VMM still runs after Flush()")
	}
	checkFCNoJail(t, f, vm)
}

// TestFCPanicAfterConsoleLimit checks that a guest that filled console.log
// still gets the ERROR state after a kernel panic.
func TestFCPanicAfterConsoleLimit(t *testing.T) {
	f := setupFCDriver(t)
	vm := launchFCRunning(t, f)

	fifo, err := os.OpenFile(newFCJail(vm.ID, f.fcBin).HostPath("/console.fifo"), os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer fifo.Close()
	if _, err := fifo.Write(make([]byte, fcConsoleMaxBytes)); err != nil {
		t.Fatal(err)
	}
	if _, err := fifo.WriteString("Kernel panic - not syncing: VFS\n"); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(f.exitFile(1), nil, 0600); err != nil {
		t.Fatal(err)
	}
	waitFCState(t, vm, VM_ERROR)
	if got := vm.Tag("error"); got != "guest kernel panic" {
		t.Errorf("error tag = %q, want guest kernel panic", got)
	}
}
