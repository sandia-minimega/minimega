// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/internal/nbd"
	"github.com/sandia-minimega/minimega/v2/internal/vmconfig"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// buildPrograms are fakes of all programs of a build. The build directory of
// debootstrap is a copy of the folder stage1.
var buildPrograms = map[string]string{
	"debootstrap": `/bin/cp -r stage1/. "$4"`,
	"cp":          `exec /bin/cp "$@"`,
	"bash":        `exec /bin/bash "$@"`,
	"find":        `exec /usr/bin/find "$@"`,
	"cpio":        `exec /bin/cat`,
	"gzip":        `exec /bin/cat`,
	"cat":         `exec /bin/cat`,
	"qemu-img":    `: > "$4"`,
	"sfdisk":      `exec /bin/cat`,
	"chroot":      "", "dd": "", "extlinux": "", "genisoimage": "", "lsmod": "", "mkfs.ext3": "",
	"mksquashfs": "", "modprobe": "", "mount": "", "qemu-nbd": "",
	"umount": `case "$1" in *vmbetter_mount_*) /usr/bin/find "$1" -mindepth 1 -delete ;; esac`,
}

// newBuildTest changes to a new directory with all files of a build, and
// returns the directory for temporary files.
func newBuildTest(t *testing.T) string {
	t.Helper()

	t.Chdir(t.TempDir())
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	for name, text := range map[string]string{
		"vm.conf":               "packages = \"vim\"\noverlay = \"ov\"\npostbuild = \"true\"",
		"small.conf":            `packages = "vim"`,
		"ov/etc/f":              "overlay",
		"stage1/boot/vmlinuz":   "kernel",
		"stage1/boot/initrd":    "initrd",
		"stage1/tmp/f":          "",
		"mbr.bin":               "",
		"isolinux/isolinux.bin": "",
	} {
		writeFile(t, name, text, 0o644)
	}
	setOptions(t, map[string]string{"mbr": "mbr.bin", "isolinux": "isolinux"})
	fakeMounts(t)
	fakeNBD(t)

	return tmp
}

// setOptions sets options of vmbetter for the time of the test.
func setOptions(t *testing.T, options map[string]string) {
	t.Helper()

	for name, value := range options {
		v := flag.Lookup(name).Value
		old := v.String()
		t.Cleanup(func() { v.Set(old) })
		if err := v.Set(value); err != nil {
			t.Fatal(err)
		}
	}
}

// The programs that vmbetter looks for before a build are the ones that the
// build runs.
func TestRunPrograms(t *testing.T) {
	tests := []map[string]string{
		{},
		{"disk": "true"},
		{"iso": "true"},
		{"rootfs": "true"},
		{"1": "true"},
		{"1": "true", "disk": "true"},
		{"2": "stage1"},
		{"2": "stage1", "disk": "true"},
		{"O": "isolinux/vm"},
		{"rootfs": "true", "O": "new/"},
	}

	for _, options := range tests {
		for _, config := range []string{"vm.conf", "small.conf"} {
			t.Run(fmt.Sprint(config, options), func(t *testing.T) {
				tmp := newBuildTest(t)
				calls := fakePrograms(t, buildPrograms)
				setOptions(t, options)

				if err := run(config); err != nil {
					t.Fatal(err)
				}

				var got []string
				for _, line := range calls() {
					got = append(got, strings.Fields(line)[0])
				}
				if options["disk"] != "" && options["1"] == "" {
					got = append(got, nbd.ExternalDependencies...)
				}
				slices.Sort(got)
				c, err := vmconfig.ReadConfig(config)
				if err != nil {
					t.Fatal(err)
				}
				if diff := cmp.Diff(slices.Compact(got), neededPrograms(c)); diff != "" {
					t.Errorf("programs (-of the build +that vmbetter looks for):\n%s", diff)
				}
				if got, err := os.ReadDir(tmp); len(got) != 0 || err != nil {
					t.Errorf("temporary files after the build: %v, %v, want none", got, err)
				}
			})
		}
	}
}

// Bug: vmbetter ran debootstrap before it found an error in its options.
func TestRunChecks(t *testing.T) {
	tests := []struct {
		name    string
		options map[string]string
		remove  string // a file, or a program
		want    string
	}{
		{"-1 and -2", map[string]string{"1": "true", "2": "stage1"}, "", "-1 cannot be used with -2"},
		// Bug: vmbetter made only the first one of them, with no error.
		{"-disk and -iso", map[string]string{"disk": "true", "iso": "true"}, "", "use only one of -disk, -iso, and -rootfs"},
		{"-disk and -rootfs", map[string]string{"disk": "true", "rootfs": "true"}, "", "use only one of -disk, -iso, and -rootfs"},
		{"-iso and -rootfs", map[string]string{"iso": "true", "rootfs": "true", "1": "true"}, "", "use only one of -disk, -iso, and -rootfs"},
		{"no folder of -2", map[string]string{"2": "none"}, "", "stat none/.: no such file or directory"},
		{"file for -2", map[string]string{"2": "vm.conf"}, "", "stat vm.conf/.: not a directory"},
		{"format", map[string]string{"disk": "true", "format": "vdi"}, "", "unknown disk format: vdi"},
		{"size", map[string]string{"disk": "true", "size": "abc"}, "", `invalid disk size: "abc"`},
		{"no MBR", map[string]string{"disk": "true"}, "mbr.bin", "stat mbr.bin: no such file or directory"},
		{"no isolinux", map[string]string{"iso": "true"}, "isolinux/isolinux.bin", "stat isolinux/isolinux.bin: no such file or directory"},
		{"no overlay", nil, "ov", "stat ov/.: no such file or directory"},
		{"no config", nil, "vm.conf", "open vm.conf: no such file or directory"},
		{"stage 1 folder", map[string]string{"1": "true"}, "", "vm_stage1 already exists"},
		{"rootfs folder", map[string]string{"rootfs": "true"}, "", "vm_rootfs already exists"},
		{"folder of -O", map[string]string{"rootfs": "true", "O": "ov"}, "", "ov already exists"},
		{"link for -O", map[string]string{"rootfs": "true", "O": "link"}, "", "link already exists"},
		{"initrd in no folder", map[string]string{"O": "none/vm"}, "", "stat none/.: no such file or directory"},
		{"initrd in no folder with a slash", map[string]string{"O": "none/"}, "", "stat none/.: no such file or directory"},
		{"disk in no folder", map[string]string{"disk": "true", "O": "none/vm"}, "", "stat none/.: no such file or directory"},
		{"ISO in no folder", map[string]string{"iso": "true", "O": "none/vm"}, "", "stat none/.: no such file or directory"},
		{"rootfs in no folder", map[string]string{"rootfs": "true", "O": "none/vm"}, "", "stat none/.: no such file or directory"},
		{"no debootstrap", nil, "debootstrap", `exec: "debootstrap": executable file not found in $PATH`},
		{"no cpio", map[string]string{"2": "stage1"}, "cpio", `exec: "cpio": executable file not found in $PATH`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmp := newBuildTest(t)
			writeFile(t, "vm_stage1/f", "", 0o644)
			writeFile(t, "vm_rootfs/f", "", 0o644)
			linkFile(t, "to_no_file", "link")
			calls := fakePrograms(t, buildPrograms)
			if _, ok := buildPrograms[tt.remove]; ok {
				tt.remove = filepath.Join(os.Getenv("PATH"), tt.remove)
			}
			if tt.remove != "" {
				if err := os.RemoveAll(tt.remove); err != nil {
					t.Fatal(err)
				}
			}
			setOptions(t, tt.options)

			if err := run("vm.conf"); err == nil || err.Error() != tt.want {
				t.Errorf("error %v, want %q", err, tt.want)
			}
			if got := calls(); len(got) != 0 {
				t.Errorf("vmbetter ran %q", got)
			}
			if got, err := os.ReadDir(tmp); len(got) != 0 || err != nil {
				t.Errorf("temporary files: %v, %v, want none", got, err)
			}
		})
	}
}

// Bug: each build logged an error for each program that it does not use.
func TestExternalCheck(t *testing.T) {
	fakePrograms(t, map[string]string{"cp": ""})
	logged := captureLog(t, log.INFO)

	externalCheck()

	got := logged()
	slices.Sort(got)
	if len(got) != len(externalProcesses) {
		t.Errorf("%d lines, want %d: %q", len(got), len(externalProcesses), got)
	}
	for _, line := range got {
		if !strings.HasPrefix(line, "INFO external.go:") {
			t.Errorf("line %q, want the level INFO", line)
		}
	}
}

// check lets each size pass that qemu-img accepts. The two lists are the answers
// of qemu-img 8.2.
func TestSizeForm(t *testing.T) {
	for _, size := range []string{"1G", "1024M", "1024", "0", "1b", "1k", "1T", "1p", "1.5G", "1.G", ".5G", " 1G", "+1G", "1.0", "0x100000", "+0x10"} {
		if !sizeForm.MatchString(size) {
			t.Errorf("check refuses the size %q", size)
		}
	}
	for _, size := range []string{"", "abc", "G", ".G", "1GB", "1GiB", "1G ", "1 G", "1e3", "1,5G", "0x10M", "-1", "1.5", "1.5b"} {
		if sizeForm.MatchString(size) {
			t.Errorf("check accepts the size %q", size)
		}
	}
}
