// Copyright 2016-2023 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/bridge"
	"github.com/sandia-minimega/minimega/v2/internal/qmp"
	"github.com/sandia-minimega/minimega/v2/internal/recovery"
	"github.com/sandia-minimega/minimega/v2/internal/vlans"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// recoverQMPTimeout is how long recovery waits to connect to a QEMU's QMP.
var recoverQMPTimeout = 10 * time.Second

// recoverState recovers the VLANs, taps, VMs, bridges, and mirrors of a
// previous minimega instance.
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

	var skipped []recovery.MinimegaQemuKVM

	// taps of the recovered VMs, including those not on a bridge
	taken := make(map[string]bool)

	for namespace, vms := range namespaces {
		log.Info("recovering vms for namespace %s", namespace)

		ns := GetOrCreateNamespace(namespace)

		for _, vm := range vms {
			if err := recoverVM(ns, vm); err != nil {
				log.Error("skipping recovery of vm %s (PID: %d) in namespace %s: %v", vm.VMID, vm.PID, namespace, err)
			}

			recovered := ns.VMs.FindVM(vm.VMID)
			if recovered == nil {
				skipped = append(skipped, vm)
				continue
			}

			for _, nic := range recovered.GetNetworks() {
				taken[nic.Tap] = true
			}
		}
	}

	recoverMirrors()
	recordSkippedTaps(skipped, taken)

	return nil
}

// recoverVM adds a VM of a previous minimega to ns. On error, ns does not have
// the VM, and its directory is left in place.
func recoverVM(ns *Namespace, vm recovery.MinimegaQemuKVM) error {
	// the mesh may launch VMs before recoverState reads the directories
	if ns.VMs.FindVM(vm.VMID) != nil {
		log.Info("vm %s is already in namespace %s, not recovering", vm.VMID, ns.Name)
		return nil
	}

	body, err := os.ReadFile(filepath.Join(*f_base, vm.VMID, "name"))
	if err != nil {
		return fmt.Errorf("unable to read name file: %w", err)
	}

	name := strings.TrimSpace(string(body))

	log.Info("recovering vm %s (ID: %s)", name, vm.VMID)

	cfg, err := readSavedConfig(ns, vm.VMID)

	// a start without -recover reuses the IDs, so a link may point to the
	// directory of a newer VM
	if cfg.UUID != "" && cfg.UUID != vm.UUID {
		return fmt.Errorf("its directory now belongs to vm %s", cfg.UUID)
	}

	// only a container's config has a filesystem path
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

	// a snapshot holds the guest's changes, so a later start must not
	// recreate it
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

	// the name of an alias that is gone may be reused for a new alias
	if kvm.updateVLANAliases() {
		if err := writeVMConfig(kvm); err != nil {
			log.Warn("unable to save the VLANs of vm %s: %v", vm.VMID, err)
		}
	}

	kvm.State = state

	// a VM with a QEMU process stays BUILDING until its first start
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

		// RecoverVMs reports a VM saved in ERROR or QUIT as PAUSED: the
		// matched process may not be its QEMU
		saved, rerr := os.ReadFile(kvm.path("state"))
		old, serr := VMStateFromString(strings.TrimSpace(string(saved)))
		if rerr == nil && serr == nil && old&VM_KILLABLE == 0 {
			log.Error("unable to connect QMP of vm %s (PID: %d): %v. Recovering it as %v with no process", vm.VMID, vm.PID, err, old)
			kvm.State, kvm.Pid, kvm.VNCPort, kvm.vncShim = old, 0, 0, nil
			addRecoveredVM(ns, kvm)
			return nil
		}

		return fmt.Errorf("unable to connect QMP: %w", err)
	}

	go kvm.qmpLogger()

	addRecoveredVM(ns, kvm)

	// Channel to signal when the process has exited
	var wait = make(chan bool)

	// waitForExit closes the VNC shim, so start it after connectVNC
	kvm.waitForExit(proc, wait)
	kvm.waitToKill(proc, wait)

	kvm.Connect(ns.ccServer)

	return nil
}

// recordSkippedTaps records the taps and bonds of the VMs that recovery
// skipped, so that minimega removes them. Call it after all VMs are recovered:
// a skipped VM may name a tap that now belongs to another VM.
func recordSkippedTaps(vms []recovery.MinimegaQemuKVM, taken map[string]bool) {
	// When two of the VMs name the same tap, the newer VM owns it. The IDs do
	// not show which is newer: a start without -recover begins at 0 again.
	written := make(map[string]time.Time)
	for _, vm := range vms {
		if fi, err := os.Stat(filepath.Join(*f_base, vm.VMID, "taps")); err == nil {
			written[vm.VMID] = fi.ModTime()
		}
	}
	slices.SortFunc(vms, func(a, b recovery.MinimegaQemuKVM) int {
		if order := written[b.VMID].Compare(written[a.VMID]); order != 0 {
			return order
		}
		i, _ := strconv.Atoi(a.VMID)
		j, _ := strconv.Atoi(b.VMID)
		return j - i
	})

	for _, vm := range vms {
		ns := GetOrCreateNamespace(vm.Namespace)

		// on error, cfg holds what was read before it
		cfg, err := readSavedConfig(ns, vm.VMID)
		if err != nil {
			log.Warn("skipped vm %s may leave a port on its bridge: %v", vm.VMID, err)
		}

		// a start without -recover reuses the IDs, so a link may point to the
		// directory of a newer VM
		if cfg.UUID != "" && cfg.UUID != vm.UUID {
			log.Info("directory %s now belongs to vm %s, not vm %s of namespace %s", vm.VMID, cfg.UUID, vm.UUID, ns.Name)
			continue
		}

		name, _ := os.ReadFile(filepath.Join(*f_base, vm.VMID, "name"))
		taps, err := os.ReadFile(filepath.Join(*f_base, vm.VMID, "taps"))
		if err != nil {
			if len(cfg.Networks) > 0 {
				log.Warn("unable to read taps of skipped vm %s: %v", vm.VMID, err)
			}
			continue
		}

		var recorded bool
		for i, tap := range strings.Split(string(taps), "\n") {
			if i < len(cfg.Networks) && !taken[tap] && recordSkippedTap(tap, cfg.Networks[i], ns.Name, strings.TrimSpace(string(name))) {
				cfg.Networks[i].Tap = tap
				recorded = true
			}

			taken[tap] = true
		}

		if !recorded || len(cfg.Bonds) == 0 {
			continue
		}

		bonds, err := os.ReadFile(filepath.Join(*f_base, vm.VMID, "bonds"))
		if err == nil && !nameBonds(cfg.Bonds, strings.Split(string(bonds), "\n")) {
			err = errors.New("mismatch between bond name and bond count")
		}
		if err != nil {
			log.Warn("unable to record bonds of skipped vm %s: %v", vm.VMID, err)
			continue
		}

		for _, bond := range cfg.Bonds {
			// the bridge keeps the port of a bond that lost some of its devices
			bond.Interfaces = slices.DeleteFunc(bond.Interfaces, func(idx int) bool {
				return idx < 0 || idx >= len(cfg.Networks) || cfg.Networks[idx].Tap == ""
			})
			if len(bond.Interfaces) == 0 {
				continue
			}

			if err := recoverBond(&bond, cfg.Networks); err != nil {
				log.Warn("unable to record bond %s of skipped vm %s: %v", bond.Name, vm.VMID, err)
			}
		}
	}
}

// recordSkippedTap reports whether it recorded tap on the bridge of c.
func recordSkippedTap(tap string, c NetConfig, namespace, name string) bool {
	if tap == "" || c.VLAN == DisconnectedVLAN {
		return false
	}

	if _, err := os.Lstat(filepath.Join("/sys/class/net", tap)); err != nil {
		return false
	}

	if _, err := bridges.FindTap(tap); err == nil {
		return false
	}

	br, err := bridges.GetExisting(c.Bridge)
	if err != nil {
		log.Warn("unable to record tap %s of skipped vm %s: %v", tap, name, err)
		return false
	}

	br.RecoverTap(tap, c.MAC, c.VLAN, false)
	br.SetTapOwner(tap, namespace, name)

	return true
}

func readSavedConfig(ns *Namespace, id string) (VMConfig, error) {
	cfg := NewVMConfig()

	f, err := os.Open(filepath.Join(*f_base, id, "config"))
	if err != nil {
		return cfg, fmt.Errorf("unable to open config file: %w", err)
	}
	defer f.Close()

	err = cfg.ReadConfig(f, ns.Name)
	if errors.Is(err, vlans.ErrUnallocated) {
		if perr := usePortVLANs(&cfg, id); perr != nil {
			err = fmt.Errorf("%w: %w", err, perr)
		} else {
			err = nil
		}
	}
	if err != nil {
		return cfg, fmt.Errorf("unable to read config: %w", err)
	}

	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return cfg, fmt.Errorf("unable to read config: %w", err)
	}
	if err := cfg.Networks.readGeneratedMACs(f); err != nil {
		return cfg, fmt.Errorf("unable to read config: %w", err)
	}

	return cfg, nil
}

// usePortVLANs gives each interface of cfg with UnknownVLAN the VLAN of its
// OVS port. An older minimega left the alias in the config after "clear vlans".
func usePortVLANs(cfg *VMConfig, id string) error {
	body, err := os.ReadFile(filepath.Join(*f_base, id, "taps"))
	if err != nil {
		return fmt.Errorf("unable to read taps file: %w", err)
	}
	taps := strings.Split(string(body), "\n")

	ports, err := bridge.PortVLANs()
	if err != nil {
		return err
	}

	var errs []error
	for i := range cfg.Networks {
		nic := &cfg.Networks[i]
		if nic.VLAN != UnknownVLAN {
			continue
		}

		if i >= len(taps) {
			errs = append(errs, errors.New("mismatch between tap and interface count"))
			break
		}

		vlan, err := portVLAN(ports, taps[i])
		if err != nil {
			errs = append(errs, err)
			continue
		}

		log.Warn("alias %q of vm %v has no VLAN, using VLAN %v of the port %v", nic.Alias, id, vlan, taps[i])
		nic.VLAN = vlan
	}

	// as in ReadFieldConfig: the VLAN of the bond's first connected interface
	for i := range cfg.Bonds {
		bond := &cfg.Bonds[i]
		for _, idx := range bond.Interfaces {
			if idx < len(cfg.Networks) && cfg.Networks[idx].VLAN >= 0 {
				bond.VLAN = cfg.Networks[idx].VLAN
				break
			}
		}
	}

	return errors.Join(errs...)
}

// portVLAN returns the VLAN of tap in ports, as returned by bridge.PortVLANs.
// It blacklists a VLAN that has no alias, so that no new alias gets it.
func portVLAN(ports map[string]int, tap string) (int, error) {
	vlan, ok := ports[tap]
	if !ok {
		return 0, fmt.Errorf("no port %q in Open vSwitch", tap)
	}

	return vlans.ParseVLAN("", strconv.Itoa(vlan))
}

// recoverQMP connects vm to its QEMU, giving up after recoverQMPTimeout. Unlike
// a QEMU that was just launched, a recovered QEMU should answer at once.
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

// addRecoveredVM adds vm to ns. It locks, since mesh commands may be using ns.
func addRecoveredVM(ns *Namespace, vm *KvmVM) {
	ns.VMs.mu.Lock()
	defer ns.VMs.mu.Unlock()

	ns.VMs.m[vm.ID] = vm
	ns.VMs.hookExit(vm)
}

// recoverBond records a bond that exists in Open vSwitch on its bridge. The
// taps of networks must already be recovered.
func recoverBond(bond *BondConfig, networks NetConfigs) error {
	bonded := make(map[string]int)

	for _, idx := range bond.Interfaces {
		if idx < 0 || idx >= len(networks) {
			return fmt.Errorf("no such interface %d", idx)
		}

		bonded[networks[idx].Tap] = networks[idx].VLAN
	}

	br, err := bridges.GetExisting(bond.Bridge)
	if err != nil {
		return fmt.Errorf("unable to get bridge %s: %w", bond.Bridge, err)
	}

	if err := br.RecoverBond(bond.Name, bonded); err != nil {
		return err
	}

	// a later start of the VM must not create the bond again
	bond.Created = true

	return nil
}

// reserveVMName advances the vm-N name counter of ns past name, so that an
// unnamed VM does not get the name of a recovered VM.
func reserveVMName(ns *Namespace, name string) {
	number, ok := strings.CutPrefix(name, "vm-")
	if !ok {
		return
	}

	if n, err := strconv.Atoi(number); err == nil {
		ns.vmID.SkipTo(n + 1)
	}
}

// nameBonds names the bonds of a saved config. names has one entry per saved
// bond, including those that the reader skipped.
func nameBonds(bonds BondConfigs, names []string) bool {
	for i := range bonds {
		if bonds[i].saved >= len(names) {
			return false
		}

		bonds[i].Name = names[bonds[i].saved]
	}

	return true
}

// saveRecoveredBonds rewrites the config and the bonds file when the reader
// skipped a bond, since nameBonds looks up a name by its position in the file.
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

// reserveVMIDs keeps new VMs out of the instance directories that recoverState
// recovers or skips. Call it before the mesh can launch VMs.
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
