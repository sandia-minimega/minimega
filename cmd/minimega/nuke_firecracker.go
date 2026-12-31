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

const fcNukeWaitTime = 5 * time.Second

// fcTapGoneTime is long because a tap goes away with the netns of its VM, and
// the kernel is slow to remove many of them.
const fcTapGoneTime = 30 * time.Second

// fcInjectPrefix names the mount directories that fcInjectPartition makes in
// the base directory.
const fcInjectPrefix = "fc-inject-"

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

// fcNuke removes everything that the Firecracker VMs of this minimega instance
// left on the host, except the image cache. It also leaves the links in -base
// and the OVS ports of the taps, which fcStartupClean removes. It returns the
// number of objects it removed, as do the helpers below that return an int.
func fcNuke() int {
	dir := fcResolve(*f_firecrackerDir)
	jailDir := filepath.Join(dir, "jail")
	vmDir := filepath.Join(dir, "vm")
	prefix := "mm-fc-" + fcInstance + "-"
	parent := fcParentCgroup()

	n := 0

	// An earlier minimega may have used another cgroup base (as a service, for
	// example), so find the base of each process before it exits.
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

	// Order matters: the loop device of an inject keeps the device-mapper
	// target busy, and the target keeps the loop devices of its files busy.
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

// fcStartupClean removes the Firecracker state left by an earlier minimega
// with the same -base and -firecracker-dir: everything that fcNuke removes,
// the links to the instance directories, and the Open vSwitch ports of the
// taps. The rest of the base directory is kept.
func fcStartupClean() {
	dir := fcResolve(*f_firecrackerDir)
	_, err := os.Stat(dir)
	if err != nil {
		if !os.IsNotExist(err) {
			log.Warn("unable to remove leftover firecracker state: %v", err)
		}

		// fcResolve cannot resolve a missing path, so resolve its parent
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

	// -recover takes back the taps of the VMs still in the base directory
	var keep map[string]bool
	if *f_recover {
		keep = fcTapsIn(*f_base)
	}
	fcWaitTapsGone(taps, fcTapGoneTime)
	n += fcNukePorts(keep)

	if n > 0 {
		log.Info("removed %v leftover firecracker objects from %v and %v", n, *f_base, dir)
	} else {
		log.Debug("no leftover firecracker state in %v and %v", *f_base, dir)
	}
}

// fcNukeAliases removes the namespaces/<namespace>/<UUID> links to the <ID>
// links that fcNukeBaseLinks removes, so it must run first. A later VM can get
// the same ID, so recovery must not find these links.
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

// fcTapsIn returns the tap names in the taps file of each instance directory
// in dir.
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

func fcTapExists(tap string) bool {
	_, err := os.Lstat(filepath.Join(nukeSysNet, tap))
	return !os.IsNotExist(err)
}

func fcWaitTapsGone(taps map[string]bool, d time.Duration) {
	deadline := time.Now().Add(d)

	for tap := range taps {
		for fcTapExists(tap) {
			if time.Now().After(deadline) {
				log.Warn("firecracker tap %v still exists after %v", tap, d)
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
}

// fcNukePorts removes the Open vSwitch ports that are named like a minimega tap
// but have no network device, except the names in keep. Such a port stops a new
// tap of the same name from being added in a batch. Host taps and tunnels are
// kept, because they can work without a device of that name in this network
// namespace.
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

	log.Info("removing %v ovs ports of taps that no longer exist", len(stale))
	if err := nukeDelPorts(stale); err != nil {
		log.Error("unable to remove leftover tap ports: %v", err)
		return 0
	}

	return len(stale)
}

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

// fcNukeMatch is true for a Firecracker or jailer process of this instance. p
// is the proc directory of the process.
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

// fcNukeOtherNS is true for a process that is not in the PID or cgroup
// namespace of minimega. It belongs to a minimega in a Docker container, which
// has the same instance name if it uses the same -base.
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
// process, and false when the process is not in or below a parent cgroup.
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

// fcProcGone is true when the process does not exist, or is a zombie with no
// other threads. The main thread of a killed process can be a zombie while its
// other threads are still exiting and hold its files open.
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

// fcNukeUnmount unmounts everything mounted below each directory, deepest
// first, but not the directories themselves.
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

func fcNukeMount(m string) bool {
	log.Info("unmounting %v", m)

	err := nukeUnmount(m)
	if err != nil && err != unix.EINVAL && err != unix.ENOENT {
		log.Error("unmount %v: %v", m, err)
	}

	return err == nil
}

// fcNukeInjects unmounts the guest filesystems that an interrupted vm config
// inject left at <base>/fc-inject-*, and removes the empty directories.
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

func fcNukeDM(prefix string) int {
	out, err := nukeRunCmd("dmsetup", "ls")
	if err != nil {
		log.Debug("dmsetup ls: %v: %v", err, strings.TrimSpace(out))
		return 0
	}

	n := 0
	for _, name := range fcNukeDMNames(out, prefix) {
		log.Info("removing device-mapper target: %v", name)
		// udev can briefly hold a target open after its last user closes it
		if out, err := nukeRunCmd("dmsetup", "remove", "--retry", name); err != nil {
			log.Error("dmsetup remove %v: %v: %v", name, err, strings.TrimSpace(out))
			continue
		}
		n++
	}

	return n
}

func fcNukeDMNames(out, prefix string) []string {
	var res []string
	for _, line := range strings.Split(out, "\n") {
		if f := strings.Fields(line); len(f) > 0 && strings.HasPrefix(f[0], prefix) {
			res = append(res, f[0])
		}
	}

	return res
}

// fcNukeDMName returns the name of the device-mapper target at dev (/dev/dm-1
// or /dev/mapper/<name>), or an empty string for other paths.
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

// fcNukeLoops detaches the loop devices whose backing file matches.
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
// then the parent itself. On cgroup v1, each controller hierarchy has a parent.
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

// fcNukeDir removes the entries of dir, except those with a mount below them.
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
