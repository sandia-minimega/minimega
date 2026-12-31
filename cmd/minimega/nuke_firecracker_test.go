// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

type nukeOps struct {
	mu  sync.Mutex
	ops []string
}

func (o *nukeOps) add(s string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.ops = append(o.ops, s)
}

func (o *nukeOps) get() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]string(nil), o.ops...)
}

func nukeWrite(t *testing.T, path, data string) {
	t.Helper()

	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0644); err != nil {
		t.Fatal(err)
	}
}

func nukeMkdir(t *testing.T, path string) {
	t.Helper()

	if err := os.MkdirAll(path, 0755); err != nil {
		t.Fatal(err)
	}
}

// fakePID returns a fake PID that is not the PID of the test.
func fakePID(n int) string {
	return strconv.Itoa(4100000 + n)
}

// procStat returns a line of /proc/<pid>/stat for a process with a main thread
// in the given state.
func procStat(pid int, state string, threads int) string {
	return fmt.Sprintf("%d (fc) vm 1) %v 1 1 1 0 -1 4194560 100 0 0 0 5 5 0 0 20 0 %d 0 12345 0 0\n", pid, state, threads)
}

// nukeProc writes a fake proc directory for fakePID(n).
func nukeProc(t *testing.T, root string, n int, cgroup string, args ...string) {
	t.Helper()

	pid := 4100000 + n
	dir := filepath.Join(root, strconv.Itoa(pid))
	nukeWrite(t, filepath.Join(dir, "stat"), procStat(pid, "S", 1))
	nukeWrite(t, filepath.Join(dir, "cgroup"), cgroup+"\n")
	if len(args) > 0 {
		nukeWrite(t, filepath.Join(dir, "cmdline"), strings.Join(args, "\x00")+"\x00")
	}
}

func mountLine(mp string) string {
	return "36 35 98:0 / " + mp + " rw,noatime master:1 - ext4 /dev/root rw\n"
}

// setNukeSeams replaces the nuke seams with fakes that record their calls in
// ops. The fake unmount removes the mount from the mountinfo file, except for
// the mounts in busy.
func setNukeSeams(t *testing.T, root string, ops *nukeOps, dmls string, busy map[string]bool) {
	t.Helper()

	oldProc, oldBlock, oldNetns := nukeProcRoot, nukeSysBlock, nukeNetnsDir
	oldRun, oldKill, oldUnmount, oldDestroy := nukeRunCmd, nukeKill, nukeUnmount, nukeRemoveNetns
	oldSysNet, oldPorts, oldDelPorts := nukeSysNet, nukePorts, nukeDelPorts
	t.Cleanup(func() {
		nukeProcRoot, nukeSysBlock, nukeNetnsDir = oldProc, oldBlock, oldNetns
		nukeRunCmd, nukeKill, nukeUnmount, nukeRemoveNetns = oldRun, oldKill, oldUnmount, oldDestroy
		nukeSysNet, nukePorts, nukeDelPorts = oldSysNet, oldPorts, oldDelPorts
	})

	nukePorts = func() ([]string, error) { return nil, nil }
	nukeDelPorts = func(ports []string) error {
		ops.add("del-ports " + strings.Join(ports, " "))
		return nil
	}

	nukeProcRoot = filepath.Join(root, "proc")
	nukeSysBlock = filepath.Join(root, "sys", "block")
	nukeSysNet = filepath.Join(root, "sys", "net")
	nukeNetnsDir = filepath.Join(root, "netns")
	setFCCgroupRoot(filepath.Join(root, "cgroup"))
	fcMountinfoPath = filepath.Join(root, "mountinfo")
	hostCgroupVersion = 2

	nukeKill = func(pid int) error {
		ops.add("kill " + strconv.Itoa(pid))
		return os.RemoveAll(filepath.Join(nukeProcRoot, strconv.Itoa(pid)))
	}
	nukeUnmount = func(p string) error {
		ops.add("umount " + p)
		if busy[p] {
			return unix.EBUSY
		}

		data, err := os.ReadFile(fcMountinfoPath)
		if err != nil {
			return err
		}
		var keep []string
		for _, line := range strings.SplitAfter(string(data), "\n") {
			if f := strings.Fields(line); len(f) > 4 && f[4] == p {
				continue
			}
			keep = append(keep, line)
		}
		return os.WriteFile(fcMountinfoPath, []byte(strings.Join(keep, "")), 0644)
	}
	nukeRunCmd = func(args ...string) (string, error) {
		ops.add("run " + strings.Join(args, " "))
		if reflect.DeepEqual(args, []string{"dmsetup", "ls"}) {
			return dmls, nil
		}
		return "", nil
	}
	nukeRemoveNetns = func(_, ns string) error {
		ops.add("netns " + ns)
		return nil
	}
}

func TestFCNuke(t *testing.T) {
	root := fcResolve(t.TempDir())
	dir := filepath.Join(root, "fc")
	setFCJailGlobals(t, dir)

	oldBase := *f_base
	t.Cleanup(func() { *f_base = oldBase })
	base := filepath.Join(root, "base")
	*f_base = base

	jail := filepath.Join(dir, "jail")
	vmRoot := filepath.Join(jail, "firecracker", "vm3", "root")
	proc := filepath.Join(root, "proc")

	// Processes of this instance: in the parent cgroup (v2 and v1), a jailer
	// before it joins the cgroup, and a VMM run from the jail.
	nukeProc(t, proc, 100, "0::/minimega-fc-a1b2c3/vm3", "/firecracker", "--id", "vm3")
	nukeProc(t, proc, 101, "0::/user.slice", "jailer", "--id", "vm4", "--parent-cgroup", "minimega-fc-a1b2c3")
	nukeProc(t, proc, 102, "0::/", "jailer", "--chroot-base-dir", jail+"/", "--id", "vm5")
	nukeProc(t, proc, 103, "0::/")
	if err := os.Symlink(filepath.Join(jail, "firecracker", "vm6", "root", "firecracker"), filepath.Join(proc, fakePID(103), "exe")); err != nil {
		t.Fatal(err)
	}
	nukeProc(t, proc, 104, "4:cpu,cpuacct:/minimega-fc-a1b2c3/vm7")

	// Processes of other instances and other programs.
	nukeProc(t, proc, 200, "0::/minimega-fc-ffffff/vm3", "jailer", "--parent-cgroup", "minimega-fc-ffffff", "--chroot-base-dir", "/other/jail")
	nukeProc(t, proc, 201, "0::/system.slice", "qemu-system-x86_64", "-name", "3")
	nukeProc(t, proc, 202, "0::/minimega-fc-a1b2c3x/vm1")
	nukeMkdir(t, filepath.Join(proc, "self"))

	// This process can be in the parent cgroup too, and must not be killed.
	nukeWrite(t, filepath.Join(proc, strconv.Itoa(os.Getpid()), "cgroup"), "0::/minimega-fc-a1b2c3\n")

	// Two interrupted injects: one with a mounted guest partition, and one
	// before its mount. The other entries of the base directory stay.
	nukeMkdir(t, filepath.Join(base, "fc-inject-1"))
	nukeMkdir(t, filepath.Join(base, "fc-inject-2"))
	nukeMkdir(t, filepath.Join(base, "files"))
	nukeWrite(t, filepath.Join(base, "fc-inject-file"), "")

	nukeWrite(t, filepath.Join(root, "mountinfo"), mountLine(dir)+mountLine(jail)+
		mountLine(filepath.Join(vmRoot, "disk0"))+
		mountLine(filepath.Join(vmRoot, "vmlinux"))+
		mountLine(filepath.Join(vmRoot, "a", "b", "deep"))+
		mountLine(filepath.Join(dir, "vm", "9", "stuck"))+
		mountLine(filepath.Join(base, "fc-inject-1"))+
		mountLine(filepath.Join(base, "files"))+
		mountLine("/other/mount"))

	block := filepath.Join(root, "sys", "block")
	nukeWrite(t, filepath.Join(block, "loop0", "loop", "backing_file"), filepath.Join(dir, "vm", "3", "disk0.cow")+"\n")
	nukeWrite(t, filepath.Join(block, "loop1", "loop", "backing_file"), filepath.Join(dir, "cache", "abc")+" (deleted)\n")
	nukeWrite(t, filepath.Join(block, "loop2", "loop", "backing_file"), "/srv/other.img\n")
	nukeMkdir(t, filepath.Join(block, "loop3"))
	nukeMkdir(t, filepath.Join(block, "sda"))

	// The loop devices of injects into device-mapper disks, with and without
	// udev, and loop devices on the targets of others.
	nukeWrite(t, filepath.Join(block, "loop4", "loop", "backing_file"), "/dev/dm-0\n")
	nukeWrite(t, filepath.Join(block, "loop5", "loop", "backing_file"), "/dev/mapper/mm-fc-a1b2c3-3-x1\n")
	nukeWrite(t, filepath.Join(block, "loop6", "loop", "backing_file"), "/dev/dm-2\n")
	nukeWrite(t, filepath.Join(block, "loop7", "loop", "backing_file"), "/dev/mapper/other\n")
	nukeWrite(t, filepath.Join(block, "dm-0", "dm", "name"), "mm-fc-a1b2c3-3-0\n")
	nukeWrite(t, filepath.Join(block, "dm-2", "dm", "name"), "mm-fc-ffffff-1-0\n")

	// A sibling directory whose name starts with the name of dir.
	nukeWrite(t, filepath.Join(block, "loop8", "loop", "backing_file"), filepath.Join(dir+"-other", "vm", "3", "disk0.cow")+"\n")

	for _, n := range []string{"mm-fc-a1b2c3-3", "mm-fc-a1b2c3-10", "mm-fc-ffffff-3", "other"} {
		nukeWrite(t, filepath.Join(root, "netns", n), "")
	}

	cg := filepath.Join(root, "cgroup")
	for _, d := range []string{"minimega-fc-a1b2c3/vm3", "minimega-fc-a1b2c3/vm4", "minimega-fc-ffffff/vm1", "other"} {
		nukeMkdir(t, filepath.Join(cg, d))
	}

	nukeWrite(t, filepath.Join(vmRoot, "disk0"), "")
	nukeWrite(t, filepath.Join(dir, "vm", "3", "console.log"), "boot")
	nukeWrite(t, filepath.Join(dir, "vm", "9", "stuck"), "")
	nukeWrite(t, filepath.Join(dir, "cache", "abc"), "image")

	ops := &nukeOps{}
	dmls := "mm-fc-a1b2c3-3-0\t(253:0)\nmm-fc-a1b2c3-3-x1\t(253:1)\nmm-fc-ffffff-1-0\t(253:2)\nother\t(253:3)\n"
	busy := map[string]bool{filepath.Join(dir, "vm", "9", "stuck"): true}
	setNukeSeams(t, root, ops, dmls, busy)

	// A killed process exits after a time, and keeps its mounts and devices
	// busy until then. Its main thread is a zombie before the other threads exit.
	var killed []int
	var exits sync.WaitGroup
	t.Cleanup(exits.Wait)
	nukeKill = func(pid int) error {
		ops.add("kill " + strconv.Itoa(pid))
		killed = append(killed, pid)
		dir := filepath.Join(nukeProcRoot, strconv.Itoa(pid))
		nukeWrite(t, filepath.Join(dir, "stat"), procStat(pid, "Z", 3))
		exits.Add(1)
		time.AfterFunc(20*time.Millisecond, func() {
			defer exits.Done()
			os.RemoveAll(dir)
		})
		return nil
	}
	checkExited := func(op string) {
		for _, pid := range killed {
			if _, err := os.Stat(filepath.Join(nukeProcRoot, strconv.Itoa(pid), "stat")); err == nil {
				t.Errorf("%v ran before the killed process %v exited", op, pid)
			}
		}
	}
	unmount, run := nukeUnmount, nukeRunCmd
	nukeUnmount = func(p string) error {
		checkExited("umount " + p)
		return unmount(p)
	}
	nukeRunCmd = func(args ...string) (string, error) {
		checkExited(strings.Join(args, " "))
		return run(args...)
	}

	// The busy mount and the vm/9 entry under it stay.
	if n := fcNuke(); n != 24 {
		t.Errorf("fcNuke() = %v, want 24", n)
	}

	want := []string{
		"kill " + fakePID(100), "kill " + fakePID(101), "kill " + fakePID(102), "kill " + fakePID(103), "kill " + fakePID(104),
		"umount " + filepath.Join(vmRoot, "a", "b", "deep"),
		"umount " + filepath.Join(vmRoot, "vmlinux"),
		"umount " + filepath.Join(vmRoot, "disk0"),
		"umount " + filepath.Join(dir, "vm", "9", "stuck"),
		"umount " + filepath.Join(base, "fc-inject-1"),
		"run losetup -d /dev/loop4",
		"run losetup -d /dev/loop5",
		"run dmsetup ls",
		"run dmsetup remove --retry mm-fc-a1b2c3-3-0",
		"run dmsetup remove --retry mm-fc-a1b2c3-3-x1",
		"run losetup -d /dev/loop0",
		"run losetup -d /dev/loop1",
		"netns mm-fc-a1b2c3-10",
		"netns mm-fc-a1b2c3-3",
	}
	if got := ops.get(); !reflect.DeepEqual(got, want) {
		t.Errorf("operations =\n%q\nwant\n%q", got, want)
	}

	for _, p := range []string{
		filepath.Join(jail, "firecracker"),
		filepath.Join(dir, "vm", "3"),
		filepath.Join(cg, "minimega-fc-a1b2c3"),
		filepath.Join(base, "fc-inject-1"),
		filepath.Join(base, "fc-inject-2"),
	} {
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Errorf("%v exists after nuke: %v", p, err)
		}
	}

	for _, p := range []string{
		jail,
		filepath.Join(dir, "vm", "9", "stuck"),
		filepath.Join(dir, "cache", "abc"),
		filepath.Join(cg, "minimega-fc-ffffff", "vm1"),
		filepath.Join(cg, "other"),
		filepath.Join(proc, fakePID(200)),
		filepath.Join(base, "files"),
		filepath.Join(base, "fc-inject-file"),
	} {
		if _, err := os.Lstat(p); err != nil {
			t.Errorf("%v is missing after nuke: %v", p, err)
		}
	}
}

// TestFCProcGone checks that a process counts as gone only when none of its
// threads can hold a file open.
func TestFCProcGone(t *testing.T) {
	for _, tc := range []struct {
		name string
		stat string
		want bool
	}{
		{"no process", "", true},
		{"running", procStat(5, "S", 3), false},
		{"zombie main thread with other threads", procStat(5, "Z", 2), false},
		{"dead main thread with other threads", procStat(5, "X", 2), false},
		{"zombie", procStat(5, "Z", 1), true},
		{"dead", procStat(5, "X", 0), true},
		{"short line", "5 (x) Z 1\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			if tc.stat != "" {
				nukeWrite(t, filepath.Join(root, "5", "stat"), tc.stat)
			}
			if got := fcProcGone(root, 5); got != tc.want {
				t.Errorf("fcProcGone() = %v for %q, want %v", got, tc.stat, tc.want)
			}
		})
	}
}

// TestFCNukeService checks that nuke finds what an earlier minimega left in the
// cgroup root, in the base of this minimega, and in the base of another service,
// and that it keeps the VMs of other instances.
func TestFCNukeService(t *testing.T) {
	root := fcResolve(t.TempDir())
	setFCJailGlobals(t, filepath.Join(root, "fc"))
	nukeWrite(t, filepath.Join(root, "mountinfo"), "")

	ops := &nukeOps{}
	setNukeSeams(t, root, ops, "", nil)
	fcCgroupBase = filepath.Join(fcCgroupRoot, "system.slice", "minimega.service")

	nsLinks := func(pid, pidNS, cgroupNS string) {
		dir := filepath.Join(nukeProcRoot, pid, "ns")
		nukeMkdir(t, dir)
		for name, ns := range map[string]string{"pid": pidNS, "cgroup": cgroupNS} {
			if err := os.Symlink(name+":["+ns+"]", filepath.Join(dir, name)); err != nil {
				t.Fatal(err)
			}
		}
	}
	nsLinks("self", "1", "1")

	const parent = "minimega-fc-a1b2c3"
	nukeProc(t, nukeProcRoot, 1, "0::/"+parent+"/vm1")
	nukeProc(t, nukeProcRoot, 2, "0::/system.slice/minimega.service/"+parent+"/vm2")
	nukeProc(t, nukeProcRoot, 3, "0::/system.slice/old.service/"+parent+"/vm3")
	nukeProc(t, nukeProcRoot, 4, "0::/system.slice/minimega.service/init", "jailer", "--parent-cgroup", "system.slice/minimega.service/"+parent)
	nsLinks(fakePID(1), "1", "1")

	// other instances: other names, and a minimega in a Docker container
	nukeProc(t, nukeProcRoot, 5, "0::/system.slice/minimega.service/minimega-fc-ffffff/vm5")
	nukeProc(t, nukeProcRoot, 6, "0::/system.slice/minimega.service/"+parent+"x/vm6")
	nukeProc(t, nukeProcRoot, 7, "0::/system.slice/minimega.service/x"+parent+"/vm7")
	nukeProc(t, nukeProcRoot, 8, "0::/", "jailer", "--parent-cgroup", "docker/"+parent+"x")
	nukeProc(t, nukeProcRoot, 9, "0::/docker/c1/"+parent+"/vm9")
	nsLinks(fakePID(9), "2", "1")
	nukeProc(t, nukeProcRoot, 10, "0::/docker/c2/"+parent+"/vm10")
	nsLinks(fakePID(10), "1", "2")

	var gone, kept []string
	for dir, keep := range map[string]bool{
		parent + "/vm1": false,
		"system.slice/minimega.service/" + parent + "/vm2":  false,
		"system.slice/minimega.service/" + parent + "/old":  false,
		"system.slice/old.service/" + parent + "/vm3":       false,
		"system.slice/minimega.service/" + parent + "x/vm6": true,
		"docker/c1/" + parent + "/vm9":                      true,
		"docker/c2/" + parent + "/vm10":                     true,
	} {
		p := filepath.Join(fcCgroupRoot, dir)
		nukeMkdir(t, p)
		if keep {
			kept = append(kept, p)
		} else {
			gone = append(gone, p, filepath.Dir(p))
		}
	}

	// 4 processes, 4 VM cgroups, and 3 parent cgroups
	if n := fcNuke(); n != 11 {
		t.Errorf("fcNuke() = %v, want 11", n)
	}

	want := []string{"kill " + fakePID(1), "kill " + fakePID(2), "kill " + fakePID(3), "kill " + fakePID(4), "run dmsetup ls"}
	if got := ops.get(); !reflect.DeepEqual(got, want) {
		t.Errorf("operations = %q, want %q", got, want)
	}
	for _, p := range gone {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%v exists after nuke: %v", p, err)
		}
	}
	for _, p := range kept {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%v is missing after nuke: %v", p, err)
		}
	}

	// a killed VMM leaves its cgroup in the root and in the base
	for _, base := range []string{fcCgroupRoot, fcCgroupBase} {
		nukeMkdir(t, filepath.Join(base, parent, "vm1"))
	}
	if n := fcNuke(); n != 4 {
		t.Errorf("fcNuke() without processes = %v, want 4", n)
	}
	for _, base := range []string{fcCgroupRoot, fcCgroupBase} {
		if _, err := os.Stat(filepath.Join(base, parent)); !os.IsNotExist(err) {
			t.Errorf("parent cgroup in %v exists after nuke: %v", base, err)
		}
	}
}

// TestFCNukeInjectsBusy checks that nuke does not delete the files of a guest
// filesystem that it cannot unmount.
func TestFCNukeInjectsBusy(t *testing.T) {
	root := fcResolve(t.TempDir())
	setFCJailGlobals(t, filepath.Join(root, "fc"))

	mnt := filepath.Join(root, "base", "fc-inject-1")
	guest := filepath.Join(mnt, "etc", "passwd")
	nukeWrite(t, guest, "root")
	nukeWrite(t, filepath.Join(root, "mountinfo"), mountLine(mnt))

	ops := &nukeOps{}
	setNukeSeams(t, root, ops, "", map[string]bool{mnt: true})

	if n := fcNukeInjects(filepath.Join(root, "base")); n != 0 {
		t.Errorf("fcNukeInjects() = %v, want 0", n)
	}
	if got, want := ops.get(), []string{"umount " + mnt}; !reflect.DeepEqual(got, want) {
		t.Errorf("operations = %q, want %q", got, want)
	}
	if _, err := os.Stat(guest); err != nil {
		t.Errorf("file of the mounted guest: %v", err)
	}
}

func TestFCNukePorts(t *testing.T) {
	root := fcResolve(t.TempDir())
	setFCJailGlobals(t, filepath.Join(root, "fc"))

	ops := &nukeOps{}
	setNukeSeams(t, root, ops, "", nil)
	nukeMkdir(t, filepath.Join(nukeSysNet, "mega_tap1"))

	nukePorts = func() ([]string, error) {
		return []string{"mega_bridge", "mega_tap0", "mega_tap1", "mega_tap2", "mega_tap30", "mega_tap", "mega_tapx", "mega_tap4x", "my_mega_tap5", "mega_bond0", "eth9"}, nil
	}

	// mega_tap1 has a network device, and the others do not have a tap name.
	if n := fcNukePorts(map[string]bool{"mega_tap2": true}); n != 2 {
		t.Errorf("fcNukePorts() = %v, want 2", n)
	}
	if got, want := ops.get(), []string{"del-ports mega_tap0 mega_tap30"}; !reflect.DeepEqual(got, want) {
		t.Errorf("operations = %q, want %q", got, want)
	}

	// No command runs when there is nothing to delete, or without Open vSwitch.
	nukePorts = func() ([]string, error) { return []string{"mega_tap1"}, nil }
	if n := fcNukePorts(nil); n != 0 {
		t.Errorf("fcNukePorts() with only a live tap = %v, want 0", n)
	}
	nukePorts = func() ([]string, error) { return nil, errors.New("ovs-vsctl not found") }
	if n := fcNukePorts(nil); n != 0 {
		t.Errorf("fcNukePorts() without Open vSwitch = %v, want 0", n)
	}
	if got := ops.get(); len(got) != 1 {
		t.Errorf("operations = %q, want no more", got)
	}

	nukePorts = func() ([]string, error) { return []string{"mega_tap0"}, nil }
	nukeDelPorts = func([]string) error { return errors.New("database is down") }
	if n := fcNukePorts(nil); n != 0 {
		t.Errorf("fcNukePorts() with a failed delete = %v, want 0", n)
	}
}

func TestFCWaitTapsGone(t *testing.T) {
	old := nukeSysNet
	t.Cleanup(func() { nukeSysNet = old })
	nukeSysNet = t.TempDir()
	nukeMkdir(t, filepath.Join(nukeSysNet, "mega_tap0"))

	// A tap that stays does not block the start for ever.
	fcWaitTapsGone(map[string]bool{"mega_tap0": true, "mega_tap1": true}, time.Millisecond)
}

func TestFCStartupClean(t *testing.T) {
	setup := func(t *testing.T) (root, dir, base string, ops *nukeOps) {
		root = fcResolve(t.TempDir())
		dir = filepath.Join(root, "fc")
		base = filepath.Join(root, "base")
		setFCJailGlobals(t, dir)

		oldBase, oldRecover := *f_base, *f_recover
		t.Cleanup(func() { *f_base, *f_recover = oldBase, oldRecover })
		*f_base = base

		// The <ID> links of the earlier process, a KVM instance directory, a
		// link into another Firecracker directory, and other base entries.
		nukeMkdir(t, base)
		for name, target := range map[string]string{
			"0":     filepath.Join(dir, "vm", "0"),
			"1":     filepath.Join(dir, "vm", "1"),
			"3":     filepath.Join(root, "other", "vm", "3"),
			"alias": filepath.Join(dir, "vm", "0"),
		} {
			if err := os.Symlink(target, filepath.Join(base, name)); err != nil {
				t.Fatal(err)
			}
		}
		nukeWrite(t, filepath.Join(base, "2", "name"), "kvm")
		nukeWrite(t, filepath.Join(base, "minimega.pid"), "1")
		nukeMkdir(t, filepath.Join(base, "files"))
		nukeMkdir(t, filepath.Join(base, "namespaces", "minimega"))

		// The namespace links of the earlier process: two to Firecracker VMs,
		// one to the KVM VM, and one to the link into the other directory.
		for name, target := range map[string]string{
			"live/fc0":  filepath.Join(base, "0"),
			"live/kvm2": filepath.Join(base, "2"),
			"old/fc1":   filepath.Join(base, "1"),
			"live/fc3":  filepath.Join(base, "3"),
		} {
			nukeMkdir(t, filepath.Join(base, "namespaces", filepath.Dir(name)))
			if err := os.Symlink(target, filepath.Join(base, "namespaces", name)); err != nil {
				t.Fatal(err)
			}
		}

		nukeWrite(t, filepath.Join(root, "mountinfo"), mountLine("/other/mount"))
		nukeMkdir(t, filepath.Join(root, "proc"))
		nukeMkdir(t, filepath.Join(root, "netns"))

		ops = &nukeOps{}
		setNukeSeams(t, root, ops, "mm-fc-a1b2c3-1-0\t(253:1)\nmm-fc-ffffff-1-0\t(253:2)\n", nil)

		// The KVM VM 2 had mega_tap2, for example before a reboot of the host.
		nukeWrite(t, filepath.Join(base, "2", "taps"), "mega_tap2")
		nukePorts = func() ([]string, error) {
			return []string{"mega_tap0", "mega_tap1", "mega_tap2", "mega_bridge"}, nil
		}

		return root, dir, base, ops
	}

	t.Run("leftovers", func(t *testing.T) {
		root, dir, base, ops := setup(t)

		vmRoot := filepath.Join(dir, "jail", "firecracker", "vm1", "root")
		nukeWrite(t, filepath.Join(vmRoot, "disk0"), "")
		nukeWrite(t, filepath.Join(dir, "vm", "0", "console.log"), "boot")
		nukeWrite(t, filepath.Join(dir, "cache", "abc"), "image")
		nukeWrite(t, filepath.Join(root, "mountinfo"), mountLine(filepath.Join(vmRoot, "disk0"))+mountLine("/other/mount"))

		nukeProc(t, filepath.Join(root, "proc"), 1, "0::/minimega-fc-a1b2c3/vm1", "/firecracker", "--id", "vm1")
		nukeProc(t, filepath.Join(root, "proc"), 2, "0::/minimega-fc-ffffff/vm1", "/firecracker", "--id", "vm1")

		nukeWrite(t, filepath.Join(root, "sys", "block", "loop0", "loop", "backing_file"), filepath.Join(dir, "vm", "1", "disk-0.cow")+"\n")
		nukeWrite(t, filepath.Join(root, "sys", "block", "loop1", "loop", "backing_file"), "/srv/other.img\n")
		nukeWrite(t, filepath.Join(root, "netns", "mm-fc-a1b2c3-1"), "")
		nukeWrite(t, filepath.Join(root, "netns", "mm-fc-ffffff-1"), "")
		nukeMkdir(t, filepath.Join(root, "cgroup", "minimega-fc-a1b2c3", "vm1"))
		nukeMkdir(t, filepath.Join(root, "cgroup", "minimega-fc-ffffff", "vm1"))

		// The kernel removes the tap of VM 1 a time after the VMM exits.
		nukeWrite(t, filepath.Join(dir, "vm", "1", "taps"), "mega_tap0\nmega_tap1")
		tap := filepath.Join(nukeSysNet, "mega_tap1")
		nukeMkdir(t, tap)
		kill := nukeKill
		var gone sync.WaitGroup
		t.Cleanup(gone.Wait)
		nukeKill = func(pid int) error {
			gone.Add(1)
			time.AfterFunc(20*time.Millisecond, func() {
				defer gone.Done()
				os.Remove(tap)
			})
			return kill(pid)
		}

		fcStartupClean()

		want := []string{
			"kill " + fakePID(1),
			"umount " + filepath.Join(vmRoot, "disk0"),
			"run dmsetup ls",
			"run dmsetup remove --retry mm-fc-a1b2c3-1-0",
			"run losetup -d /dev/loop0",
			"netns mm-fc-a1b2c3-1",
			"del-ports mega_tap0 mega_tap1 mega_tap2",
		}
		if got := ops.get(); !reflect.DeepEqual(got, want) {
			t.Errorf("operations =\n%q\nwant\n%q", got, want)
		}

		for _, p := range []string{
			filepath.Join(base, "0"),
			filepath.Join(base, "1"),
			filepath.Join(base, "namespaces", "live", "fc0"),
			filepath.Join(base, "namespaces", "old"),
			filepath.Join(dir, "vm", "0"),
			filepath.Join(dir, "jail", "firecracker"),
			filepath.Join(root, "cgroup", "minimega-fc-a1b2c3"),
		} {
			if _, err := os.Lstat(p); !os.IsNotExist(err) {
				t.Errorf("%v exists after the startup cleanup: %v", p, err)
			}
		}

		for _, p := range []string{
			filepath.Join(base, "2", "name"),
			filepath.Join(base, "3"),
			filepath.Join(base, "alias"),
			filepath.Join(base, "minimega.pid"),
			filepath.Join(base, "files"),
			filepath.Join(base, "namespaces", "minimega"),
			filepath.Join(base, "namespaces", "live", "kvm2"),
			filepath.Join(base, "namespaces", "live", "fc3"),
			filepath.Join(dir, "cache", "abc"),
			filepath.Join(root, "cgroup", "minimega-fc-ffffff", "vm1"),
			filepath.Join(root, "proc", fakePID(2)),
		} {
			if _, err := os.Lstat(p); err != nil {
				t.Errorf("%v is missing after the startup cleanup: %v", p, err)
			}
		}
	})

	// The links and the ports of the earlier process block new VMs of all types
	// also when the directory is gone. With recover, the taps of the VMs that
	// are left in the base directory keep their ports.
	t.Run("no firecracker directory", func(t *testing.T) {
		root, _, base, ops := setup(t)
		*f_recover = true

		// The links have the real path of the directory.
		if err := os.Symlink(root, filepath.Join(root, "link")); err != nil {
			t.Fatal(err)
		}
		*f_firecrackerDir = filepath.Join(root, "link", "fc")

		fcStartupClean()

		if got, want := ops.get(), []string{"del-ports mega_tap0 mega_tap1"}; !reflect.DeepEqual(got, want) {
			t.Errorf("operations = %q, want %q", got, want)
		}
		for _, name := range []string{"0", "1", "namespaces/live/fc0", "namespaces/old/fc1"} {
			if _, err := os.Lstat(filepath.Join(base, name)); !os.IsNotExist(err) {
				t.Errorf("%v exists after the startup cleanup: %v", name, err)
			}
		}
		for _, name := range []string{"2", "3", "alias", "minimega.pid", "files", "namespaces/live/kvm2", "namespaces/live/fc3"} {
			if _, err := os.Lstat(filepath.Join(base, name)); err != nil {
				t.Errorf("%v is missing after the startup cleanup: %v", name, err)
			}
		}
	})
}

func TestFCNukeBaseLinks(t *testing.T) {
	base := t.TempDir()
	vmDir := "/fc/vm"

	for name, target := range map[string]string{
		"4":  "/fc/vm/4",
		"5":  "/fc/vm/../vm/5",
		"6":  "/fc/vmx/6",
		"7":  "/fc/vm",
		"x8": "/fc/vm/8",
	} {
		if err := os.Symlink(target, filepath.Join(base, name)); err != nil {
			t.Fatal(err)
		}
	}
	nukeMkdir(t, filepath.Join(base, "9"))

	if n := fcNukeBaseLinks(base, vmDir); n != 2 {
		t.Errorf("fcNukeBaseLinks() = %v, want 2", n)
	}

	for name, keep := range map[string]bool{"4": false, "5": false, "6": true, "7": true, "x8": true, "9": true} {
		_, err := os.Lstat(filepath.Join(base, name))
		if keep && err != nil {
			t.Errorf("%v is missing: %v", name, err)
		} else if !keep && !os.IsNotExist(err) {
			t.Errorf("%v exists: %v", name, err)
		}
	}

	if n := fcNukeBaseLinks(filepath.Join(base, "missing"), vmDir); n != 0 {
		t.Errorf("fcNukeBaseLinks(missing) = %v, want 0", n)
	}
}

func TestFCNukeCgroupsV1(t *testing.T) {
	root := t.TempDir()
	parent := "minimega-fc-a1b2c3"
	setFCJailGlobals(t, t.TempDir())
	setFCCgroupRoot(root)

	for _, d := range []string{"cpu,cpuacct", "memory"} {
		nukeMkdir(t, filepath.Join(root, d, parent, "vm3"))
	}
	nukeMkdir(t, filepath.Join(root, "memory", "other"))
	if err := os.Symlink("cpu,cpuacct", filepath.Join(root, "cpu")); err != nil {
		t.Fatal(err)
	}

	if n := fcNukeCgroups([]string{root}, parent, 1); n != 4 {
		t.Errorf("fcNukeCgroups() = %v, want 4", n)
	}

	for _, d := range []string{"cpu,cpuacct", "memory"} {
		if _, err := os.Lstat(filepath.Join(root, d, parent)); !os.IsNotExist(err) {
			t.Errorf("%v/%v exists after nuke: %v", d, parent, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(root, "memory", "other")); err != nil {
		t.Errorf("memory/other is missing after nuke: %v", err)
	}
}

func TestFCNukeDMNames(t *testing.T) {
	if got := fcNukeDMNames("No devices found\n", "mm-fc-a1b2c3-"); got != nil {
		t.Errorf("fcNukeDMNames(no devices) = %q, want none", got)
	}

	out := "mm-fc-a1b2c3-1-0 (253:0)\nmm-fc-a1b2c30-1-0 (253:1)\n"
	if got, want := fcNukeDMNames(out, "mm-fc-a1b2c3-"), []string{"mm-fc-a1b2c3-1-0"}; !reflect.DeepEqual(got, want) {
		t.Errorf("fcNukeDMNames() = %q, want %q", got, want)
	}
}
