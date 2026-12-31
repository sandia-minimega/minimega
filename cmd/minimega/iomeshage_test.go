// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

// TestIOMRel checks the name that iomHelper gives to Get, iomWait, and
// AddWaiter. A transfer of "/blocker/disk.img" is named "blocker/disk.img",
// so a name with a leading slash made iomWait return before the transfer
// ended, and iomHelper missed its failure. The local path stays the same.
func TestIOMRel(t *testing.T) {
	old := *f_iomBase
	*f_iomBase = "/srv/files"
	t.Cleanup(func() { *f_iomBase = old })

	for _, tc := range []struct {
		file, name, dst string
	}{
		{"/blocker/disk.img", "blocker/disk.img", "/srv/files/blocker/disk.img"},
		{"//blocker//disk.img/", "blocker/disk.img", "/srv/files/blocker/disk.img"},
		{"/a/../blocker/disk.img", "blocker/disk.img", "/srv/files/blocker/disk.img"},
		{"/../blocker/disk.img", "blocker/disk.img", "/srv/files/blocker/disk.img"},
		{"/srv/files/blocker/disk.img", "blocker/disk.img", "/srv/files/blocker/disk.img"},
		{"blocker/disk.img", "blocker/disk.img", "/srv/files/blocker/disk.img"},
		{"/blocker/*.img", "blocker/*.img", "/srv/files/blocker/*.img"},
		{"/srv/files", ".", "/srv/files"},
		{"/srv/files/", ".", "/srv/files"},
		{"", ".", "/srv/files"},
		{"/", "", "/srv/files"},
	} {
		name, err := iomRel(tc.file)
		if err != nil || name != tc.name {
			t.Errorf("iomRel(%q) = %q, %v; want %q", tc.file, name, err, tc.name)
		}
		if strings.HasPrefix(name, "/") {
			t.Errorf("iomRel(%q) = %q: iomWait does not match a transfer name to it", tc.file, name)
		}
		if dst := filepath.Join(*f_iomBase, name); dst != tc.dst {
			t.Errorf("iomRel(%q): local path %q, want %q", tc.file, dst, tc.dst)
		}
	}
}

func TestIOMBackingFile(t *testing.T) {
	oldInfo, oldCache := iomDiskInfo, iomBackings
	t.Cleanup(func() { iomDiskInfo, iomBackings = oldInfo, oldCache })
	iomBackings = newStatCache[string]()

	var calls int
	var fail bool
	iomDiskInfo = func(image string) (DiskInfo, error) {
		calls++
		if fail {
			return DiskInfo{}, errors.New("qemu-img failed")
		}
		return DiskInfo{Name: image, BackingFile: "base.qcow2"}, nil
	}

	dir := t.TempDir()
	img := fcWriteFile(t, filepath.Join(dir, "a.qcow2"), []byte("overlay"))

	check := func(wantBacking string, wantOK bool, wantCalls int) {
		t.Helper()
		backing, ok := iomBackingFile(img)
		if backing != wantBacking || ok != wantOK {
			t.Errorf("iomBackingFile() = %q, %v, want %q, %v", backing, ok, wantBacking, wantOK)
		}
		if calls != wantCalls {
			t.Errorf("qemu-img calls = %d, want %d", calls, wantCalls)
		}
	}

	check("base.qcow2", true, 1)
	check("base.qcow2", true, 1)

	// A changed file runs qemu-img again, and a failure is not kept.
	fcWriteFile(t, img, []byte("new overlay"))
	fail = true
	check("", false, 2)
	check("", false, 3)
	fail = false
	check("base.qcow2", true, 4)
	check("base.qcow2", true, 4)
}
