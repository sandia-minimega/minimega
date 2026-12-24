// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"path/filepath"
	"strings"
	"testing"
)

// Each step of the cgroup v2 setup returns its error. The cgroups are folders
// with plain files.
func TestCgroupStepErrors(t *testing.T) {
	for _, tt := range []struct {
		name string
		run  func(t *testing.T, root string) error
		want string
	}{
		{"no controllers file", func(*testing.T, string) error {
			return cgroupInitUnified()
		}, "cgroup.controllers: no such file"},
		{"minimega is a file", func(t *testing.T, root string) error {
			fakeCgroup(t, root, "cgroup.controllers", "cpu memory\n")
			fakeCgroup(t, root, "minimega", "")
			return cgroupInitUnified()
		}, "cgroup mkdir: "},
		{"init is a file", func(t *testing.T, root string) error {
			fakeCgroup(t, root, "init", "")
			return cgroupVacate(root)
		}, "cgroup mkdir: "},
		{"no process list", func(_ *testing.T, root string) error {
			return cgroupVacate(root)
		}, "cgroup.procs: no such file"},
		{"cgroup of a VM with a file", func(t *testing.T, root string) error {
			fakeCgroup(t, filepath.Join(root, "7"), "file", "")
			return cgroupCreate(filepath.Join(root, "7"))
		}, "directory not empty"},
		{"no parent for the cgroup of a VM", func(*testing.T, string) error {
			return cgroupPopulateUnified(7, 1, 1)
		}, "mkdir "},
		// the load of the program fails without root, and the attach with root
		{"no device filter", func(t *testing.T, _ string) error {
			fakeCgroup(t, cgroupDir(""), "file", "")
			return cgroupPopulateUnified(7, 1, 1)
		}, "device filter: "},
		{"bad device rule", func(_ *testing.T, root string) error {
			return cgroupDeviceFilter(root, []string{"c 1:3"})
		}, "invalid device rule: c 1:3"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			setCgroup(t, root)
			original := cgroupRoot.Load()
			t.Cleanup(func() { cgroupRoot.Store(original) })

			if err := tt.run(t, root); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error %v, want %q", err, tt.want)
			}
		})
	}
}

// Without cgroup.subtree_control, or without a cgroup v2 path in
// /proc/self/cgroup, minimega has no delegated cgroup.
func TestCgroupOwnDelegatedNoPath(t *testing.T) {
	root := fakeCgroupSelf(t, "/svc/init")
	svc := filepath.Join(root, "svc")
	fakeCgroup(t, svc, "cgroup.controllers", "cpu memory\n")
	setDelegated(t, svc)
	if dir, ok := cgroupOwnDelegated(); ok || dir != filepath.Join(svc, "init") {
		t.Errorf("no cgroup.subtree_control: got %v, %v, want the own cgroup, not delegated", dir, ok)
	}

	cgroupSelf = filepath.Join(t.TempDir(), "cgroup")
	if dir, ok := cgroupOwnDelegated(); ok || dir != "" {
		t.Errorf("no file: got %v, %v, want none", dir, ok)
	}

	fakeCgroup(t, filepath.Dir(cgroupSelf), "cgroup", "4:memory:/svc\n")
	if dir, ok := cgroupOwnDelegated(); ok || dir != "" {
		t.Errorf("cgroup v1 only: got %v, %v, want none", dir, ok)
	}

	setCgroup(t, filepath.Join(root, "missing"))
	if cgroupUnified() {
		t.Error("a missing folder is a cgroup v2")
	}
}
