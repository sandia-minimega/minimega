// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/internal/vmconfig"
)

// setFlag gives a flag, or another variable, a value for the time of the test.
func setFlag[T any](t *testing.T, p *T, v T) {
	t.Helper()

	old := *p
	t.Cleanup(func() { *p = old })
	*p = v
}

// diskTest is a build directory, and an empty folder that is the current folder
// and the folder for temporary files.
type diskTest struct {
	build, dir string
	calls      func() []string
}

// newDiskTest makes a disk test whose programs and NBD functions are all
// fakes. fail is a shell pattern for the command lines that fail.
func newDiskTest(t *testing.T, fail string) *diskTest {
	t.Helper()

	d := &diskTest{build: t.TempDir(), dir: t.TempDir()}
	writeFile(t, filepath.Join(d.build, "boot", "vmlinuz-6.1"), "kernel", 0o644)
	writeFile(t, filepath.Join(d.build, "boot", "initrd.img-6.1"), "initrd", 0o644)
	t.Chdir(d.dir)
	t.Setenv("TMPDIR", d.dir)
	t.Setenv("FAIL", fail)

	scripts := map[string]string{
		"qemu-img": `: > "$4"`,
		"sfdisk":   `/bin/cat > partitions`,
		"cp":       `/bin/cp "$@"`,
		"umount":   `[ "$1" != -l ] || shift; /bin/mkdir disk && /bin/cp -r "$1/." disk && /usr/bin/find "$1" -mindepth 1 -delete`,
		// the image has its last name only when no device uses it
		"qemu-nbd":  `[ ! -e vm.qcow2 ]`,
		"mkfs.ext3": "", "mount": "", "extlinux": "", "dd": "", "modprobe": "",
	}
	for name, body := range scripts {
		scripts[name] = `case "${0##*/} $*" in $FAIL) echo "no luck" >&2; exit 3 ;; esac` + "\n" + body
	}
	d.calls = fakePrograms(t, scripts)

	fakeNBD(t)

	return d
}

// fakeNBD replaces the NBD functions, which look at the devices of the host, by
// ones that only run the programs modprobe and qemu-nbd.
func fakeNBD(t *testing.T) {
	t.Helper()

	setFlag(t, &kernelName, "")
	setFlag(t, &initrdName, "")
	setFlag(t, &nbdModprobe, func() error { return exec.Command("modprobe", "nbd").Run() })
	setFlag(t, &nbdConnect, func(_ context.Context, image string) (string, error) {
		return "DEV", exec.Command("qemu-nbd", "-c", image).Run()
	})
	setFlag(t, &nbdDisconnect, func(dev string) error { return exec.Command("qemu-nbd", "-d", dev).Run() })
}

// programs returns the command lines so far, with short names for the folders.
func (d *diskTest) programs(t *testing.T) []string {
	t.Helper()

	var lines []string
	for _, line := range d.calls() {
		line = strings.ReplaceAll(line, d.build, "BUILD")
		words := strings.Split(line, " ")
		for i, w := range words {
			if _, name, ok := strings.Cut(w, d.dir+"/vmbetter_mount_"); ok {
				_, below, _ := strings.Cut(name, "/")
				words[i] = filepath.Join("MNT", below)
			}
		}
		lines = append(lines, strings.ReplaceAll(strings.Join(words, " "), d.dir+"/", ""))
	}

	return lines
}

// files returns the names in the current folder.
func (d *diskTest) files(t *testing.T) []string {
	t.Helper()

	entries, err := os.ReadDir(d.dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}

	return names
}

func TestBuildDisk(t *testing.T) {
	d := newDiskTest(t, "")

	if err := BuildDisk(d.build, vmconfig.Config{Path: "configs/vm.conf"}); err != nil {
		t.Fatal(err)
	}

	want := []string{
		"modprobe nbd",
		"qemu-img create -f qcow2 vm.qcow2.tmp 1G",
		"qemu-nbd -c vm.qcow2.tmp",
		"sfdisk DEV",
		"mkfs.ext3 DEVp1",
		"mount DEVp1 MNT",
		"cp -a -v BUILD/. MNT",
		"extlinux --install MNT/boot",
		"umount MNT",
		"dd if=/usr/lib/syslinux/mbr/mbr.bin conv=notrunc bs=440 count=1 of=DEV",
		"qemu-nbd -d DEV",
	}
	if diff := cmp.Diff(want, d.programs(t)); diff != "" {
		t.Errorf("programs (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff([]string{"disk", "partitions", "vm.qcow2"}, d.files(t)); diff != "" {
		t.Errorf("files (-want +got):\n%s", diff)
	}
	if got := readFile(t, "partitions"); got != ",,,*\n" {
		t.Errorf("input of sfdisk = %q, want one partition that can boot", got)
	}
	const config = "DEFAULT minimegalinux\nLABEL minimegalinux\nSAY booting minimegalinux\n" +
		"LINUX /boot/vmlinuz-6.1\nAPPEND root=/dev/sda1\nINITRD /boot/initrd.img-6.1"
	if diff := cmp.Diff(config, readFile(t, "disk/boot/extlinux.conf")); diff != "" {
		t.Errorf("extlinux.conf (-want +got):\n%s", diff)
	}
}

// Bug: vmbetter left the mount folder, disconnected a device that was still
// mounted, and ignored a failed disconnect.
func TestBuildDiskCleanup(t *testing.T) {
	tests := []struct {
		fail string
		want []string // the programs from the one that fails
	}{
		{"modprobe *", []string{"modprobe nbd"}},
		{"qemu-img *", []string{"qemu-img create -f qcow2 vm.qcow2.tmp 1G"}},
		{"qemu-nbd -c *", []string{"qemu-nbd -c vm.qcow2.tmp"}},
		{"sfdisk *", []string{"sfdisk DEV", "qemu-nbd -d DEV"}},
		{"mkfs.ext3 *", []string{"mkfs.ext3 DEVp1", "qemu-nbd -d DEV"}},
		{"mount *", []string{"mount DEVp1 MNT", "qemu-nbd -d DEV"}},
		{"cp *", []string{"cp -a -v BUILD/. MNT", "umount MNT", "qemu-nbd -d DEV"}},
		{"extlinux *", []string{"extlinux --install MNT/boot", "umount MNT", "qemu-nbd -d DEV"}},
		{"umount [!-]*", []string{"umount MNT", "umount -l MNT", "qemu-nbd -d DEV"}},
		{"dd *", []string{"dd if=/usr/lib/syslinux/mbr/mbr.bin conv=notrunc bs=440 count=1 of=DEV", "qemu-nbd -d DEV"}},
		{"qemu-nbd -d *", []string{"qemu-nbd -d DEV"}},
	}

	for _, tt := range tests {
		t.Run(tt.fail, func(t *testing.T) {
			d := newDiskTest(t, tt.fail)

			if err := BuildDisk(d.build, vmconfig.Config{Path: "vm.conf"}); err == nil {
				t.Error("no error")
			}

			got := d.programs(t)
			if diff := cmp.Diff(tt.want, got[max(0, len(got)-len(tt.want)):]); diff != "" {
				t.Errorf("last programs (-want +got):\n%s", diff)
			}
			for _, name := range d.files(t) {
				if name != "disk" && name != "partitions" {
					t.Errorf("%v is still there", name)
				}
			}
		})
	}
}

// Bug: after a signal, vmbetter still waited for a free NBD device, and then
// connected the image.
func TestBuildDiskSignal(t *testing.T) {
	d := newDiskTest(t, "")
	stop := endingContext(t)
	setFlag(t, &nbdConnect, func(ctx context.Context, _ string) (string, error) {
		stop()
		return "", ctx.Err()
	})

	if err := BuildDisk(d.build, vmconfig.Config{Path: "vm.conf"}); !errors.Is(err, context.Canceled) {
		t.Errorf("error %v, want %v", err, context.Canceled)
	}
	if diff := cmp.Diff([]string{"modprobe nbd", "qemu-img create -f qcow2 vm.qcow2.tmp 1G"}, d.programs(t)); diff != "" {
		t.Errorf("programs (-want +got):\n%s", diff)
	}
	if got := d.files(t); len(got) != 0 {
		t.Errorf("files %q, want none", got)
	}
}

// Bug: vmbetter panicked when it could not read a folder in /boot.
func TestExtlinuxBootFiles(t *testing.T) {
	tests := []struct {
		name  string
		files []string
		want  string
	}{
		{"no folder", nil, "no such file or directory"},
		{"no kernel", []string{"boot/initrd.img-6.1"}, "could not find kernel name"},
		{"no initrd", []string{"boot/vmlinuz-6.1"}, "could not find initrd name"},
		{"kernel and initrd", []string{"boot/vmlinuz-6.1", "boot/initrd.img-6.1"}, ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			newDiskTest(t, "")
			dir := t.TempDir()
			for _, name := range tt.files {
				writeFile(t, filepath.Join(dir, name), "", 0o644)
			}

			var got string
			if err := extlinux(dir); err != nil {
				got = err.Error()
			}
			if !strings.Contains(got, tt.want) || tt.want == "" && got != "" {
				t.Errorf("error %q, want %q", got, tt.want)
			}
		})
	}
}
