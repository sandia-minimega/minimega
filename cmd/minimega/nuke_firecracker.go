// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/bridge"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
	"golang.org/x/sys/unix"
)

// fcNukeWaitTime is how long nuke waits for killed VMMs to exit.
const fcNukeWaitTime = 5 * time.Second

// fcTapGoneTime is how long the startup cleanup waits for the taps of killed
// VMMs. The kernel removes the network namespaces of many VMs slowly.
const fcTapGoneTime = 30 * time.Second

// fcInjectPrefix starts the names of the mount directories that
// fcInjectPartition makes in the base directory.
const fcInjectPrefix = "fc-inject-"

// fcTapNameRE matches the tap names that minimega makes from TapFmt.
var fcTapNameRE = regexp.MustCompile("^" + fmt.Sprintf(TapFmt, "[0-9]+") + "$")

// Tests replace these.
var (
	nukeProcRoot = "/proc"
	nukeSysBlock = "/sys/block"
	nukeSysNet   = "/sys/class/net"
	nukeNetnsDir = fcNetnsDir
	nukeRunCmd   = processWrapper
	nukePorts    = bridge.ListSystemPorts
	nukeDelPorts = bridge.DeletePorts
	nukeKill     = func(pid int) error {
		return unix.Kill(pid, unix.SIGKILL)
	}
	nukeUnmount = func(path string) error {
		return unix.Unmount(path, unix.MNT_DETACH)
	}
)

// fcNuke removes what the Firecracker VMs of this minimega instance left on
// the host: the VMM and jailer processes, the mounts in the jails, the mounts
// of interrupted vm config injects, the device-mapper targets, the loop
// devices, the netns entries, the cgroups, the jails, and the instance
// directories. It keeps the image cache. It returns the number of objects that
// it removed.
func fcNuke() int {
	dir := fcResolve(*f_firecrackerDir)
	jailDir := filepath.Join(dir, "jail")
	vmDir := filepath.Join(dir, "vm")
	prefix := "mm-fc-" + fcInstance + "-"
	parent := fcParentCgroup()

	n := 0

	// An earlier minimega can have used another base, for example as a service.
	// Find the base of each process before it exits.
	bases := []string{fcCgroupRoot, fcCgroupBase}

	pids := fcNukeProcs(nukeProcRoot, jailDir, parent)
	for _, pid := range pids {
		if base, ok := fcNukeCgroupBase(filepath.Join(nukeProcRoot, strconv.Itoa(pid)), parent); ok {
			bases = append(bases, filepath.Join(fcCgroupRoot, base))
		}

		log.Info("killing firecracker process: %v", pid)
		if err := nukeKill(pid); err == nil {
			n++
		} else if err != unix.ESRCH {
			log.Error("kill %v: %v", pid, err)
		}
	}
	fcNukeWait(nukeProcRoot, pids, fcNukeWaitTime)

	n += fcNukeUnmount(jailDir, vmDir)
	n += fcNukeInjects(fcResolve(*f_base))

	// The loop device of an inject keeps the device-mapper target busy, and the
	// target keeps the loop devices of its files busy.
	n += fcNukeLoops(nukeSysBlock, func(f string) bool {
		return strings.HasPrefix(fcNukeDMName(nukeSysBlock, f), prefix)
	})
	n += fcNukeDM(prefix)
	n += fcNukeLoops(nukeSysBlock, func(f string) bool {
		return strings.HasPrefix(f, dir+"/")
	})
	n += fcNukeNetns(nukeNetnsDir, prefix)
	n += fcNukeCgroups(bases, parent, hostCgroupVersion)

	for _, d := range []string{jailDir, vmDir} {
		n += fcNukeDir(d)
	}

	return n
}

// fcStartupClean removes the Firecracker state that an earlier minimega
// process with the same -base and -firecracker-dir left: the objects that
// fcNuke removes, the <base>/<ID> links to the instance directories, the
// namespaces/<namespace>/<UUID> links to those <ID> links, and the Open vSwitch
// ports of the taps. It keeps the image cache and the other entries of the base
// directory. When the Firecracker directory does not exist, it removes only the
// links and the ports.
func fcStartupClean() {
	dir := fcResolve(*f_firecrackerDir)
	_, err := os.Stat(dir)
	if err != nil {
		if !os.IsNotExist(err) {
			log.Warn("unable to remove leftover firecracker state: %v", err)
		}

		// fcResolve does not resolve a path that does not exist.
		dir = filepath.Join(fcResolve(filepath.Dir(dir)), filepath.Base(dir))
	}

	vmDir := filepath.Join(dir, "vm")
	taps := fcTapsIn(vmDir)

	n := 0
	if err == nil {
		n += fcNuke()
	}
	n += fcNukeAliases(*f_base, vmDir)
	n += fcNukeBaseLinks(*f_base, vmDir)

	// recover takes back the taps of the VMs that are left in the base directory.
	var keep map[string]bool
	if *f_recover {
		keep = fcTapsIn(*f_base)
	}
	fcWaitTapsGone(taps, fcTapGoneTime)
	n += fcNukePorts(keep)

	if n > 0 {
		log.Info("removed %v firecracker objects that an earlier minimega process left in %v and %v", n, *f_base, dir)
	} else {
		log.Debug("no leftover firecracker state in %v and %v", *f_base, dir)
	}
}

// fcNukeAliases removes the namespaces/<namespace>/<UUID> links of base to the
// <ID> links of base that link into vmDir. A later VM can get the same ID, so
// recovery must not find these links. Run it before fcNukeBaseLinks. It
// returns the number of links that it removed.
func fcNukeAliases(base, vmDir string) int {
	nsDir := filepath.Join(base, "namespaces")
	dirs, err := os.ReadDir(nsDir)
	if err != nil {
		log.Debug("unable to list %v: %v", nsDir, err)
		return 0
	}

	n := 0
	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}

		dir := filepath.Join(nsDir, d.Name())
		entries, err := os.ReadDir(dir)
		if err != nil {
			log.Debug("unable to list %v: %v", dir, err)
			continue
		}

		removed := false
		for _, e := range entries {
			if e.Type()&os.ModeSymlink == 0 {
				continue
			}

			p := filepath.Join(dir, e.Name())
			target, err := os.Readlink(p)
			if err != nil || filepath.Dir(filepath.Clean(target)) != filepath.Clean(base) {
				continue
			}
			if _, err := strconv.Atoi(filepath.Base(target)); err != nil {
				continue
			}

			idTarget, err := os.Readlink(target)
			if err != nil || !strings.HasPrefix(filepath.Clean(idTarget), vmDir+"/") {
				continue
			}

			log.Info("removing %v: link to %v", p, target)
			if err := os.Remove(p); err != nil {
				log.Error("remove %v: %v", p, err)
				continue
			}
			removed = true
			n++
		}

		// remove the namespace directory only when it is empty, as Flush does
		if removed {
			os.Remove(dir)
		}
	}

	return n
}

// fcNukeBaseLinks removes the <ID> entries of base that are links into vmDir.
// It returns the number of links that it removed.
func fcNukeBaseLinks(base, vmDir string) int {
	entries, err := os.ReadDir(base)
	if err != nil {
		log.Debug("unable to list %v: %v", base, err)
		return 0
	}

	n := 0
	for _, e := range entries {
		if e.Type()&os.ModeSymlink == 0 {
			continue
		}
		if _, err := strconv.Atoi(e.Name()); err != nil {
			continue
		}

		p := filepath.Join(base, e.Name())
		target, err := os.Readlink(p)
		if err != nil || !strings.HasPrefix(filepath.Clean(target), vmDir+"/") {
			continue
		}

		log.Info("removing %v: link to %v", p, target)
		if err := os.Remove(p); err != nil {
			log.Error("remove %v: %v", p, err)
			continue
		}
		n++
	}

	return n
}

// fcTapsIn returns the names in the taps files of the instance directories in
// dir.
func fcTapsIn(dir string) map[string]bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		log.Debug("unable to list %v: %v", dir, err)
		return nil
	}

	res := map[string]bool{}
	for _, e := range entries {
		if _, err := strconv.Atoi(e.Name()); err != nil {
			continue
		}

		data, err := os.ReadFile(filepath.Join(dir, e.Name(), "taps"))
		if err != nil {
			continue
		}
		for _, tap := range strings.Fields(string(data)) {
			res[tap] = true
		}
	}

	return res
}

// fcTapExists is true when the host has a network device with the name tap.
func fcTapExists(tap string) bool {
	_, err := os.Lstat(filepath.Join(nukeSysNet, tap))
	return !os.IsNotExist(err)
}

// fcWaitTapsGone waits up to d until the host has none of the taps. A tap goes
// away with the network namespace of its VM, some time after the VMM exits.
func fcWaitTapsGone(taps map[string]bool, d time.Duration) {
	deadline := time.Now().Add(d)

	for tap := range taps {
		for fcTapExists(tap) {
			if time.Now().After(deadline) {
				log.Warn("tap %v of a firecracker VM still exists after %v", tap, d)
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
}

// fcNukePorts removes the Open vSwitch ports that have the name of a minimega
// tap and no network device, except the names in keep. A new tap with the name
// of such a port cannot be added in a batch. It keeps host taps and tunnels,
// which can work without a device of that name in this network namespace. It
// returns the number of ports that it removed.
func fcNukePorts(keep map[string]bool) int {
	ports, err := nukePorts()
	if err != nil {
		log.Warn("unable to remove leftover tap ports: %v", err)
		return 0
	}

	var stale []string
	for _, p := range ports {
		if fcTapNameRE.MatchString(p) && !keep[p] && !fcTapExists(p) {
			stale = append(stale, p)
		}
	}
	if len(stale) == 0 {
		return 0
	}

	log.Info("removing %v Open vSwitch ports of taps that do not exist", len(stale))
	if err := nukeDelPorts(stale); err != nil {
		log.Error("unable to remove leftover tap ports: %v", err)
		return 0
	}

	return len(stale)
}

// fcNukeProcs returns the PIDs of the Firecracker and jailer processes of
// this instance in the proc filesystem at root.
func fcNukeProcs(root, jailDir, parent string) []int {
	entries, err := os.ReadDir(root)
	if err != nil {
		log.Error("unable to find firecracker processes: %v", err)
		return nil
	}

	self := os.Getpid()

	var res []int
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == self {
			continue
		}

		if fcNukeMatch(filepath.Join(root, e.Name()), jailDir, parent) {
			res = append(res, pid)
		}
	}

	return res
}

// fcNukeMatch is true for a process in a parent cgroup or below it, a
// jailer with the jail directory or the parent cgroup in its arguments, or a
// process whose binary is in the jail directory. p is the proc directory of
// the process.
func fcNukeMatch(p, jailDir, parent string) bool {
	if fcNukeOtherNS(p) {
		return false
	}

	if _, ok := fcNukeCgroupBase(p, parent); ok {
		return true
	}

	if data, err := os.ReadFile(filepath.Join(p, "cmdline")); err == nil {
		args := strings.Split(string(data), "\x00")
		for i := 0; i+1 < len(args); i++ {
			switch {
			case args[i] == "--chroot-base-dir" && filepath.Clean(args[i+1]) == jailDir:
				return true
			case args[i] == "--parent-cgroup" && filepath.Base(args[i+1]) == parent:
				return true
			}
		}
	}

	if exe, err := os.Readlink(filepath.Join(p, "exe")); err == nil && strings.HasPrefix(exe, jailDir+"/") {
		return true
	}

	return false
}

// fcNukeOtherNS is true for a process in a PID or cgroup namespace that is not
// the one of minimega. It belongs to a minimega in a Docker container, which
// has the same instance name when it has the same -base.
func fcNukeOtherNS(p string) bool {
	for _, ns := range []string{"pid", "cgroup"} {
		own, err := os.Readlink(filepath.Join(filepath.Dir(p), "self", "ns", ns))
		if err != nil {
			continue
		}
		if other, err := os.Readlink(filepath.Join(p, "ns", ns)); err == nil && other != own {
			return true
		}
	}

	return false
}

// fcNukeCgroupBase returns the cgroup that holds the parent cgroup of a
// process, and false when the process is not in a parent cgroup or below it.
func fcNukeCgroupBase(p, parent string) (string, bool) {
	data, err := os.ReadFile(filepath.Join(p, "cgroup"))
	if err != nil {
		return "", false
	}

	for _, line := range strings.Split(string(data), "\n") {
		parts := strings.SplitN(line, ":", 3)
		if len(parts) != 3 {
			continue
		}
		if base, _, ok := strings.Cut(parts[2]+"/", "/"+parent+"/"); ok {
			return base, true
		}
	}

	return "", false
}

// fcNukeWait waits up to d for the processes to exit.
func fcNukeWait(root string, pids []int, d time.Duration) {
	deadline := time.Now().Add(d)

	for _, pid := range pids {
		for !fcProcGone(root, pid) {
			if time.Now().After(deadline) {
				log.Warn("firecracker process %v did not exit after %v", pid, d)
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
}

// fcProcGone is true when the process does not exist, or when it is a zombie
// with no other threads. The main thread of a killed process can be a zombie
// while other threads still exit and hold the files of the process open.
func fcProcGone(root string, pid int) bool {
	data, err := os.ReadFile(filepath.Join(root, strconv.Itoa(pid), "stat"))
	if err != nil {
		return true
	}

	// The fields after the name: the state is the first, num_threads the 18th.
	s := string(data)
	f := strings.Fields(s[strings.LastIndexByte(s, ')')+1:])
	if len(f) < 18 || (f[0] != "Z" && f[0] != "X") {
		return false
	}

	return f[17] == "0" || f[17] == "1"
}

// fcNukeUnmount unmounts the mounts below each directory, deepest first. It
// does not unmount a directory itself. It returns the number of unmounts.
func fcNukeUnmount(dirs ...string) int {
	data, err := os.ReadFile(fcMountinfoPath)
	if err != nil {
		log.Error("read mounts: %v", err)
		return 0
	}

	n := 0
	for _, d := range dirs {
		for _, m := range fcMountsUnder(string(data), d) {
			if m != filepath.Clean(d) && fcNukeMount(m) {
				n++
			}
		}
	}

	return n
}

// fcNukeMount unmounts m. It returns true when it unmounted it.
func fcNukeMount(m string) bool {
	log.Info("unmounting %v", m)

	err := nukeUnmount(m)
	if err != nil && err != unix.EINVAL && err != unix.ENOENT {
		log.Error("unmount %v: %v", m, err)
	}

	return err == nil
}

// fcNukeInjects unmounts the guest filesystems that an interrupted vm config
// inject left at <base>/fc-inject-*, and removes the empty directories. It
// returns the number of unmounts and removed directories.
func fcNukeInjects(base string) int {
	entries, err := os.ReadDir(base)
	if err != nil {
		log.Debug("unable to list %v: %v", base, err)
		return 0
	}

	data, err := os.ReadFile(fcMountinfoPath)
	if err != nil {
		log.Error("read mounts: %v", err)
		return 0
	}

	n := 0
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), fcInjectPrefix) {
			continue
		}

		p := filepath.Join(base, e.Name())
		for _, m := range fcMountsUnder(string(data), p) {
			if fcNukeMount(m) {
				n++
			}
		}

		// not RemoveAll, which would delete the files of a guest that is still mounted
		log.Info("removing %v", p)
		if err := os.Remove(p); err != nil {
			log.Error("remove %v: %v", p, err)
			continue
		}
		n++
	}

	return n
}

// fcNukeDM removes the device-mapper targets with names that start with
// prefix. It returns the number of targets that it removed.
func fcNukeDM(prefix string) int {
	out, err := nukeRunCmd("dmsetup", "ls")
	if err != nil {
		log.Debug("dmsetup ls: %v: %v", err, strings.TrimSpace(out))
		return 0
	}

	n := 0
	for _, name := range fcNukeDMNames(out, prefix) {
		log.Info("removing device-mapper target: %v", name)
		// udev can open a target for a moment after its last user closes it.
		if out, err := nukeRunCmd("dmsetup", "remove", "--retry", name); err != nil {
			log.Error("dmsetup remove %v: %v: %v", name, err, strings.TrimSpace(out))
			continue
		}
		n++
	}

	return n
}

// fcNukeDMNames returns the target names in the output of dmsetup ls that start
// with prefix.
func fcNukeDMNames(out, prefix string) []string {
	var res []string
	for _, line := range strings.Split(out, "\n") {
		if f := strings.Fields(line); len(f) > 0 && strings.HasPrefix(f[0], prefix) {
			res = append(res, f[0])
		}
	}

	return res
}

// fcNukeDMName returns the name of the device-mapper target with the device
// node dev, such as /dev/dm-1 or /dev/mapper/<name>, or an empty string for
// other paths. sysBlock is the /sys/block directory.
func fcNukeDMName(sysBlock, dev string) string {
	switch filepath.Dir(dev) {
	case "/dev/mapper":
		return filepath.Base(dev)
	case "/dev":
		data, err := os.ReadFile(filepath.Join(sysBlock, filepath.Base(dev), "dm", "name"))
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(data))
	}

	return ""
}

// fcNukeLoops detaches the loop devices whose backing file matches. sysBlock
// is the /sys/block directory. It returns the number of loop devices that it
// detached.
func fcNukeLoops(sysBlock string, match func(string) bool) int {
	entries, err := os.ReadDir(sysBlock)
	if err != nil {
		log.Debug("unable to list loop devices: %v", err)
		return 0
	}

	n := 0
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), "loop") {
			continue
		}

		data, err := os.ReadFile(filepath.Join(sysBlock, e.Name(), "loop", "backing_file"))
		if err != nil {
			continue
		}

		f := strings.TrimSuffix(strings.TrimSpace(string(data)), " (deleted)")
		if !match(f) {
			continue
		}

		dev := "/dev/" + e.Name()
		log.Info("detaching loop device %v: %v", dev, f)
		if out, err := nukeRunCmd("losetup", "-d", dev); err != nil {
			log.Error("losetup -d %v: %v: %v", dev, err, strings.TrimSpace(out))
			continue
		}
		n++
	}

	return n
}

// nukeRemoveNetns detaches the nsfs bind mount of a named network namespace
// and removes its file.
var nukeRemoveNetns = func(dir, name string) error {
	p := filepath.Join(dir, name)
	if err := unix.Unmount(p, unix.MNT_DETACH); err != nil && err != unix.EINVAL && err != unix.ENOENT {
		return fmt.Errorf("unmount netns %v: %v", p, err)
	}
	if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove netns %v: %v", p, err)
	}
	return nil
}

// fcNukeNetns removes the network namespaces in dir with names that start
// with prefix. It returns the number of namespaces that it removed.
func fcNukeNetns(dir, prefix string) int {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}

	n := 0
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), prefix) {
			continue
		}

		log.Info("removing netns: %v", e.Name())
		if err := nukeRemoveNetns(dir, e.Name()); err != nil {
			log.Error("%v", err)
			continue
		}
		n++
	}

	return n
}

// fcNukeCgroups removes the VM cgroups below the parent cgroup in each base,
// and the parent itself. On cgroup v1, each controller hierarchy has a parent.
// It returns the number of cgroups that it removed.
func fcNukeCgroups(bases []string, parent string, version int) int {
	if version != 2 {
		entries, err := os.ReadDir(fcCgroupRoot)
		if err != nil {
			return 0
		}

		bases = nil
		for _, e := range entries {
			bases = append(bases, filepath.Join(fcCgroupRoot, e.Name()))
		}
	}

	n := 0
	rmdir := func(d string) {
		log.Info("removing cgroup %v", d)
		if err := fcRmdirRetry(d); err != nil {
			log.Error("remove cgroup %v: %v", d, err)
			return
		}
		n++
	}

	slices.Sort(bases)
	for _, base := range slices.Compact(bases) {
		d := filepath.Join(base, parent)
		entries, err := os.ReadDir(d)
		if err != nil {
			continue
		}

		for _, e := range entries {
			if e.IsDir() {
				rmdir(filepath.Join(d, e.Name()))
			}
		}
		rmdir(d)
	}

	return n
}

// fcNukeDir removes the entries of dir. It keeps an entry that has a mount
// below it. It returns the number of entries that it removed.
func fcNukeDir(dir string) int {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}

	data, err := os.ReadFile(fcMountinfoPath)
	if err != nil {
		log.Error("not removing the entries of %v: read mounts: %v", dir, err)
		return 0
	}

	n := 0
	for _, e := range entries {
		p := filepath.Join(dir, e.Name())
		if m := fcMountsUnder(string(data), p); len(m) > 0 {
			log.Error("not removing %v: %v is still mounted", p, m[0])
			continue
		}

		log.Info("removing %v", p)
		if err := os.RemoveAll(p); err != nil {
			log.Error("remove %v: %v", p, err)
			continue
		}
		n++
	}

	return n
}
