// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func setFCJailGlobals(t *testing.T, dir string) {
	t.Helper()

	oldDir, oldBase := *f_firecrackerDir, *f_firecrackerUIDBase
	oldInstance, oldVersion := fcInstance, hostCgroupVersion
	oldRoot, oldMounts, oldChown := fcCgroupRoot, fcMountinfoPath, fcChown
	oldCgroupBase, oldDelegated := fcCgroupBase, fcCgroupDelegated
	oldMount, oldUnmount, oldRmdir := fcMount, fcUnmount, fcRmdir
	t.Cleanup(func() {
		*f_firecrackerDir, *f_firecrackerUIDBase = oldDir, oldBase
		fcInstance, hostCgroupVersion = oldInstance, oldVersion
		fcCgroupRoot, fcMountinfoPath, fcChown = oldRoot, oldMounts, oldChown
		fcCgroupBase, fcCgroupDelegated = oldCgroupBase, oldDelegated
		fcMount, fcUnmount, fcRmdir = oldMount, oldUnmount, oldRmdir
	})

	*f_firecrackerDir = dir
	*f_firecrackerUIDBase = 200000
	fcInstance = "a1b2c3"
}

// setFCCgroupRoot makes dir the cgroup root, and the base of the parent cgroup.
func setFCCgroupRoot(dir string) {
	fcCgroupRoot, fcCgroupBase, fcCgroupDelegated = dir, dir, false
}

// resetFCCgroupDone makes the next launch set up the parent cgroup.
func resetFCCgroupDone(t *testing.T) {
	t.Helper()

	reset := func() {
		containerInitLock.Lock()
		defer containerInitLock.Unlock()
		fcCgroupDone = false
	}
	reset()
	t.Cleanup(reset)
}

func TestFCJailerArgs(t *testing.T) {
	setFCJailGlobals(t, t.TempDir())

	j := fcJail{Base: "/fc/jail", ExecName: "firecracker", ID: "vm7", UID: 200007, GID: 200007}

	want := func(cgroup, version string, extra ...string) []string {
		args := []string{
			"--id", "vm7",
			"--exec-file", "/usr/bin/firecracker",
			"--uid", "200007",
			"--gid", "200007",
			"--cgroup-version", version,
			"--parent-cgroup", "minimega-fc-a1b2c3",
			"--cgroup", cgroup,
			"--chroot-base-dir", "/fc/jail",
			"--netns", "/proc/42/fd/7",
			"--",
			"--api-sock", "/api.sock",
		}
		return append(args, extra...)
	}

	for _, tc := range []struct {
		name    string
		version int
		pci     bool
		want    []string
	}{
		{"v2", 2, false, want("cpu.weight=100", "2")},
		{"v1", 1, false, want("cpu.shares=1024", "1")},
		{"v2 pci", 2, true, want("cpu.weight=100", "2", "--enable-pci")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := fcJailerArgs(j, "/usr/bin/firecracker", "/proc/42/fd/7", tc.version, tc.pci)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("fcJailerArgs() =\n%q\nwant\n%q", got, tc.want)
			}
		})
	}
}

func TestNewFCJail(t *testing.T) {
	dir := t.TempDir()
	setFCJailGlobals(t, dir)

	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(bin, "firecracker-v1.17.0-x86_64")
	if err := os.WriteFile(target, nil, 0755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(bin, "firecracker")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}

	j := newFCJail(7, link)

	base := filepath.Join(fcResolve(dir), "jail")
	root := filepath.Join(base, "firecracker-v1.17.0-x86_64", "vm7", "root")
	want := fcJail{
		Base:     base,
		ExecName: "firecracker-v1.17.0-x86_64",
		ID:       "vm7",
		Root:     root,
		UID:      200007,
		GID:      200007,
	}
	if j.mounts == nil || len(*j.mounts) != 0 {
		t.Fatalf("newFCJail() mount record = %v, want an empty record", j.mounts)
	}
	want.mounts = j.mounts
	if j != want {
		t.Fatalf("newFCJail() = %+v, want %+v", j, want)
	}

	for _, tc := range [][2]string{
		{"/api.sock", filepath.Join(root, "api.sock")},
		{"rootfs.raw", filepath.Join(root, "rootfs.raw")},
		{"out/mem", filepath.Join(root, "out", "mem")},
		{"../../etc/passwd", filepath.Join(root, "etc", "passwd")},
		{"/out/../../v.sock", filepath.Join(root, "v.sock")},
	} {
		if got := j.HostPath(tc[0]); got != tc[1] {
			t.Errorf("HostPath(%q) = %q, want %q", tc[0], got, tc[1])
		}
	}
}

func TestFCCheckSocketPath(t *testing.T) {
	ok := "/" + strings.Repeat("a", 106)
	if len(ok) != 107 {
		t.Fatalf("bad fixture length %d", len(ok))
	}
	if err := fcCheckSocketPath(ok); err != nil {
		t.Errorf("107-byte path: %v", err)
	}

	long := ok + "b"
	err := fcCheckSocketPath(long)
	if err == nil {
		t.Fatal("108-byte path: no error")
	}
	if !strings.Contains(err.Error(), long) || !strings.Contains(err.Error(), "-firecracker-dir") {
		t.Errorf("108-byte path: error %q does not name the path and -firecracker-dir", err)
	}
}

func TestFCMountsUnder(t *testing.T) {
	mountinfo := strings.Join([]string{
		`22 1 8:1 / / rw,relatime shared:1 - ext4 /dev/sda1 rw`,
		`30 22 8:1 /img/base.raw /fc/jail/firecracker/vm3/root/rootfs.raw rw,relatime shared:1 - ext4 /dev/sda1 rw`,
		`31 22 8:1 /img/a /fc/jail/firecracker/vm3/root/out/a\040b rw,relatime shared:1 - ext4 /dev/sda1 rw`,
		`32 22 8:1 /img/c /fc/jail/firecracker/vm30/root/rootfs.raw rw,relatime shared:1 - ext4 /dev/sda1 rw`,
		`33 22 0:40 / /fc/jail/firecracker/vm3 rw,relatime shared:2 - tmpfs tmpfs rw`,
		`34 22 8:1 /img/d /fc/jail/firecracker/vm4/root/rootfs.raw rw,relatime shared:1 - ext4 /dev/sda1 rw`,
		``,
	}, "\n")

	got := fcMountsUnder(mountinfo, "/fc/jail/firecracker/vm3/")
	want := []string{
		"/fc/jail/firecracker/vm3/root/out/a b",
		"/fc/jail/firecracker/vm3/root/rootfs.raw",
		"/fc/jail/firecracker/vm3",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("fcMountsUnder() = %q, want %q", got, want)
	}

	if got := fcUnescapeMount(`a\134b\011c\0`); got != "a\\b\tc\\0" {
		t.Errorf("fcUnescapeMount() = %q", got)
	}
}

func TestFCJailPrepareLinkDestroy(t *testing.T) {
	dir := t.TempDir()
	setFCJailGlobals(t, dir)

	mounts := filepath.Join(dir, "mountinfo")
	if err := os.WriteFile(mounts, []byte("22 1 8:1 / / rw - ext4 /dev/sda1 rw\n"), 0644); err != nil {
		t.Fatal(err)
	}
	fcMountinfoPath = mounts

	type chown struct {
		path     string
		uid, gid int
	}
	var chowns []chown
	fcChown = func(path string, uid, gid int) error {
		chowns = append(chowns, chown{path, uid, gid})
		return nil
	}

	for _, version := range []int{1, 2} {
		chowns = nil
		hostCgroupVersion = version
		setFCCgroupRoot(filepath.Join(dir, "cgroup", strconv.Itoa(version)))

		bin := filepath.Join(dir, "firecracker")
		if err := os.WriteFile(bin, nil, 0755); err != nil {
			t.Fatal(err)
		}
		j := newFCJail(3, bin)

		var cgroups []string
		if version == 2 {
			cgroups = []string{filepath.Join(fcCgroupRoot, fcParentCgroup(), "vm3")}
		} else {
			cgroups = []string{
				filepath.Join(fcCgroupRoot, "cpu,cpuacct", fcParentCgroup(), "vm3"),
				filepath.Join(fcCgroupRoot, "memory", fcParentCgroup(), "vm3"),
			}
			if err := os.MkdirAll(filepath.Join(fcCgroupRoot, "pids"), 0755); err != nil {
				t.Fatal(err)
			}
		}
		for _, cg := range cgroups {
			if err := os.MkdirAll(cg, 0755); err != nil {
				t.Fatal(err)
			}
		}

		// leftovers from an earlier launch
		if err := os.MkdirAll(filepath.Join(j.Root, "dev", "net"), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(j.HostPath("api.sock"), nil, 0600); err != nil {
			t.Fatal(err)
		}

		if err := j.Prepare(); err != nil {
			t.Fatalf("v%d Prepare: %v", version, err)
		}

		if _, err := os.Stat(j.HostPath("api.sock")); !os.IsNotExist(err) {
			t.Errorf("v%d Prepare left api.sock: %v", version, err)
		}
		if _, err := os.Stat(j.HostPath("dev")); !os.IsNotExist(err) {
			t.Errorf("v%d Prepare left dev: %v", version, err)
		}
		for _, cg := range cgroups {
			if _, err := os.Stat(cg); !os.IsNotExist(err) {
				t.Errorf("v%d Prepare left cgroup %v: %v", version, cg, err)
			}
		}
		for _, d := range []string{j.Root, j.HostPath("out")} {
			fi, err := os.Stat(d)
			if err != nil {
				t.Fatalf("v%d: %v", version, err)
			}
			if !fi.IsDir() || fi.Mode().Perm() != 0700 {
				t.Errorf("v%d: %v mode %v, want 0700 directory", version, d, fi.Mode())
			}
		}
		wantChowns := []chown{{j.Root, 200003, 200003}, {j.HostPath("out"), 200003, 200003}}
		if !reflect.DeepEqual(chowns, wantChowns) {
			t.Errorf("v%d chowns = %v, want %v", version, chowns, wantChowns)
		}

		src := filepath.Join(dir, "disk.raw")
		if err := os.WriteFile(src, []byte("disk"), 0600); err != nil {
			t.Fatal(err)
		}

		for i := 0; i < 2; i++ {
			method, err := j.Link(src, "/rootfs.raw")
			if err != nil {
				t.Fatalf("v%d Link %d: %v", version, i, err)
			}
			if method != "hard link" {
				t.Errorf("v%d Link %d method = %q, want hard link", version, i, method)
			}
		}

		a, err := os.Stat(src)
		if err != nil {
			t.Fatal(err)
		}
		b, err := os.Stat(j.HostPath("rootfs.raw"))
		if err != nil {
			t.Fatal(err)
		}
		if !os.SameFile(a, b) {
			t.Errorf("v%d rootfs.raw is not a hard link to %v", version, src)
		}

		chowns = nil
		if _, err := j.Link(src, "boot/vmlinux"); err != nil {
			t.Fatalf("v%d Link boot/vmlinux: %v", version, err)
		}
		if want := []chown{{j.HostPath("boot"), 200003, 200003}}; !reflect.DeepEqual(chowns, want) {
			t.Errorf("v%d nested Link chowns = %v, want %v", version, chowns, want)
		}

		if err := j.Destroy(); err != nil {
			t.Fatalf("v%d Destroy: %v", version, err)
		}
		if _, err := os.Stat(j.Dir()); !os.IsNotExist(err) {
			t.Errorf("v%d Destroy left %v: %v", version, j.Dir(), err)
		}
		if _, err := os.Stat(src); err != nil {
			t.Errorf("v%d Destroy removed the source: %v", version, err)
		}

		if err := j.Destroy(); err != nil {
			t.Errorf("v%d second Destroy: %v", version, err)
		}
	}
}

// A VMM with the shared group of a snapshot gets jail objects that only its
// uid can use.
func TestFCJailSharedGID(t *testing.T) {
	dir := t.TempDir()
	setFCJailGlobals(t, dir)

	fcMountinfoPath = filepath.Join(dir, "mountinfo")
	if err := os.WriteFile(fcMountinfoPath, nil, 0644); err != nil {
		t.Fatal(err)
	}
	hostCgroupVersion = 2
	setFCCgroupRoot(filepath.Join(dir, "cgroup"))

	type chown struct {
		path     string
		uid, gid int
	}
	var chowns []chown
	fcChown = func(path string, uid, gid int) error {
		chowns = append(chowns, chown{path, uid, gid})
		return nil
	}

	bin := filepath.Join(dir, "firecracker")
	if err := os.WriteFile(bin, nil, 0755); err != nil {
		t.Fatal(err)
	}
	j := newFCJail(3, bin)
	j.GID = 199999

	if err := j.Prepare(); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(dir, "disk.raw")
	if err := os.WriteFile(src, []byte("disk"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := j.Link(src, "boot/vmlinux"); err != nil {
		t.Fatal(err)
	}

	want := []chown{{j.Root, 200003, 200003}, {j.HostPath("out"), 200003, 200003}, {j.HostPath("boot"), 200003, 200003}}
	if !reflect.DeepEqual(chowns, want) {
		t.Errorf("chowns = %v, want %v", chowns, want)
	}
	for _, d := range []string{j.Root, j.HostPath("out"), j.HostPath("boot")} {
		fi, err := os.Stat(d)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0700 {
			t.Errorf("%v mode = %v, want 0700", d, fi.Mode().Perm())
		}
	}

	args := fcJailerArgs(j, bin, "/proc/42/fd/7", 2, false)
	if fcArg(args, "--uid") != "200003" || fcArg(args, "--gid") != "199999" {
		t.Errorf("jailer args = %q, want --uid 200003 --gid 199999", args)
	}

	if err := j.Destroy(); err != nil {
		t.Fatal(err)
	}
}

func TestFCJailLinkEXDEV(t *testing.T) {
	dir := t.TempDir()
	setFCJailGlobals(t, dir)

	oldLink, oldMount := fcHardLink, fcBindMount
	t.Cleanup(func() { fcHardLink, fcBindMount = oldLink, oldMount })

	fcMountinfoPath = filepath.Join(dir, "mountinfo")
	if err := os.WriteFile(fcMountinfoPath, []byte("22 1 8:1 / / rw - ext4 /dev/sda1 rw\n"), 0644); err != nil {
		t.Fatal(err)
	}
	fcChown = func(string, int, int) error { return nil }
	hostCgroupVersion = 2
	setFCCgroupRoot(filepath.Join(dir, "cgroup"))

	j := newFCJail(3, filepath.Join(dir, "firecracker"))
	if err := j.Prepare(); err != nil {
		t.Fatal(err)
	}

	src := filepath.Join(dir, "disk.raw")
	if err := os.WriteFile(src, []byte("disk"), 0600); err != nil {
		t.Fatal(err)
	}
	dst := j.HostPath("rootfs.raw")

	var mounts [][2]string
	fcBindMount = func(s, d string) error {
		mounts = append(mounts, [2]string{s, d})
		return nil
	}

	fcHardLink = func(oldname, newname string) error {
		return &os.LinkError{Op: "link", Old: oldname, New: newname, Err: unix.EXDEV}
	}
	method, err := j.Link(src, "/rootfs.raw")
	if err != nil {
		t.Fatalf("Link with EXDEV: %v", err)
	}
	if method != "bind mount" {
		t.Errorf("Link with EXDEV method = %q, want bind mount", method)
	}
	if want := [][2]string{{src, dst}}; !reflect.DeepEqual(mounts, want) {
		t.Errorf("bind mounts = %v, want %v", mounts, want)
	}
	if fi, err := os.Stat(dst); err != nil || !fi.Mode().IsRegular() {
		t.Errorf("bind mount target %v: %v", dst, err)
	}

	mounts = nil
	fcHardLink = func(oldname, newname string) error {
		return &os.LinkError{Op: "link", Old: oldname, New: newname, Err: unix.EPERM}
	}
	if _, err := j.Link(src, "/rootfs.raw"); err == nil || !strings.Contains(err.Error(), "hard link") {
		t.Errorf("Link with EPERM = %v, want a hard link error", err)
	}
	if len(mounts) != 0 {
		t.Errorf("Link with EPERM made bind mounts %v", mounts)
	}
}

func TestFCJailTrackedMounts(t *testing.T) {
	dir := t.TempDir()
	setFCJailGlobals(t, dir)

	// A read of the mount table fails.
	fcMountinfoPath = filepath.Join(dir, "no-mountinfo")
	fcChown = func(string, int, int) error { return nil }
	hostCgroupVersion = 2
	setFCCgroupRoot(filepath.Join(dir, "cgroup"))

	var mounted, unmounted []string
	fcMount = func(src, dst, fstype string, flags uintptr, data string) error {
		mounted = append(mounted, dst)
		return nil
	}
	fcUnmount = func(target string, flags int) error {
		unmounted = append(unmounted, target)
		return nil
	}

	bin := filepath.Join(dir, "firecracker")
	if err := os.WriteFile(bin, nil, 0755); err != nil {
		t.Fatal(err)
	}
	j := newFCJail(3, bin)

	if err := j.Prepare(); err != nil {
		t.Fatalf("Prepare of a new jail: %v", err)
	}

	// /dev/null is on another filesystem, so Link bind mounts it.
	for _, name := range []string{"/a", "sub/b", "/c"} {
		method, err := j.Link(os.DevNull, name)
		if err != nil {
			t.Fatalf("Link %v: %v", name, err)
		}
		if method != "bind mount" {
			t.Skipf("Link %v used %v: %v and the jail are on one filesystem", name, method, os.DevNull)
		}
	}
	want := []string{j.HostPath("a"), j.HostPath("sub/b"), j.HostPath("c")}
	if !reflect.DeepEqual(mounted, want) {
		t.Errorf("mounts = %q, want %q", mounted, want)
	}

	// A copy of the jail shares the record.
	k := j
	if err := k.Destroy(); err != nil {
		t.Fatalf("Destroy: %v", err)
	}
	if want := []string{j.HostPath("sub/b"), j.HostPath("c"), j.HostPath("a")}; !reflect.DeepEqual(unmounted, want) {
		t.Errorf("unmounts = %q, want %q", unmounted, want)
	}
	if _, err := os.Stat(j.Dir()); !os.IsNotExist(err) {
		t.Errorf("Destroy left %v: %v", j.Dir(), err)
	}

	unmounted = nil
	if err := j.Destroy(); err != nil || len(unmounted) != 0 {
		t.Errorf("second Destroy = %v, unmounts %q", err, unmounted)
	}

	// A jail without a record, or a jail directory that is left, needs the
	// mount table.
	untracked := j
	untracked.mounts = nil
	if err := untracked.Destroy(); err == nil || !strings.Contains(err.Error(), "read mounts") {
		t.Errorf("Destroy without a record = %v, want a mount table read error", err)
	}
	if err := os.MkdirAll(j.Root, 0700); err != nil {
		t.Fatal(err)
	}
	if err := j.Prepare(); err == nil || !strings.Contains(err.Error(), "read mounts") {
		t.Errorf("Prepare over a left jail = %v, want a mount table read error", err)
	}
}

func TestFCDeepestFirst(t *testing.T) {
	got := fcDeepestFirst([]string{"/j/a", "/j/x/b", "/j/a", "/j/c"})
	if want := []string{"/j/x/b", "/j/c", "/j/a", "/j/a"}; !reflect.DeepEqual(got, want) {
		t.Errorf("fcDeepestFirst() = %q, want %q", got, want)
	}
}

func TestFCSetupParentCgroup(t *testing.T) {
	root := t.TempDir()
	parent := "minimega-fc-a1b2c3"

	if err := fcSetupParentCgroup(root, parent, 1); err != nil {
		t.Fatalf("v1: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, parent)); !os.IsNotExist(err) {
		t.Errorf("v1 created the parent cgroup: %v", err)
	}

	rootCtl := filepath.Join(root, "cgroup.subtree_control")
	if err := os.WriteFile(rootCtl, []byte("memory io\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := fcSetupParentCgroup(root, parent, 2); err == nil {
		t.Error("v2 without the parent's cgroup.subtree_control: no error")
	}

	parentCtl := filepath.Join(root, parent, "cgroup.subtree_control")
	if err := os.WriteFile(rootCtl, []byte("memory io\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(parentCtl, nil, 0644); err != nil {
		t.Fatal(err)
	}
	if err := fcSetupParentCgroup(root, parent, 2); err != nil {
		t.Fatalf("v2: %v", err)
	}
	for _, p := range []string{rootCtl, parentCtl} {
		if data, _ := os.ReadFile(p); string(data) != "+cpu" {
			t.Errorf("%v = %q, want +cpu", p, data)
		}
	}

	for _, p := range []string{rootCtl, parentCtl} {
		if err := os.WriteFile(p, []byte("cpu memory\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if err := fcSetupParentCgroup(root, parent, 2); err != nil {
		t.Fatalf("v2 enabled: %v", err)
	}
	for _, p := range []string{rootCtl, parentCtl} {
		if data, _ := os.ReadFile(p); string(data) != "cpu memory\n" {
			t.Errorf("%v = %q, want it unchanged", p, data)
		}
	}
}

// TestFCSetupParentCgroupNested checks that a parent cgroup below the cgroup root
// gets the cpu controller, which each cgroup above it must enable.
func TestFCSetupParentCgroupNested(t *testing.T) {
	root := t.TempDir()
	parent := "docker/c1/minimega-fc-a1b2c3"

	dirs := []string{"", "docker", "docker/c1", parent}
	for _, d := range dirs {
		fakeCgroup(t, filepath.Join(root, d), "cgroup.subtree_control", "")
	}
	if err := fcSetupParentCgroup(root, parent, 2); err != nil {
		t.Fatal(err)
	}
	for _, d := range dirs {
		if data, _ := os.ReadFile(filepath.Join(root, d, "cgroup.subtree_control")); string(data) != "+cpu" {
			t.Errorf("cgroup.subtree_control in %q = %q, want +cpu", d, data)
		}
	}
}

func TestFCEnsureParentCgroupRetry(t *testing.T) {
	setFCJailGlobals(t, t.TempDir())
	resetFCCgroupDone(t)

	setFCCgroupRoot(t.TempDir())
	hostCgroupVersion = 2

	if err := fcEnsureParentCgroup(); err == nil {
		t.Fatal("no cgroup.subtree_control: no error")
	}

	rootCtl := filepath.Join(fcCgroupRoot, "cgroup.subtree_control")
	parentCtl := filepath.Join(fcCgroupRoot, fcParentCgroup(), "cgroup.subtree_control")
	for _, p := range []string{rootCtl, parentCtl} {
		if err := os.WriteFile(p, []byte("cpu\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if err := fcEnsureParentCgroup(); err != nil {
		t.Fatalf("after the fix: %v", err)
	}
}

// TestFCJailDestroyBusyCgroup checks that Destroy tries again when the cgroup
// of a VMM that just exited is still busy.
func TestFCJailDestroyBusyCgroup(t *testing.T) {
	setFCJailGlobals(t, t.TempDir())
	hostCgroupVersion = 2
	setFCCgroupRoot(t.TempDir())

	j := newFCJail(7, "firecracker")
	cgroup := filepath.Join(fcCgroupRoot, fcParentCgroup(), "vm7")
	if err := os.MkdirAll(cgroup, 0700); err != nil {
		t.Fatal(err)
	}

	var calls []string
	fcRmdir = func(path string) error {
		calls = append(calls, path)
		if len(calls) == 1 {
			return unix.EBUSY
		}
		return unix.Rmdir(path)
	}

	if err := j.Destroy(); err != nil {
		t.Fatalf("Destroy() = %v", err)
	}
	if want := []string{cgroup, cgroup}; !reflect.DeepEqual(calls, want) {
		t.Errorf("rmdir calls = %q, want %q", calls, want)
	}
	if _, err := os.Stat(cgroup); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("%v exists after Destroy(): %v", cgroup, err)
	}
}

const fcTestService = "system.slice/minimega.service"

// setFCService puts minimega in the fake cgroup of a systemd service with
// Delegate=yes, as at startup. It returns the cgroup root and the cgroup of the
// service.
func setFCService(t *testing.T) (string, string) {
	t.Helper()
	setFCJailGlobals(t, t.TempDir())
	resetFCCgroupDone(t)

	oldInitRoot := cgroupRoot.Load()
	t.Cleanup(func() { cgroupRoot.Store(oldInitRoot) })
	cgroupRoot.Store(nil)

	root := fakeCgroupSelf(t, "/"+fcTestService)
	svc := filepath.Join(root, fcTestService)
	for _, dir := range []string{root, filepath.Dir(svc)} {
		fakeCgroup(t, dir, "cgroup.controllers", "cpu memory\n")
		fakeCgroup(t, dir, "cgroup.subtree_control", "cpu memory\n")
	}
	fakeCgroup(t, svc, "cgroup.controllers", "cpu memory\n")
	fakeCgroup(t, svc, "cgroup.type", "domain\n")
	fakeCgroup(t, svc, "cgroup.procs", strconv.Itoa(os.Getpid())+"\n")
	fakeCgroup(t, filepath.Join(svc, fcParentCgroup()), "cgroup.subtree_control", "")
	setDelegated(t, svc)

	hostCgroupVersion = 2
	fcCgroupRoot = root
	fcCgroupBase, fcCgroupDelegated = fcFindCgroupBase()

	return root, svc
}

// TestFCFindCgroupBase checks where the parent cgroup of the jails is.
func TestFCFindCgroupBase(t *testing.T) {
	for _, tt := range []struct {
		name      string
		flag      string // -cgroup below the cgroup root, or an absolute path
		self      string // the cgroup of minimega
		delegated bool   // the service has the attribute
		want      string // below the cgroup root
	}{
		{"by hand", "", "/user.slice", false, ""},
		{"by hand with -cgroup", "docker/c1", "/docker/c1/init", false, "docker/c1"},
		{"-cgroup that is not a cgroup", "/dev/null", "/user.slice", false, ""},
		{"-cgroup that does not exist", "none", "/user.slice", false, ""},
		{"-cgroup outside of the cgroup root", "../root2", "/user.slice", false, ""},
		{"-cgroup that is a link to the cgroup root", "../link", "/user.slice", false, ""},
		{"service without Delegate=yes", "", "/" + fcTestService, false, ""},
		{"service", "", "/" + fcTestService, true, fcTestService},
		{"init of a service", "", "/" + fcTestService + "/init", true, fcTestService},
		{"service with a -cgroup that is not a cgroup", "/dev/null", "/" + fcTestService, true, fcTestService},
	} {
		t.Run(tt.name, func(t *testing.T) {
			setFCJailGlobals(t, t.TempDir())
			root := filepath.Join(fakeCgroupSelf(t, tt.self), "root")
			setFCCgroupRoot(root)

			svc := filepath.Join(root, fcTestService)
			for _, dir := range []string{root, root + "2", filepath.Join(root, "docker/c1"), svc} {
				fakeCgroup(t, dir, "cgroup.controllers", "cpu memory\n")
				fakeCgroup(t, dir, "cgroup.subtree_control", "cpu memory\n")
			}
			fakeCgroup(t, filepath.Join(root, tt.self), "cgroup.procs", strconv.Itoa(os.Getpid())+"\n")
			if err := os.Symlink(root, filepath.Join(filepath.Dir(root), "link")); err != nil {
				t.Fatal(err)
			}
			if tt.delegated {
				setDelegated(t, svc)
			}

			*f_cgroup = tt.flag
			if !filepath.IsAbs(tt.flag) {
				*f_cgroup = root + "/" + tt.flag
			}

			got, delegated := fcFindCgroupBase()
			if want := filepath.Join(root, tt.want); got != want || delegated != tt.delegated {
				t.Errorf("fcFindCgroupBase() = %v, %v, want %v, %v", got, delegated, want, tt.delegated)
			}
		})
	}
}

// TestFCServiceCgroup checks that a jail of a systemd service has its cgroup
// below the cgroup of the service from its launch to its cleanup.
func TestFCServiceCgroup(t *testing.T) {
	root, svc := setFCService(t)
	parent := filepath.Join(svc, fcParentCgroup())

	if err := fcEnsureParentCgroup(); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(svc, "init", "cgroup.procs")); err != nil || string(data) != strconv.Itoa(os.Getpid()) {
		t.Errorf("processes in init = %q, %v, want minimega", data, err)
	}
	if data, _ := os.ReadFile(filepath.Join(parent, "cgroup.subtree_control")); string(data) != "+cpu" {
		t.Errorf("cgroup.subtree_control of the parent cgroup = %q, want +cpu", data)
	}
	if _, err := os.Stat(filepath.Join(root, fcParentCgroup())); !os.IsNotExist(err) {
		t.Errorf("parent cgroup in the cgroup root: %v", err)
	}

	// minimega is in init now, and the flag has no effect any more
	fakeCgroup(t, filepath.Join(svc, "init"), "cgroup.procs", "1\n")
	*f_cgroup = os.DevNull

	j := newFCJail(7, "firecracker")
	args := fcJailerArgs(j, "firecracker", "/proc/42/fd/7", 2, false)
	if got, want := fcArg(args, "--parent-cgroup"), fcTestService+"/minimega-fc-a1b2c3"; got != want {
		t.Errorf("--parent-cgroup = %q, want %q", got, want)
	}
	args = fcJailerArgs(j, "firecracker", "/proc/42/fd/7", 1, false)
	if got, want := fcArg(args, "--parent-cgroup"), "minimega-fc-a1b2c3"; got != want {
		t.Errorf("--parent-cgroup on cgroup v1 = %q, want %q", got, want)
	}

	cgroup := filepath.Join(parent, "vm7")
	if err := os.Mkdir(cgroup, 0755); err != nil {
		t.Fatal(err)
	}
	if err := j.Destroy(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(cgroup); !os.IsNotExist(err) {
		t.Errorf("%v exists after Destroy(): %v", cgroup, err)
	}
}

// TestFCServiceCgroupNoMemory checks that a host without the memory controller
// can launch Firecracker VMs in a service, because the jails do not use it.
func TestFCServiceCgroupNoMemory(t *testing.T) {
	_, svc := setFCService(t)
	fakeCgroup(t, svc, "cgroup.controllers", "cpuset cpu io pids\n")

	if err := fcEnsureParentCgroup(); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(filepath.Join(svc, "cgroup.subtree_control")); string(data) != "+cpu" {
		t.Errorf("cgroup.subtree_control of the service = %q, want +cpu", data)
	}
	if err := cgroupInitUnified(); err == nil || !strings.Contains(err.Error(), "memory is not available") {
		t.Errorf("cgroup setup of the containers = %v, want the error for memory", err)
	}
}

// TestFCServiceCgroupError checks that a launch fails when minimega cannot move
// out of its delegated cgroup, and that later launches of Firecracker VMs and
// containers do not use another cgroup.
func TestFCServiceCgroupError(t *testing.T) {
	root, svc := setFCService(t)

	// no process can be written to a directory
	procs := filepath.Join(svc, "init", "cgroup.procs")
	if err := os.MkdirAll(procs, 0755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := fcEnsureParentCgroup(); err == nil || !strings.Contains(err.Error(), "move process") || !strings.Contains(err.Error(), svc) {
			t.Errorf("fcEnsureParentCgroup() %d = %v, want the error of the move", i, err)
		}
	}
	if _, err := os.Stat(filepath.Join(root, fcParentCgroup())); !os.IsNotExist(err) {
		t.Errorf("parent cgroup in the cgroup root: %v", err)
	}

	// minimega is in init, but the service has no controllers for its children
	if err := os.WriteFile(cgroupSelf, []byte("0::/"+fcTestService+"/init\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if dir, ok := cgroupInitRoot(); !ok || dir != svc {
		t.Errorf("cgroup of the containers = %v, %v, want %v", dir, ok, svc)
	}

	if err := os.Remove(procs); err != nil {
		t.Fatal(err)
	}
	if err := fcEnsureParentCgroup(); err != nil {
		t.Errorf("fcEnsureParentCgroup() after the fix = %v", err)
	}
}

// TestFCServiceCgroupContainers checks that the first launches of a container
// and of a Firecracker VM wait for each other, and that each works after the
// other.
func TestFCServiceCgroupContainers(t *testing.T) {
	container := func(root string) error {
		// the cgroup setup of the containers uses -cgroup on plain files
		fakeCgroup(t, filepath.Join(root, "minimega"), "cgroup.freeze", "0\n")
		fakeCgroup(t, filepath.Join(root, "minimega"), "cgroup.controllers", "cpu memory\n")
		return cgroupInitUnified()
	}

	t.Run("container first", func(t *testing.T) {
		root, svc := setFCService(t)
		if err := container(root); err != nil {
			t.Fatal(err)
		}
		if err := fcEnsureParentCgroup(); err != nil {
			t.Fatal(err)
		}
		if got := cgroupBase(); got != svc || fcCgroupBase != svc {
			t.Errorf("cgroup of the containers = %v, of the Firecracker VMs = %v, want %v", got, fcCgroupBase, svc)
		}
	})

	t.Run("Firecracker first", func(t *testing.T) {
		root, svc := setFCService(t)
		if err := fcEnsureParentCgroup(); err != nil {
			t.Fatal(err)
		}
		if err := container(root); err != nil {
			t.Fatal(err)
		}
		if got := cgroupBase(); got != svc || fcCgroupBase != svc {
			t.Errorf("cgroup of the containers = %v, of the Firecracker VMs = %v, want %v", got, fcCgroupBase, svc)
		}
	})

	t.Run("one lock", func(t *testing.T) {
		_, svc := setFCService(t)

		containerInitLock.Lock()
		done := make(chan error, 1)
		go func() { done <- fcEnsureParentCgroup() }()

		select {
		case err := <-done:
			t.Errorf("fcEnsureParentCgroup() during the container setup = %v, want it to wait", err)
			done <- err
		case <-time.After(100 * time.Millisecond):
		}
		if _, err := os.Stat(filepath.Join(svc, "init")); !os.IsNotExist(err) {
			t.Errorf("init during the container setup: %v", err)
		}
		containerInitLock.Unlock()

		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
}
