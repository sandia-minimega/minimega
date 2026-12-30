// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/internal/nbd"
	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/internal/testenv"
)

// Bug: when a process of a postbuild command kept the bind mount of /dev busy,
// vmbetter removed its build directory through the mount, and so all of /dev.
//
// Bug: a mount that the host added below /dev during a postbuild command also
// appeared in the build directory, and vmbetter unmounted both. The test makes
// its mounts shared, as systemd does, or this cannot happen.
func TestMainBusyDev(t *testing.T) {
	testenv.RequirePrivileged(t, "cp", "ls", "mount", "sh", "sleep", "umount")

	tests := []struct {
		name   string
		chroot string
		stderr string
		want   string // in the list of /dev after vmbetter
	}{
		{"process", `cd "$1/dev" && { /bin/sleep 60 >/dev/null 2>&1 & echo $! > "$OLDPWD/pid"; }`, "/dev is still in use", "/dev:\nnull\nsentinel\n"},
		{"mount of the host", `/bin/mkdir /dev/new && mount -t tmpfs none /dev/new && : > /dev/new/f`, "", "/dev/new:\nf\n"},
	}

	path := os.Getenv("PATH")
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			fakePrograms(t, map[string]string{
				"debootstrap": `for d in proc dev tmp; do /bin/mkdir "$4/$d"; done`,
				"chroot":      tt.chroot,
			})
			t.Setenv("PATH", os.Getenv("PATH")+":"+path)
			writeFile(t, filepath.Join(dir, "vm.conf"), `postbuild = "true"`, 0o644)

			p := mainProcess(t, dir, "-rootfs", "vm.conf")
			p.Args = append([]string{"sh", "-c", `
				mount --make-rshared / && mount -t tmpfs none /dev || exit 99
				: > /dev/null; : > /dev/sentinel
				"$@"
				status=$?
				ls -R /dev > after
				[ ! -e pid ] || kill "$(cat pid)"
				exit $status`, "sh"}, p.Args...)
			p.Path = "/bin/sh"
			p.SysProcAttr = &syscall.SysProcAttr{Unshareflags: syscall.CLONE_NEWNS}
			p.end(t, 0, tt.stderr)

			if got := readFile(t, filepath.Join(dir, "after")); !strings.Contains(got, tt.want) {
				t.Errorf("/dev after vmbetter: %q, want %q", got, tt.want)
			}
			if got, err := os.ReadDir(filepath.Join(dir, "vm_rootfs", "dev")); len(got) != 0 || err != nil {
				t.Errorf("/dev of the image: %v, %v, want an empty folder", got, err)
			}
			if left, err := filepath.Glob(filepath.Join(dir, "vmbetter_build_*")); len(left) != 0 || err != nil {
				t.Errorf("the build directory is still there: %v, %v", left, err)
			}
		})
	}
}

// The two stages of the article newvm.md, with real mounts and programs: only
// debootstrap and chroot are fakes.
func TestMainStages(t *testing.T) {
	testenv.RequirePrivileged(t, append(initrdPrograms, "mount", "umount")...)

	dir := t.TempDir()
	path := os.Getenv("PATH")
	fakePrograms(t, map[string]string{
		"debootstrap": `for d in proc dev tmp boot; do /bin/mkdir "$4/$d"; done; echo kernel > "$4/boot/vmlinuz"`,
		// the postbuild sees /proc and /dev
		"chroot": `[ -e "$1/proc/self" ] && [ -c "$1/dev/null" ] && : > "$1/built"`,
	})
	t.Setenv("PATH", os.Getenv("PATH")+":"+path)
	writeFile(t, filepath.Join(dir, "vm.conf"), "overlay = \"ov\"\npostbuild = \"true\"", 0o644)
	writeFile(t, filepath.Join(dir, "ov", "etc", "f"), "", 0o644)

	stage := func(args ...string) {
		t.Helper()
		p := mainProcess(t, dir, args...)
		p.SysProcAttr = &syscall.SysProcAttr{Unshareflags: syscall.CLONE_NEWNS}
		p.end(t, 0, "")
		if left, err := filepath.Glob(filepath.Join(dir, "vmbetter_*")); len(left) != 0 || err != nil {
			t.Errorf("temporary files: %v, %v, want none", left, err)
		}
	}
	stage("-1", "vm.conf")
	writeFile(t, filepath.Join(dir, "vm_stage1", "foo"), "", 0o644)
	stage("-2", "vm_stage1", "vm.conf")

	want := []string{".", "boot", "boot/vmlinuz", "built", "dev", "etc", "etc/f", "foo", "proc", "tmp"}
	if diff := cmp.Diff(want, packed(t, filepath.Join(dir, "vm.initrd"))); diff != "" {
		t.Errorf("initrd (-want +got):\n%s", diff)
	}
	if got := readFile(t, filepath.Join(dir, "vm.kernel")); got != "kernel\n" {
		t.Errorf("kernel = %q, want %q", got, "kernel\n")
	}
}

// Bug: the kernel dropped the master boot record when qemu-nbd disconnected the
// device, because dd left it in the page cache. The disk image did not boot.
func TestExtlinuxMBR(t *testing.T) {
	testenv.RequirePrivileged(t, "dd", "lsmod", "modprobe", "qemu-img", "qemu-nbd")

	dir := t.TempDir()
	image, raw, mbr := filepath.Join(dir, "vm.qcow2"), filepath.Join(dir, "vm.raw"), filepath.Join(dir, "mbr.bin")
	code := bytes.Repeat([]byte("boot"), 110)
	writeFile(t, mbr, string(code), 0o644)
	if err := createDisk(image, "16M", "qcow2"); err != nil {
		t.Fatal(err)
	}

	if err := nbd.Modprobe(); err != nil {
		t.Fatal(err)
	}
	dev, err := nbd.ConnectImage(image)
	if err != nil {
		t.Fatal(err)
	}
	polltest.Until(t, dev+" has the size of the image", func() bool {
		size, err := os.ReadFile(filepath.Join("/sys/block", filepath.Base(dev), "size"))
		return err == nil && string(size) == "32768\n"
	})
	err = extlinuxMBR(dev, mbr)
	if e := nbd.DisconnectDevice(dev); err != nil || e != nil {
		t.Fatalf("extlinuxMBR = %v, DisconnectDevice = %v", err, e)
	}

	if out, err := exec.Command("qemu-img", "convert", "-O", "raw", image, raw).CombinedOutput(); err != nil {
		t.Fatalf("qemu-img convert: %v: %s", err, out)
	}
	if got := readFile(t, raw); !strings.HasPrefix(got, string(code)) {
		t.Errorf("the image starts with %q, want the master boot record", got[:16])
	}
}
