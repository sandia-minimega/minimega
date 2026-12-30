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

// enableAffinity applies affinity to all VMs in the namespace. If affinity was
// already assigned to some VMs, they will be reassigned.
func (ns *Namespace) enableAffinity() error {
	// clear previous affinity
	ns.initAffinity()

	err := ns.Apply(Wildcard, func(vm VM, _ bool) (bool, error) {
		return true, ns.addAffinity(vm)
	})

	if err == nil {
		ns.affinityEnabled = true
	}

	return err
}

// addAffinity adds affinity to a single VM.
func (ns *Namespace) addAffinity(vm VM) error {
	ns.affinityMu.Lock()
	defer ns.affinityMu.Unlock()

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

	if err := setAffinity(cpu, vm.GetPID()); err != nil {
		return err
	}

	ns.affinityCPUSets[cpu] = append(ns.affinityCPUSets[cpu], vm.GetPID())
	return nil
}

// dropAffinity forgets the PID of a VM that exited.
func (ns *Namespace) dropAffinity(pid int) {
	ns.affinityMu.Lock()
	defer ns.affinityMu.Unlock()

	for cpu, pids := range ns.affinityCPUSets {
		ns.affinityCPUSets[cpu] = slices.DeleteFunc(pids, func(p int) bool { return p == pid })
	}
}

func (ns *Namespace) disableAffinity() error {
	if !ns.affinityEnabled {
		return errors.New("affinity is not enabled for this namespace")
	}

	ns.affinityMu.Lock()
	defer ns.affinityMu.Unlock()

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

// setAffinityArgs returns the command that sets the affinity of all the
// threads of the PID. Threads that start later, such as the vCPU threads of a
// Firecracker VMM, get the same affinity.
func setAffinityArgs(cpu string, pid int) []string {
	return []string{"taskset", "-a", "-c", "-p", cpu, strconv.Itoa(pid)}
}

// setAffinity sets the affinity for the PID to the given CPU.
func setAffinity(cpu string, pid int) error {
	log.Debug("set affinity to %v for %v", cpu, pid)

	out, err := processWrapper(setAffinityArgs(cpu, pid)...)
	if err != nil {
		return fmt.Errorf("%v: %v", err, out)
	}
	return nil
}

// clearAffinity removes the affinity of all the threads of a PID.
func clearAffinity(pid int) error {
	log.Debug("clear affinity for %v", pid)

	out, err := processWrapper("taskset", "-a", "-p", "0xffffffffffffffff", strconv.Itoa(pid))
	if err != nil {
		return fmt.Errorf("%v: %v", err, out)
	}
	return nil
}
