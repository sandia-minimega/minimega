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

// affinityOn reports whether affinity is enabled.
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
// already assigned to some VMs, they will be reassigned.
func (ns *Namespace) enableAffinity() error {
	// clear previous affinity
	ns.initAffinity()

	err := ns.Apply(Wildcard, func(vm VM, _ bool) (bool, error) {
		return true, ns.addAffinity(vm)
	})

	if err == nil {
		ns.affinityMu.Lock()
		ns.affinityEnabled = true
		ns.affinityMu.Unlock()
	}

	return err
}

// addAffinity adds affinity to a single VM. A VM that has a CPU keeps it.
func (ns *Namespace) addAffinity(vm VM) error {
	ns.affinityMu.Lock()
	defer ns.affinityMu.Unlock()

	pid := vm.GetPID()

	// a VM whose start was refused stays in BUILDING, and its next start comes here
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
		return err
	}

	ns.affinityCPUSets[cpu] = append(ns.affinityCPUSets[cpu], pid)
	return nil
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

// allCPUs has each CPU number that Linux can have. taskset ignores the numbers
// that the host does not have.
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
