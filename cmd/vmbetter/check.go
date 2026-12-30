// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/sandia-minimega/minimega/v2/internal/nbd"
	"github.com/sandia-minimega/minimega/v2/internal/vmconfig"
)

// sizeForm matches a size that qemu-img accepts.
var sizeForm = regexp.MustCompile(`(?i)^\s*\+?(0x[\da-f]+|\d+(\.0*)?[bkmgtpe]?|(\d+\.\d*|\.\d+)[kmgtpe])$`)

// check looks for bad options, and for missing programs, files, and
// directories, before debootstrap runs for minutes.
func check(c vmconfig.Config) error {
	var errs []error

	for _, p := range neededPrograms(c) {
		if _, err := exec.LookPath(p); err != nil {
			errs = append(errs, err)
		}
	}

	var needed []string // a trailing "/." requires a directory
	if *f_stage2 != "" {
		needed = append(needed, *f_stage2+"/.")
	} else {
		for _, o := range c.Overlays {
			needed = append(needed, o+"/.")
		}
	}

	var target string // a directory that the build creates
	switch {
	case *f_stage1:
		target = stage1Name(c)
	case *f_disk:
		if !slices.Contains(diskFormats, *f_format) {
			errs = append(errs, fmt.Errorf("unknown disk format: %v", *f_format))
		}
		if !sizeForm.MatchString(*f_diskSize) {
			errs = append(errs, fmt.Errorf("invalid disk size: %q", *f_diskSize))
		}
		needed = append(needed, *f_mbr)
	case *f_iso:
		needed = append(needed, filepath.Join(*f_isolinux, "isolinux.bin"))
	case *f_rootfs:
		target = rootFSName(c)
	}

	output := *f_target
	if target != "" {
		output = filepath.Clean(target) // drop a trailing slash
	}
	needed = append(needed, filepath.Dir(output)+"/.")

	for _, path := range needed {
		if _, err := os.Stat(path); err != nil {
			errs = append(errs, err)
		}
	}
	if _, err := os.Lstat(target); err == nil {
		errs = append(errs, fmt.Errorf("%v already exists", target))
	}

	return errors.Join(errs...)
}

// neededPrograms returns the programs that the build of c runs.
func neededPrograms(c vmconfig.Config) []string {
	var programs []string

	if *f_stage2 == "" {
		programs = append(programs, "debootstrap")
		if *f_stage1 || len(c.Overlays) > 0 {
			programs = append(programs, "cp")
		}
	}

	if !*f_stage1 {
		if len(c.Postbuilds) > 0 {
			programs = append(programs, "mount", "chroot", "umount")
		}
		switch {
		case *f_disk:
			programs = append(programs, nbd.ExternalDependencies...)
			programs = append(programs, "qemu-img", "sfdisk", "mkfs.ext3", "mount", "cp", "extlinux", "umount", "dd")
		case *f_iso:
			programs = append(programs, "cp", "mksquashfs", "genisoimage")
		case *f_rootfs:
			programs = append(programs, "cp")
		default:
			programs = append(programs, "bash", "find", "cpio", "cat", "gzip", "cp")
		}
	}
	slices.Sort(programs)

	return slices.Compact(programs)
}

// stage1Name returns the name of the directory that -1 creates.
func stage1Name(c vmconfig.Config) string {
	return strings.Split(filepath.Base(c.Path), ".")[0] + "_stage1"
}

// rootFSName returns the name of the directory that -rootfs creates.
func rootFSName(c vmconfig.Config) string {
	if *f_target != "" {
		return *f_target
	}

	return strings.Split(filepath.Base(c.Path), ".")[0] + "_rootfs"
}
