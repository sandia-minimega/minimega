// Copyright 2016-2023 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/qmp"
	"github.com/sandia-minimega/minimega/v2/internal/recovery"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// recoverQMPTimeout is how long recovery waits for the QMP of one QEMU.
var recoverQMPTimeout = 10 * time.Second

// recoverState recovers the VLANs, taps, VMs, bridges, and mirrors of a minimega
// that ended before this one.
func recoverState() error {
	log.Info("attempting to recover any vms from previous minimega instances")

	if err := recoverVLANs(); err != nil {
		return fmt.Errorf("unable to recover VLANs: %w", err)
	}

	if err := recoverHostTaps(); err != nil {
		return fmt.Errorf("unable to recover host taps: %w", err)
	}

	namespaces, err := recovery.RecoverVMs(*f_base)
	if err != nil {
		return fmt.Errorf("unable to recover previous vms: %w", err)
	}

	for namespace, vms := range namespaces {
		log.Info("recovering vms for namespace %s", namespace)

		ns := GetOrCreateNamespace(namespace)

		for _, vm := range vms {
			if err := recoverVM(ns, vm); err != nil {
				log.Error("skipping recovery of vm %s (PID: %d) in namespace %s: %v", vm.VMID, vm.PID, namespace, err)
			}
		}
	}

	recoverMirrors()

	return nil
}

// recoverVM adds a VM of a previous minimega to ns. On an error, ns does not have
// the VM, and its folder stays.
func recoverVM(ns *Namespace, vm recovery.MinimegaQemuKVM) error {
	// the mesh can launch VMs before recoverState reads the folders
	if ns.VMs.FindVM(vm.VMID) != nil {
		log.Info("vm %s is already in namespace %s, no recovery", vm.VMID, ns.Name)
		return nil
	}

	body, err := os.ReadFile(filepath.Join(*f_base, vm.VMID, "name"))
	if err != nil {
		return fmt.Errorf("unable to read name file: %w", err)
	}

	name := strings.TrimSpace(string(body))

	log.Info("recovering vm %s (ID: %s)", name, vm.VMID)

	cfg, err := readSavedConfig(ns, vm.VMID)

	// only the configuration of a container has a filesystem path
	if cfg.FilesystemPath != "" {
		log.Warn("skipping recovery of container %s (ID: %s): container recovery is not supported", name, vm.VMID)
		return nil
	}

	reserveVMName(ns, name)

	if err != nil {
		return err
	}

	// Android recovery is intentionally unsupported for now. Android VMs do not
	// expose the KVM VNC shim and require Android-specific runtime reconstruction,
	// so do not treat them as KVM VMs during recovery.
	if androidConfigured(cfg.AndroidConfig) {
		log.Warn(
			"skipping recovery of Android VM %s (ID: %s, PID: %d): Android recovery is not supported",
			name,
			vm.VMID,
			vm.PID,
		)
		return nil
	}

	state, err := VMStateFromString(vm.State)
	if err != nil {
		return fmt.Errorf("unable to parse state: %w", err)
	}

	if len(cfg.Networks) > 0 {
		body, err = os.ReadFile(filepath.Join(*f_base, vm.VMID, "taps"))
		if err != nil {
			return fmt.Errorf("unable to read taps file: %w", err)
		}

		taps := strings.Split(string(body), "\n")

		// length of taps might be greater than length of network configs if
		// there's an empty line at the end of the file
		if len(taps) < len(cfg.Networks) {
			return errors.New("mismatch between tap and interface count")
		}

		for i, c := range cfg.Networks {
			c.Tap = taps[i]
			cfg.Networks[i] = c

			// a disconnected interface has no bridge
			if c.VLAN == DisconnectedVLAN {
				continue
			}

			br, err := bridges.Get(c.Bridge)
			if err != nil {
				return fmt.Errorf("unable to get bridge %s: %w", c.Bridge, err)
			}

			br.RecoverTap(c.Tap, c.MAC, c.VLAN, false)
			br.SetTapOwner(c.Tap, ns.Name, name)
		}
	}

	if len(cfg.Bonds) > 0 {
		body, err = os.ReadFile(filepath.Join(*f_base, vm.VMID, "bonds"))
		if err != nil {
			return fmt.Errorf("unable to read bonds file: %w", err)
		}

		bonds := strings.Split(string(body), "\n")

		// length of bond names might be greater than length of network
		// bonds if there's an empty line at the end of the file
		if !nameBonds(cfg.Bonds, bonds) {
			return errors.New("mismatch between bond name and bond count")
		}

		for i := range cfg.Bonds {
			if err := recoverBond(&cfg.Bonds[i], cfg.Networks); err != nil {
				log.Error("unable to recover bond %s of vm %s: %v", cfg.Bonds[i].Name, vm.VMID, err)
			}
		}
	}

	kvm, err := NewKVM(name, ns.Name, cfg)
	if err != nil {
		return fmt.Errorf("unable to create new vm: %w", err)
	}

	// unlock the VM and reset VM ID and PID
	if err := kvm.Recover(vm.VMID, vm.PID); err != nil {
		return err
	}

	// a snapshot has the changes of the guest, so a later start must not make it
	// again
	if kvm.Snapshot {
		for i := range kvm.Disks {
			path := kvm.diskSnapshotPath(i)
			if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
				kvm.Disks[i].SnapshotPath = path
			}
		}
	}

	if err := saveRecoveredBonds(kvm); err != nil {
		log.Warn("unable to save the bonds of vm %s: %v", vm.VMID, err)
	}

	kvm.State = state

	// a VM that QEMU runs is BUILDING until its first start
	if state&VM_KILLABLE == 0 {
		addRecoveredVM(ns, kvm)
		return nil
	}

	log.Info("finding process for vm %s (ID: %s)", name, vm.VMID)

	proc, err := os.FindProcess(vm.PID)
	if err != nil {
		return fmt.Errorf("unable to find QEMU process: %w", err)
	}

	// a QMP connection cannot be closed, so connect to QMP last
	if !kvm.Baremetal {
		log.Info("connecting to VNC for vm %s (ID: %s)", name, vm.VMID)
	}

	if err := kvm.connectVNC(); err != nil {
		return fmt.Errorf("unable to connect VNC: %w", err)
	}

	log.Info("connecting to QEMU QMP for vm %s (ID: %s)", name, vm.VMID)

	if err := recoverQMP(kvm); err != nil {
		if kvm.vncShim != nil {
			kvm.vncShim.Close()
		}
		return fmt.Errorf("unable to connect QMP: %w", err)
	}

	go kvm.qmpLogger()

	addRecoveredVM(ns, kvm)

	// Channel to signal when the process has exited
	var wait = make(chan bool)

	// waitForExit closes the VNC shim, so it starts after connectVNC
	kvm.waitForExit(proc, wait)
	kvm.waitToKill(proc, wait)

	kvm.Connect(ns.ccServer)

	return nil
}

// readSavedConfig reads the configuration in the folder of the VM with the ID.
func readSavedConfig(ns *Namespace, id string) (VMConfig, error) {
	cfg := NewVMConfig()

	f, err := os.Open(filepath.Join(*f_base, id, "config"))
	if err != nil {
		return cfg, fmt.Errorf("unable to open config file: %w", err)
	}
	defer f.Close()

	if err := cfg.ReadConfig(f, ns.Name); err != nil {
		return cfg, fmt.Errorf("unable to read config: %w", err)
	}

	return cfg, nil
}

// recoverQMP connects vm to its QEMU. A launch has no time limit, because QEMU
// answers only when its machine is ready. A recovered QEMU is normally ready.
func recoverQMP(vm *KvmVM) error {
	const delay = 100 * time.Millisecond

	deadline := time.Now().Add(recoverQMPTimeout)
	for {
		var err error
		if vm.q, err = qmp.DialDeadline(vm.path("qmp"), deadline); err == nil {
			return nil
		}
		if time.Until(deadline) <= delay {
			return err
		}

		log.Debug("qmp dial to %v: %v, redialing in %v", vm.ID, err, delay)
		time.Sleep(delay)
	}
}

// addRecoveredVM adds vm to ns. Commands from the mesh can use ns at the same
// time.
func addRecoveredVM(ns *Namespace, vm *KvmVM) {
	ns.VMs.mu.Lock()
	defer ns.VMs.mu.Unlock()

	ns.VMs.m[vm.ID] = vm
	ns.VMs.hookExit(vm)
}

// recoverBond adds a bond that Open vSwitch has to the records of its bridge.
// The taps of networks must be recovered.
func recoverBond(bond *BondConfig, networks NetConfigs) error {
	bonded := make(map[string]int)

	for _, idx := range bond.Interfaces {
		if idx < 0 || idx >= len(networks) {
			return fmt.Errorf("no such interface %d", idx)
		}

		bonded[networks[idx].Tap] = networks[idx].VLAN
	}

	br, err := bridges.Get(bond.Bridge)
	if err != nil {
		return fmt.Errorf("unable to get bridge %s: %w", bond.Bridge, err)
	}

	if err := br.RecoverBond(bond.Name, bonded); err != nil {
		return err
	}

	// a later start of the VM must not make the bond again
	bond.Created = true

	return nil
}

// reserveVMName moves the counter of ns that makes the names vm-N above name, so
// that an unnamed VM does not get the name of a recovered VM.
func reserveVMName(ns *Namespace, name string) {
	number, ok := strings.CutPrefix(name, "vm-")
	if !ok {
		return
	}

	if n, err := strconv.Atoi(number); err == nil {
		ns.vmID.SkipTo(n + 1)
	}
}

// nameBonds sets the names of the bonds of a saved configuration. The names have
// one entry for each saved bond, also for a bond that the reader skipped. It
// returns false when a bond has no entry.
func nameBonds(bonds BondConfigs, names []string) bool {
	for i := range bonds {
		if bonds[i].saved >= len(names) {
			return false
		}

		bonds[i].Name = names[bonds[i].saved]
	}

	return true
}

// saveRecoveredBonds writes the configuration and the bonds file of a VM again
// when the bonds file has other names than the bonds of the VM, as after a bond
// that the reader skipped. nameBonds finds a name by the position of the bond,
// so the two files must agree.
func saveRecoveredBonds(vm *KvmVM) error {
	body, err := os.ReadFile(vm.path("bonds"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}

	var names []string
	for _, bond := range vm.Bonds {
		names = append(names, bond.Name)
	}

	if strings.TrimSuffix(string(body), "\n") == strings.Join(names, "\n") {
		return nil
	}

	if err := writeVMConfig(vm); err != nil {
		return err
	}

	return vm.writeBonds()
}

// reserveVMIDs moves the counter of VM IDs above the ID of each instance
// folder in the base folder, so that a new VM does not take the ID or the
// folder of a VM that recoverState recovers or skips. Call it before the mesh
// can launch a VM. A base folder that does not exist has no IDs to reserve.
func reserveVMIDs() error {
	entries, err := os.ReadDir(*f_base)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}

	for _, entry := range entries {
		if id, err := strconv.Atoi(entry.Name()); err == nil && entry.IsDir() {
			vmID.SkipTo(id + 1)
		}
	}

	return nil
}
