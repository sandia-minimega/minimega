// Copyright 2016-2023 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"
	"fmt"
	"io/ioutil"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/sandia-minimega/minimega/v2/internal/recovery"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

func recover() error {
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

	// New VMs must not reuse the ID of a VM from the previous instance, because
	// its instance directory or link can still exist in the base directory.
	maxID := -1
	noteID := func(id string) {
		if n, err := strconv.Atoi(id); err == nil && n > maxID {
			maxID = n
		}
	}

	entries, err := os.ReadDir(*f_base)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("unable to read base directory: %w", err)
	}

	for _, e := range entries {
		noteID(e.Name())
	}

	for namespace, vms := range namespaces {
		log.Info("recovering vms for namespace %s", namespace)

		ns := GetOrCreateNamespace(namespace)

		for _, vm := range vms {
			if id, ok := fcRecoveredID(*f_base, vm.VMID); ok {
				noteID(id)

				body, _ := ioutil.ReadFile(filepath.Join(*f_base, vm.VMID, "name"))
				log.Warn(
					"skipping recovery of Firecracker VM %s (ID: %s): firecracker VMs are not recovered after a minimega restart",
					strings.TrimSpace(string(body)),
					id,
				)
				continue
			}

			noteID(vm.VMID)

			body, err := ioutil.ReadFile(filepath.Join(*f_base, vm.VMID, "name"))
			if err != nil {
				return fmt.Errorf("unable to read name file for vm %s: %w", vm.VMID, err)
			}

			name := strings.TrimSpace(string(body))

			log.Info("recovering vm %s (ID: %s)", name, vm.VMID)

			f, err := os.Open(filepath.Join(*f_base, vm.VMID, "config"))
			if err != nil {
				return fmt.Errorf("unable to open config file for vm %s: %w", vm.VMID, err)
			}

			cfg := NewVMConfig()
			if err := cfg.ReadConfig(f, namespace); err != nil {
				f.Close()
				return fmt.Errorf("unable to read config for vm %s: %w", vm.VMID, err)
			}

			f.Close()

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
				continue
			}

			if len(cfg.Networks) > 0 {
				body, err = ioutil.ReadFile(filepath.Join(*f_base, vm.VMID, "taps"))
				if err != nil {
					return fmt.Errorf("unable to read taps file for vm %s: %w", vm.VMID, err)
				}

				taps := strings.Split(string(body), "\n")

				// length of taps might be greater than length of network configs if
				// there's an empty line at the end of the file
				if len(taps) < len(cfg.Networks) {
					return fmt.Errorf("mismatch between tap and interface count for vm %s", vm.VMID)
				}

				for i, c := range cfg.Networks {
					c.Tap = taps[i]
					cfg.Networks[i] = c

					br, err := bridges.Get(c.Bridge)
					if err != nil {
						return fmt.Errorf("unable to get bridge %s: %w", c.Bridge, err)
					}

					br.RecoverTap(c.Tap, c.MAC, c.VLAN, false)
					br.SetTapOwner(c.Tap, namespace, name)
				}
			}

			if len(cfg.Bonds) > 0 {
				body, err = ioutil.ReadFile(filepath.Join(*f_base, vm.VMID, "bonds"))
				if err != nil {
					return fmt.Errorf("unable to read bonds file for vm %s: %w", vm.VMID, err)
				}

				bonds := strings.Split(string(body), "\n")

				// length of bond names might be greater than length of network
				// bonds if there's an empty line at the end of the file
				if len(bonds) < len(cfg.Bonds) {
					return fmt.Errorf("mismatch between bond name and bond count for vm %s", vm.VMID)
				}

				for i, b := range cfg.Bonds {
					b.Name = bonds[i]
					cfg.Bonds[i] = b

					br, err := bridges.Get(b.Bridge)
					if err != nil {
						return fmt.Errorf("unable to get bridge %s: %w", b.Bridge, err)
					}

					bonded := make(map[string]int)

					for _, idx := range b.Interfaces {
						n := cfg.Networks[idx]
						bonded[n.Tap] = n.VLAN
					}

					br.RecoverBond(b.Name, bonded)
				}
			}

			kvm, err := NewKVM(name, namespace, cfg)
			if err != nil {
				return fmt.Errorf("unable to create new vm %s: %w", vm.VMID, err)
			}

			// unlock the VM and reset VM ID and PID
			if err := kvm.Recover(vm.VMID, vm.PID); err != nil {
				return fmt.Errorf("unable to recover vm %s: %w", vm.VMID, err)
			}

			// add VM to namespace
			ns.VMs.m[kvm.ID] = kvm
			ns.VMs.hookExit(kvm)

			state, err := VMStateFromString(vm.State)
			if err != nil {
				return fmt.Errorf("unable to parse state for vm %s: %w", vm.VMID, err)
			}

			kvm.State = state

			if state == VM_RUNNING || state == VM_PAUSED {
				log.Info("finding process for vm %s (ID: %s)", name, vm.VMID)

				proc, err := os.FindProcess(vm.PID)
				if err != nil {
					return fmt.Errorf("unable to find QEMU process for vm %s: %w", vm.VMID, err)
				}

				// Channel to signal when the process has exited
				var wait = make(chan bool)

				kvm.waitForExit(proc, wait)

				log.Info("connecting to QEMU QMP for vm %s (ID: %s)", name, vm.VMID)

				if err := kvm.connectQMP(); err != nil {
					return fmt.Errorf("unable to connect QMP for vm %s: %w", vm.VMID, err)
				}

				go kvm.qmpLogger()

				if !kvm.Baremetal {
					log.Info("connecting to VNC for vm %s (ID: %s)", name, vm.VMID)
				}

				if err := kvm.connectVNC(); err != nil {
					return fmt.Errorf("unable to connect VNC for vm %s: %w", vm.VMID, err)
				}

				kvm.waitToKill(proc, wait)
				kvm.Connect(ns.ccServer, false)
			}
		}
	}

	recoverMirrors()

	vmID.SkipPast(maxID)

	return nil
}
