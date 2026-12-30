// Copyright 2015-2023 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/sandia-minimega/minimega/v2/internal/ron"
	"github.com/sandia-minimega/minimega/v2/internal/testenv"
	"golang.org/x/sys/unix"
)

type pidVM struct {
	VM
	pid int
}

func (v pidVM) GetPID() int { return v.pid }

func sleeper(t *testing.T) int {
	testenv.RequireCommands(t, "taskset")
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	return cmd.Process.Pid
}

func pidCPUs(t *testing.T, pid int) string {
	out, err := exec.Command("taskset", "-c", "-p", strconv.Itoa(pid)).CombinedOutput()
	if err != nil {
		t.Fatal(err, string(out))
	}
	return strings.TrimSpace(string(out)[strings.LastIndex(string(out), ":")+1:])
}

// Filter values are CPU numbers: each must pin to that CPU, including CPU 0.
func TestAddAffinityPinsToCPUNumber(t *testing.T) {
	// use CPUs this process may run on; the runner may not own CPUs 0 and 1
	var set unix.CPUSet
	if err := unix.SchedGetaffinity(0, &set); err != nil {
		t.Fatal(err)
	}
	var cpus []string
	for i := 0; i < 1024 && len(cpus) < 2; i++ { // 1024 = CPU_SETSIZE
		if set.IsSet(i) {
			cpus = append(cpus, strconv.Itoa(i))
		}
	}
	if len(cpus) < 2 {
		testenv.Skipf(t, "need 2 CPUs, have %d", len(cpus))
	}
	for _, cpu := range cpus {
		pid := sleeper(t)
		ns := &Namespace{}
		ns.affinityCPUSets = map[string][]int{cpu: {}}

		if err := ns.addAffinity(pidVM{pid: pid}); err != nil {
			t.Fatalf("cpu %v: %v", cpu, err)
		}
		if got := pidCPUs(t, pid); got != cpu {
			t.Errorf("cpu %v: pinned to %q", cpu, got)
		}
	}
}

// A VM that exited must not stop affinity from being disabled.
func TestDisableAffinityIgnoresDeadPIDs(t *testing.T) {
	pid := sleeper(t)
	ns := &Namespace{}
	ns.affinityEnabled = true
	ns.affinityCPUSets = map[string][]int{"0": {1 << 30, pid}}

	if err := ns.disableAffinity(); err != nil {
		t.Fatal(err)
	}
	if ns.affinityEnabled || ns.affinityCPUSets != nil {
		t.Errorf("affinity still enabled: %v %v", ns.affinityEnabled, ns.affinityCPUSets)
	}
}

// A live VM whose reset fails keeps affinity enabled and stays tracked, so a
// later disable can retry it; an exited VM is still dropped.
func TestDisableAffinityKeepsLiveFailures(t *testing.T) {
	pid := sleeper(t)

	// a taskset that always fails
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "taskset"), []byte("#!/bin/sh\nexit 1\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))

	ns := &Namespace{}
	ns.affinityEnabled = true
	ns.affinityCPUSets = map[string][]int{"0": {1 << 30, pid}}

	if err := ns.disableAffinity(); err == nil {
		t.Fatal("disableAffinity succeeded with a live VM it could not reset")
	}
	if !ns.affinityEnabled {
		t.Error("affinity disabled after a failed reset")
	}
	if got := ns.affinityCPUSets["0"]; len(got) != 1 || got[0] != pid {
		t.Errorf("tracked PIDs = %v, want [%v]", got, pid)
	}
}

// A clear resets all the threads of the PID, because a set pins all of them.
func TestClearAffinityAllThreads(t *testing.T) {
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	script := "#!/bin/sh\necho \"$*\" >> " + calls + "\n"
	if err := os.WriteFile(filepath.Join(dir, "taskset"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)

	if err := clearAffinity(42); err != nil {
		t.Fatal(err)
	}

	got, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	if want := "-a -p 0xffffffffffffffff 42"; strings.TrimSpace(string(got)) != want {
		t.Errorf("taskset arguments = %q, want %q", got, want)
	}
}

// restartVM is a VM that quit. Its start makes a new process.
type restartVM struct {
	VM
	pid, newPID int
}

func (v *restartVM) GetID() int                { return 1 }
func (v *restartVM) GetName() string           { return "vm1" }
func (v *restartVM) GetPID() int               { return v.pid }
func (v *restartVM) GetState() VMState         { return VM_QUIT }
func (v *restartVM) Connect(*ron.Server) error { return nil }

func (v *restartVM) Start() error {
	v.pid = v.newPID
	return nil
}

// A VM that starts again has a new process: it gets the affinity, and the PID
// of the process that exited is forgotten.
func TestStartAgainSetsAffinity(t *testing.T) {
	var set unix.CPUSet
	if err := unix.SchedGetaffinity(0, &set); err != nil {
		t.Fatal(err)
	}
	var cpu string
	for i := 0; i < 1024 && cpu == ""; i++ { // 1024 = CPU_SETSIZE
		if set.IsSet(i) {
			cpu = strconv.Itoa(i)
		}
	}

	const exited = 1 << 30

	for _, enabled := range []bool{true, false} {
		pid := sleeper(t)
		before := pidCPUs(t, pid)

		ns := &Namespace{affinityEnabled: enabled, affinityCPUSets: map[string][]int{cpu: {exited}}}
		ns.VMs.m = map[int]VM{1: &restartVM{pid: exited, newPID: pid}}

		if err := ns.Start("vm1"); err != nil {
			t.Fatal(err)
		}

		wantCPUs, wantPID := before, exited
		if enabled {
			wantCPUs, wantPID = cpu, pid
		}
		if got := pidCPUs(t, pid); got != wantCPUs {
			t.Errorf("affinity %v: new process is on CPUs %q, want %q", enabled, got, wantCPUs)
		}
		if got := ns.affinityCPUSets[cpu]; len(got) != 1 || got[0] != wantPID {
			t.Errorf("affinity %v: tracked PIDs = %v, want [%v]", enabled, got, wantPID)
		}
	}
}
