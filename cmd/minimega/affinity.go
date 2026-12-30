// Copyright 2015-2023 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strconv"
	"syscall"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// initAffinity creates affinityCPUSets according to affinityFilter.
func (ns *Namespace) initAffinity() {
	ns.affinityMu.Lock()
	defer ns.affinityMu.Unlock()

	ns.affinityCPUSets = make(map[string][]int)
	if len(ns.affinityFilter) > 0 {
		for _, cpu := range ns.affinityFilter {
			ns.affinityCPUSets[cpu] = []int{}
		}

		return
	}

	for i := 0; i < runtime.NumCPU(); i++ {
		ns.affinityCPUSets[strconv.Itoa(i)] = []int{}
	}
}

func (ns *Namespace) affinityOn() bool {
	ns.affinityMu.Lock()
	defer ns.affinityMu.Unlock()

	return ns.affinityEnabled
}

// setAffinityFilter sets the CPUs that the next initAffinity uses.
func (ns *Namespace) setAffinityFilter(cpus []string) {
	ns.affinityMu.Lock()
	defer ns.affinityMu.Unlock()

	ns.affinityFilter = cpus
}

// enableAffinity applies affinity to all VMs in the namespace. If affinity was
// already assigned to some VMs, they will be reassigned. On error, affinity is
// disabled.
func (ns *Namespace) enableAffinity() error {
	// clear previous affinity
	ns.initAffinity()

	err := ns.Apply(Wildcard, func(vm VM, _ bool) (bool, error) {
		return true, ns.pinVM(vm)
	})

	ns.affinityMu.Lock()
	ns.affinityEnabled = true
	ns.affinityMu.Unlock()

	if err != nil {
		// affinity stays enabled if a VM fails to reset, so a retry can reset it
		return errors.Join(err, ns.disableAffinity())
	}

	return nil
}

// pinVM adds affinity to a VM that has a process. An exited VM keeps its PID,
// which the kernel may have reused.
func (ns *Namespace) pinVM(vm VM) error {
	pid := vm.GetPID()
	if pid == 0 || vm.GetState()&VM_KILLABLE == 0 {
		return nil
	}

	err := ns.addAffinity(vm)
	if err != nil && syscall.Kill(pid, 0) == syscall.ESRCH {
		log.Warn("unable to set affinity for exited %v: %v", pid, err)
		return nil
	} else if err != nil {
		return fmt.Errorf("unable to set affinity of vm %v: %w", vm.GetName(), err)
	}

	return nil
}

// addAffinity adds affinity to a single VM. A VM that has a CPU keeps it.
func (ns *Namespace) addAffinity(vm VM) error {
	pid := vm.GetPID() // takes the VM lock, so call before affinityMu

	ns.affinityMu.Lock()
	defer ns.affinityMu.Unlock()

	// a VM whose start failed stays BUILDING, and its next start comes here
	for cpu, pids := range ns.affinityCPUSets {
		if slices.Contains(pids, pid) {
			return setAffinity(cpu, pid)
		}
	}

	// find cpu with the fewest number of entries
	var cpu string
	for k, v := range ns.affinityCPUSets {
		if cpu == "" {
			cpu = k
			continue
		}
		if len(v) < len(ns.affinityCPUSets[cpu]) {
			cpu = k
		}
	}

	if cpu == "" {
		return errors.New("could not find a valid CPU set!")
	}

	if err := setAffinity(cpu, pid); err != nil {
		// taskset may have pinned some threads before failing
		if err := clearAffinity(pid); err != nil {
			log.Warn("unable to clear affinity for %v: %v", pid, err)
		}
		return err
	}

	ns.affinityCPUSets[cpu] = append(ns.affinityCPUSets[cpu], pid)
	return nil
}

// dropAffinity removes the PID of an exited VM from the CPU sets.
func (ns *Namespace) dropAffinity(pid int) {
	ns.affinityMu.Lock()
	defer ns.affinityMu.Unlock()

	for cpu, pids := range ns.affinityCPUSets {
		ns.affinityCPUSets[cpu] = slices.DeleteFunc(pids, func(p int) bool { return p == pid })
	}
}

func (ns *Namespace) disableAffinity() error {
	ns.affinityMu.Lock()
	defer ns.affinityMu.Unlock()

	if !ns.affinityEnabled {
		return errors.New("affinity is not enabled for this namespace")
	}

	var errs []error

	for cpu, pids := range ns.affinityCPUSets {
		var failed []int
		for _, pid := range pids {
			if err := clearAffinity(pid); err != nil {
				// the VM may have exited; don't let that block disabling
				if syscall.Kill(pid, 0) == syscall.ESRCH {
					log.Warn("unable to clear affinity for exited %v: %v", pid, err)
					continue
				}
				errs = append(errs, fmt.Errorf("unable to clear affinity for %v: %v", pid, err))
				failed = append(failed, pid)
			}
		}

		ns.affinityCPUSets[cpu] = failed
	}

	// keep the live PIDs that failed tracked so that a retry can reset them
	if len(errs) > 0 {
		return errors.Join(errs...)
	}

	ns.affinityCPUSets = nil
	ns.affinityEnabled = false
	return nil
}

// setAffinity sets the affinity for the PID to the given CPU.
func setAffinity(cpu string, pid int) error {
	log.Debug("set affinity to %v for %v", cpu, pid)

	out, err := processWrapper("taskset", "-a", "-c", "-p", cpu, strconv.Itoa(pid))
	if err != nil {
		return fmt.Errorf("%v: %v", err, out)
	}
	return nil
}

// allCPUs covers every CPU number Linux supports; taskset ignores those the
// host lacks.
const allCPUs = "0-8191"

// clearAffinity removes the affinity for a PID.
func clearAffinity(pid int) error {
	log.Debug("clear affinity for %v", pid)

	out, err := processWrapper("taskset", "-a", "-c", "-p", allCPUs, strconv.Itoa(pid))
	if err != nil {
		return fmt.Errorf("%v: %v", err, out)
	}
	return nil
}
