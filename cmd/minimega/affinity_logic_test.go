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
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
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

// Bug: the PID of a VM that ended stayed on its CPU, so a new process with the PID
// counted as the VM.
func TestAffinityDropsPIDOfEndedVM(t *testing.T) {
	const pid, other = 1001, 1002

	end := func(vm *BaseVM) { vm.setState(VM_QUIT) }
	for _, tc := range []struct {
		name  string
		vm    func(*BaseVM) VM
		state VMState // before the change
		to    func(*BaseVM)
		want  []int
	}{
		{"KVM", func(b *BaseVM) VM { return &KvmVM{BaseVM: b} }, VM_RUNNING, end, []int{other}},
		{"container", func(b *BaseVM) VM { return &ContainerVM{BaseVM: b} }, VM_RUNNING, end, []int{other}},
		{"Android", func(b *BaseVM) VM { return &AndroidVM{BaseVM: b} }, VM_PAUSED, end, []int{other}},
		{"error", func(b *BaseVM) VM { return &KvmVM{BaseVM: b} }, VM_BUILDING, func(vm *BaseVM) { vm.setErrorf("no luck") }, []int{other}},
		{"pause", func(b *BaseVM) VM { return &KvmVM{BaseVM: b} }, VM_RUNNING, func(vm *BaseVM) { vm.setState(VM_PAUSED) }, []int{pid, other}},
		// a different VM can have the old PID now
		{"failed relaunch", func(b *BaseVM) VM { return &KvmVM{BaseVM: b} }, VM_QUIT, func(vm *BaseVM) { vm.setErrorf("no luck") }, []int{pid, other}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ns := nsTNew(t, "ended")
			b := vmTKVM(t, 1, "vm0").BaseVM
			b.Pid, b.State, b.Tags = pid, tc.state, map[string]string{}
			ns.VMs.hookExit(tc.vm(b))
			ns.affinityCPUSets = map[string][]int{"0": {pid, other}, "1": {}}

			b.lock.Lock()
			tc.to(b)
			b.lock.Unlock()

			if d := cmp.Diff(map[string][]int{"0": tc.want, "1": {}}, ns.affinityCPUSets); d != "" {
				t.Errorf("CPU sets (-want +got):\n%s", d)
			}
		})
	}
}

// Bug: a VM that started again had no CPU while affinity was on.
func TestAffinityOfRelaunch(t *testing.T) {
	vm := kvmTNew(t, "exec sleep 60", nil)
	var refuse atomic.Bool
	kvmTServeQMP(t, vm.path("qmp"), func(cmd map[string]interface{}) interface{} {
		if refuse.Load() && cmd["execute"] == "cont" {
			return map[string]interface{}{"error": map[string]interface{}{"desc": "not now"}}
		}
		return ret(map[string]interface{}{})
	})

	ns := GetOrCreateNamespace(vm.Namespace)
	ns.VMs.hookExit(vm)
	ns.VMs.m[vm.ID] = vm
	if err := vm.Launch(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ns.VMs.Kill("vm0") })

	args := filepath.Join(t.TempDir(), "args")
	pin := `echo "$@" >> ` + args
	nsTTaskset(t, pin)
	runCmdOK(t, ns, "optimize affinity filter [0]")

	check := func(when string, pids string) {
		t.Helper()
		if got, want := runCmdOK(t, ns, "optimize affinity")[0].Tabular, [][]string{{"0", pids}}; !cmp.Equal(got, want) {
			t.Errorf("optimize affinity after %v = %q, want %q", when, got, want)
		}
	}
	pinned := func(when string) {
		t.Helper()
		check(when, fmt.Sprintf("[%v]", vm.GetPID()))
		if b, err := os.ReadFile(args); err != nil || !strings.HasSuffix(string(b), fmt.Sprintf("-a -c -p 0 %v\n", vm.GetPID())) {
			t.Errorf("taskset after %v: %q, %v, want the PID %v on CPU 0", when, b, err, vm.GetPID())
		}
	}

	runCmdOK(t, ns, "vm start vm0")
	pinned("the first start")
	runCmdOK(t, ns, "vm kill vm0")
	check("the kill", "[]")
	runCmdOK(t, ns, "vm start vm0")
	pinned("the second start")

	// the new process runs also when the VM refuses the start
	runCmdOK(t, ns, "vm kill vm0")
	refuse.Store(true)
	if got, want := runCmdErr(t, ns, "vm start vm0"), "unable to start: could not start VM: not now"; got != want {
		t.Errorf("refused start: error %q, want %q", got, want)
	}
	pinned("a refused start")

	runCmdOK(t, ns, "vm kill vm0")
	nsTTaskset(t, "echo bad mask; exit 1")
	both := runCmdErr(t, ns, "vm start vm0")
	for _, want := range []string{"unable to start: could not start VM: not now", "unable to set affinity of vm vm0: exit status 1: bad mask"} {
		if !strings.Contains(both, want) {
			t.Errorf("refused start with no CPU: error %q, want one with %q", both, want)
		}
	}
	refuse.Store(false)

	runCmdOK(t, ns, "vm kill vm0")
	if got, want := runCmdErr(t, ns, "vm start vm0"), "unable to set affinity of vm vm0: exit status 1: bad mask"; strings.TrimSpace(got) != want {
		t.Errorf("start with no CPU: error %q, want %q", got, want)
	}
	check("a start with no CPU", "[]")
	if got := vm.GetState(); got != VM_RUNNING {
		t.Errorf("state = %v, want %v", got, VM_RUNNING)
	}

	// a relaunch sets no affinity when affinity is off
	nsTTaskset(t, pin)
	runCmdOK(t, ns, "optimize affinity false")
	runCmdOK(t, ns, "vm kill vm0")
	runCmdOK(t, ns, "vm start vm0")
	if got := runCmdOK(t, ns, "optimize affinity")[0].Tabular; len(got) != 0 {
		t.Errorf("optimize affinity after it is off = %q, want no CPUs", got)
	}
}

// asksPIDVM closes asked before it returns the PID.
type asksPIDVM struct {
	*KvmVM
	asked chan struct{}
}

func (v asksPIDVM) GetPID() int {
	close(v.asked)
	return v.KvmVM.GetPID()
}

// The end of a VM waits for the CPU sets with the lock of the VM, so nothing waits
// for the lock of a VM with the CPU sets.
func TestAffinityLockOrder(t *testing.T) {
	nsTTaskset(t, "exit 0")
	ns := &Namespace{affinityCPUSets: map[string][]int{"0": {1002}}}
	vm := asksPIDVM{vmTKVM(t, 1, "vm0"), make(chan struct{})}
	vm.Pid = 1001

	vm.lock.Lock()
	unlock := sync.OnceFunc(vm.lock.Unlock)
	defer unlock()
	added := make(chan error, 1)
	go func() { added <- ns.addAffinity(vm) }()
	<-vm.asked
	polltest.Within(t, "the end of a VM", func() { ns.dropAffinity(1002) })
	unlock()

	if err := <-added; err != nil {
		t.Fatal(err)
	}
	if got := ns.affinityCPUSets["0"]; !slices.Equal(got, []int{1001}) {
		t.Errorf("CPU 0 has the PIDs %v, want only 1001", got)
	}
}

// The end of a VM uses the CPU sets while it holds the lock of the VM.
func TestAffinityWhileVMEnds(t *testing.T) {
	ns := nsTNew(t, "ends")
	nsTTaskset(t, "exit 0")
	vm := vmTKVM(t, 1, "vm0")
	vm.Pid = os.Getpid()
	ns.VMs.hookExit(vm)
	ns.VMs.m[1] = vm

	setState := func(state VMState) {
		vm.lock.Lock()
		defer vm.lock.Unlock()
		vm.setState(state)
	}
	var done atomic.Bool
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		for !done.Load() {
			setState(VM_QUIT)
			setState(VM_RUNNING)
		}
	}()

	polltest.Within(t, "the commands", func() {
		for range 20 {
			runCmdOK(t, ns, "optimize affinity true")
		}
	})
	done.Store(true)
	<-ended

	setState(VM_QUIT)
	for cpu, pids := range ns.affinityCPUSets {
		if len(pids) != 0 {
			t.Errorf("CPU %v has the PIDs %v, want none", cpu, pids)
		}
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

// Bug: "optimize affinity true" failed when a VM of the namespace had ended.
func TestEnableAffinitySkipsVMsWithNoProcess(t *testing.T) {
	const ended = 1 << 30 // no process has this PID

	ns := nsTNew(t, "skip")
	nsTTaskset(t, fmt.Sprintf(`[ "$5" = %v ] || { echo no such process; exit 1; }`, os.Getpid()))

	for i, tc := range []struct {
		state VMState
		pid   int
	}{
		{VM_RUNNING, os.Getpid()},
		{VM_QUIT, os.Getppid()}, // a new process can have the PID
		{VM_ERROR, os.Getppid()},
		{VM_BUILDING, 0},
		{VM_RUNNING, ended}, // the state changes after the end of the process
	} {
		vm := nsTVM(i, ns.Name, fmt.Sprintf("vm-%v", i))
		vm.State = tc.state
		ns.VMs.m[i] = pidVM{VM: vm, pid: tc.pid}
	}

	runCmdOK(t, ns, "optimize affinity filter [0]")
	if got, want := runCmdOK(t, ns, "optimize affinity")[0].Tabular, [][]string{{"0", fmt.Sprintf("[%v]", os.Getpid())}}; !cmp.Equal(got, want) {
		t.Errorf("optimize affinity = %q, want %q", got, want)
	}
}

// Bug: a failed "optimize affinity true" left VMs on one CPU, and no command reset them.
func TestEnableAffinityError(t *testing.T) {
	const reset = "-a -c -p 0-8191 "

	for _, tc := range []struct {
		name   string
		before bool   // affinity was on
		script string // the reply of taskset for a CPU of a VM, with $A and $B
		on     bool
		resets string // the VMs that taskset reset
	}{
		{"first", false, `[ "$4$5" != 0$B ]`, false, "AB"},
		{"again", true, `[ "$4$5" != 0$B ]`, false, "AB"},
		{"reset fails", false, `[ "$4$5" != 0$B ] && [ "$4$5" != 0-8191$A ]`, true, "B"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ns := nsTNew(t, "failed")
			a, b := sleeper(t), sleeper(t)
			ns.VMs.m[1] = pidVM{VM: nsTVM(1, ns.Name, "a"), pid: a}
			ns.VMs.m[2] = pidVM{VM: nsTVM(2, ns.Name, "b"), pid: b}

			if tc.before {
				nsTTaskset(t, "exit 0")
				runCmdOK(t, ns, "optimize affinity true")
			}

			log := filepath.Join(t.TempDir(), "log")
			nsTTaskset(t, fmt.Sprintf("A=%v B=%v\nif %v; then echo \"$@\" >> %v; else echo refused; exit 1; fi", a, b, tc.script, log))
			if got, want := runCmdErr(t, ns, "optimize affinity filter [0]"), "unable to set affinity of vm b: exit status 1: refused"; !strings.HasPrefix(got, want) {
				t.Errorf("error = %q, want %q", got, want)
			}

			done, err := os.ReadFile(log)
			if err != nil {
				t.Fatal(err)
			}
			var resets string
			for name, pid := range map[string]int{"A": a, "B": b} {
				if strings.Contains(string(done), fmt.Sprintf("%v%v\n", reset, pid)) {
					resets += name
				}
			}
			if tc.resets != strings.Join(slices.Sorted(strings.SplitSeq(resets, "")), "") {
				t.Errorf("taskset reset the VMs %q, want %q", resets, tc.resets)
			}

			if got := ns.affinityOn(); got != tc.on {
				t.Errorf("affinity on = %v, want %v", got, tc.on)
			}
			if tc.on {
				// a second try resets the VM
				nsTTaskset(t, "exit 0")
				runCmdOK(t, ns, "optimize affinity false")
			}
			if got := runCmdOK(t, ns, "optimize affinity")[0].Tabular; len(got) != 0 {
				t.Errorf("optimize affinity = %q, want no CPUs", got)
			}
		})
	}
}

func TestOptimizeAffinityCommand(t *testing.T) {
	ns := nsTNew(t, "optimize")
	nsTTaskset(t, "exit 0")
	ns.VMs.m[1] = pidVM{VM: nsTVM(1, ns.Name, "a"), pid: os.Getpid()}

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
	check("enabled", [][]string{{"0", fmt.Sprintf("[%v]", os.Getpid())}})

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
