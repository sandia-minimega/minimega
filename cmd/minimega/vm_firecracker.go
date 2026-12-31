// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"fmt"
	"os"
	"path/filepath"
)

// fcMarkerFile marks the instance directory of a Firecracker VM, so that
// recovery still recognizes it under a different -firecracker-dir.
const fcMarkerFile = "firecracker-vm"

func fcMarkInstanceDir(dir string) error {
	return os.WriteFile(filepath.Join(dir, fcMarkerFile), nil, 0600)
}

// fcIgnoredLaunchSettings returns a warning for each container setting, the
// Android settings, and optimize hugepages that a launch of Firecracker VMs
// ignores. hugepages is the hugepages path of the namespace.
func fcIgnoredLaunchSettings(cfg VMConfig, hugepages string) []string {
	var res []string

	if hugepages != "" {
		res = append(res, fmt.Sprintf("firecracker VMs ignore optimize hugepages %v", hugepages))
	}

	c := cfg.ContainerConfig
	for _, v := range []struct {
		set bool
		key string
	}{
		{c.FilesystemPath != "", "filesystem"},
		{c.Hostname != "", "hostname"},
		{len(c.Init) > 0 && !(len(c.Init) == 1 && c.Init[0] == "/init"), "init"},
		{c.Preinit != "", "preinit"},
		{c.Fifos != 0, "fifos"},
		{len(c.VolumePaths) > 0, "volume"},
	} {
		if v.set {
			res = append(res, fmt.Sprintf("firecracker VMs ignore vm config %v", v.key))
		}
	}

	if androidConfigured(cfg.AndroidConfig) {
		res = append(res, "firecracker VMs ignore the vm config android settings")
	}

	return res
}

func fcSerialTail(vm *FirecrackerVM, limit int) ([]byte, error) {
	path, err := vm.Info("console")
	if err != nil {
		return nil, err
	}

	out, err := fcTail(path, int64(limit))
	if err != nil {
		return nil, fmt.Errorf("unable to read serial port 0 for VM %s: %v", vm.GetName(), err)
	}

	return out, nil
}

// fcRecoveredID returns the VM ID and true if the instance directory at
// base/vmid belongs to a Firecracker VM: it is in -firecracker-dir or has the
// marker file.
func fcRecoveredID(base, vmid string) (string, bool) {
	dir := fcResolve(filepath.Join(base, vmid))
	if filepath.Dir(dir) != filepath.Join(fcResolve(*f_firecrackerDir), "vm") {
		if _, err := os.Stat(filepath.Join(dir, fcMarkerFile)); err != nil {
			return "", false
		}
	}

	return filepath.Base(dir), true
}
