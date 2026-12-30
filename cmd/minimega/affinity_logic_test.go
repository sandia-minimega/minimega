// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

// "optimize affinity" read the CPU sets while "optimize affinity true" made them.
func TestAffinityStatusRace(t *testing.T) {
	ns := nsTNew(t, "affinity")
	nsTTaskset(t, "exit 0")
	ns.VMs.m[1] = pidVM{VM: nsTVM(1, ns.Name, "a"), pid: 1000}

	runCmdOK(t, ns, "optimize affinity true")
	nsTRace(
		func(int) { runCmdOK(t, ns, "optimize affinity true") },
		func(int) {
			if n := len(runCmdOK(t, ns, "optimize affinity")[0].Tabular); n != runtime.NumCPU() {
				t.Errorf("status has %d CPUs, want %d", n, runtime.NumCPU())
			}
		},
		func(int) {
			if got := runCmdOK(t, ns, "optimize")[0].Tabular[0][2]; got != "enabled" {
				t.Errorf("affinity = %q, want enabled", got)
			}
		},
	)
}

// "optimize affinity" commands at the same time wrote the filter and the state
// without a lock.
func TestAffinityCommandRace(t *testing.T) {
	for _, tc := range []string{"filter [0]", "false"} {
		t.Run(tc, func(t *testing.T) {
			ns := nsTNew(t, "affinityrace")
			nsTTaskset(t, "exit 0")
			ns.VMs.m[1] = pidVM{VM: nsTVM(1, ns.Name, "a"), pid: 1000}

			nsTRace(
				func(int) { runCmd(t, ns, "optimize affinity true") },
				func(int) { runCmd(t, ns, "optimize affinity "+tc) },
			)

			runCmdOK(t, ns, "optimize affinity true")
			if !ns.affinityOn() {
				t.Error("affinity is not enabled")
			}
		})
	}
}

func TestAffinityCPUSets(t *testing.T) {
	all := map[string][]int{}
	for i := range runtime.NumCPU() {
		all[fmt.Sprint(i)] = []int{}
	}

	ns := &Namespace{}
	for _, tc := range []struct {
		name   string
		filter []string
		want   map[string][]int
	}{
		{"filter", []string{"1", "3"}, map[string][]int{"1": {}, "3": {}}},
		{"no filter", nil, all},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ns.setAffinityFilter(tc.filter)
			ns.initAffinity()
			if diff := cmp.Diff(tc.want, ns.affinityCPUSets); diff != "" {
				t.Errorf("CPU sets (-want +got):\n%s", diff)
			}
		})
	}
}

func TestAddAffinityBalances(t *testing.T) {
	args := filepath.Join(t.TempDir(), "args")
	nsTTaskset(t, `echo "$@" >> `+args)

	ns := &Namespace{affinityCPUSets: map[string][]int{"0": {}, "1": {}}}
	for pid := 1001; pid <= 1004; pid++ {
		if err := ns.addAffinity(pidVM{pid: pid}); err != nil {
			t.Fatal(err)
		}
	}

	var want []string
	for cpu, pids := range ns.affinityCPUSets {
		if len(pids) != 2 {
			t.Errorf("CPU %v has the PIDs %v, want 2", cpu, pids)
		}
		for _, pid := range pids {
			want = append(want, fmt.Sprintf("-a -c -p %v %v", cpu, pid))
		}
	}

	b, err := os.ReadFile(args)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Split(strings.TrimSpace(string(b)), "\n")
	slices.Sort(want)
	slices.Sort(got)
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("taskset arguments (-want +got):\n%s", diff)
	}
}

// Bug: each retry of a refused start pinned the VM again, so the VM could change
// its CPU and counted more than one time.
func TestStartRetryKeepsAffinity(t *testing.T) {
	args := filepath.Join(t.TempDir(), "args")

	ns := nsTNew(t, "retry")
	nsTTaskset(t, `echo "$@" >> `+args)
	vm, _ := nsTKVM(t, ns, 1, "x", VM_BUILDING, nsTBlockHandler(1, "cont"))
	vm.Pid = 1001
	ns.affinityEnabled = true
	ns.affinityCPUSets = map[string][]int{"0": {}, "1": {}}

	for range 3 {
		wantErr(t, ns.Start("x"), "unable to start")
		if got := vm.GetState(); got != VM_BUILDING {
			t.Fatalf("state = %v, want %v", got, VM_BUILDING)
		}
	}

	if got := slices.Concat(ns.affinityCPUSets["0"], ns.affinityCPUSets["1"]); !slices.Equal(got, []int{1001}) {
		t.Errorf("PIDs of the CPUs = %v, want 1001 one time", ns.affinityCPUSets)
	}
	b, err := os.ReadFile(args)
	if err != nil {
		t.Fatal(err)
	}
	if got := slices.Compact(strings.Split(strings.TrimSpace(string(b)), "\n")); len(got) != 1 {
		t.Errorf("the retries pinned the VM to other CPUs: %q", got)
	}
}

// The reset used a mask of 64 CPUs, so on a larger host a VM stayed on the
// first 64.
func TestClearAffinityArgs(t *testing.T) {
	args := filepath.Join(t.TempDir(), "args")
	nsTTaskset(t, `echo "$@" >> `+args)

	if err := clearAffinity(1001); err != nil {
		t.Fatal(err)
	}

	b, err := os.ReadFile(args)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(b), "-a -c -p 0-8191 1001\n"; got != want {
		t.Errorf("taskset arguments = %q, want %q", got, want)
	}
}

func TestAddAffinityErrors(t *testing.T) {
	nsTTaskset(t, "echo no such cpu; exit 1")

	ns := &Namespace{}
	wantErr(t, ns.addAffinity(pidVM{pid: 1001}), "could not find a valid CPU set")

	ns.affinityCPUSets = map[string][]int{"0": {}}
	wantErr(t, ns.addAffinity(pidVM{pid: 1001}), "no such cpu")
	if got := ns.affinityCPUSets["0"]; len(got) != 0 {
		t.Errorf("CPU 0 has the PIDs %v after an error, want none", got)
	}
}

func TestOptimizeAffinityCommand(t *testing.T) {
	ns := nsTNew(t, "optimize")
	nsTTaskset(t, "exit 0")
	ns.VMs.m[1] = pidVM{VM: nsTVM(1, ns.Name, "a"), pid: 1001}

	check := func(want string, rows [][]string) {
		t.Helper()
		if got := runCmdOK(t, ns, "optimize")[0].Tabular[0][2]; got != want {
			t.Errorf("affinity = %q, want %q", got, want)
		}
		if diff := cmp.Diff(rows, runCmdOK(t, ns, "optimize affinity")[0].Tabular); diff != "" {
			t.Errorf("optimize affinity (-want +got):\n%s", diff)
		}
	}

	if got, want := runCmdErr(t, ns, "optimize affinity false"), "affinity is not enabled for this namespace"; got != want {
		t.Errorf("error = %q, want %q", got, want)
	}

	runCmdOK(t, ns, "optimize affinity filter [0]")
	check("enabled", [][]string{{"0", "[1001]"}})

	runCmdOK(t, ns, "optimize affinity false")
	check("disabled", nil)

	// after each of these, affinity uses all CPUs
	allCPUs := func(cmd string) {
		t.Helper()
		if n := len(runCmdOK(t, ns, "optimize affinity")[0].Tabular); n != runtime.NumCPU() {
			t.Errorf("status after %q has %d CPUs, want %d", cmd, n, runtime.NumCPU())
		}
	}
	runCmdOK(t, ns, "optimize affinity filter [0]")
	runCmdOK(t, ns, "clear optimize affinity filter")
	allCPUs("clear optimize affinity filter")

	runCmdOK(t, ns, "optimize affinity filter [0]")
	runCmdOK(t, ns, "clear optimize")
	check("disabled", nil)
	runCmdOK(t, ns, "optimize affinity true")
	allCPUs("clear optimize")
	runCmdOK(t, ns, "optimize affinity false")

	nsTTaskset(t, "exit 1")
	runCmdErr(t, ns, "optimize affinity true")
	if ns.affinityOn() {
		t.Error("affinity is enabled after an error")
	}
}
