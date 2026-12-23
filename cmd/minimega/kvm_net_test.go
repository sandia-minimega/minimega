// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"net"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/sandia-minimega/minimega/v2/internal/testenv"
)

// Bug: a launch that failed at the VNC shim did not wait for the end of QEMU.
// The exit could then change the state of a QEMU that a later start made.
func TestKVMLaunchNoVNC(t *testing.T) {
	testenv.NetNS(t)

	// the only free port of the network namespace is in use
	if err := os.WriteFile("/proc/sys/net/ipv4/ip_local_port_range", []byte("40000 40000"), 0o644); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	vm, _ := kvmTCanLaunch(t, "exec sleep 60", nil)
	var exits atomic.Int32
	vm.onExit = &exitHook{fn: func(string) { exits.Add(1) }}

	if err := vm.Launch(); err == nil || !strings.HasPrefix(err.Error(), "unable to connect to vnc shim: ") {
		t.Fatalf("launch error %v, want the one of the VNC shim", err)
	}
	if s := vm.GetState(); s != VM_ERROR {
		t.Errorf("state %v, want %v", s, VM_ERROR)
	}
	if err := syscall.Kill(vm.Pid, 0); err != syscall.ESRCH {
		t.Errorf("signal to QEMU: %v, want no process", err)
	}

	l.Close()
	kvmTStartAgain(t, vm)
	if err := vm.Kill(); err != nil {
		t.Fatal(err)
	}
	if n := exits.Load(); n != 1 {
		t.Errorf("%v exits of a started QEMU, want 1", n)
	}
}
