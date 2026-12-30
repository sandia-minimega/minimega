// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
	"golang.org/x/sys/unix"
)

// setCgroup points -cgroup at dir for the duration of a test.
func setCgroup(t *testing.T, dir string) {
	t.Helper()
	original := *f_cgroup
	t.Cleanup(func() { *f_cgroup = original })
	*f_cgroup = dir
}

func TestCgroupDirsV1(t *testing.T) {
	root := t.TempDir()
	setCgroup(t, root)

	if cgroupUnified() {
		t.Fatal("a temporary directory is not a cgroup v2")
	}

	if got, want := cgroupDir("freezer", "7"), filepath.Join(root, "freezer", "minimega", "7"); got != want {
		t.Errorf("cgroupDir: got %v, want %v", got, want)
	}

	want := []string{
		filepath.Join(root, "freezer", "minimega"),
		filepath.Join(root, "memory", "minimega"),
		filepath.Join(root, "devices", "minimega"),
		filepath.Join(root, "cpu", "minimega"),
	}
	if got := cgroupDirs(); !reflect.DeepEqual(got, want) {
		t.Errorf("cgroupDirs: got %v, want %v", got, want)
	}
}

func TestCgroupFreezeV1(t *testing.T) {
	root := t.TempDir()
	setCgroup(t, root)

	dir := cgroupDir("freezer", "3")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}

	for freeze, want := range map[bool]string{true: "FROZEN", false: "THAWED"} {
		if err := cgroupFreeze("3", freeze); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(filepath.Join(dir, "freezer.state"))
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != want {
			t.Errorf("freeze %v: got %q, want %q", freeze, got, want)
		}
	}
}

// TestContainerInitError checks that every launch gets the reason for a failed
// cgroup setup, not only the first.
func TestContainerInitError(t *testing.T) {
	once, success, initErr := containerInitOnce, containerInitSuccess, containerInitErr
	t.Cleanup(func() { containerInitOnce, containerInitSuccess, containerInitErr = once, success, initErr })
	containerInitOnce, containerInitSuccess, containerInitErr = false, false, nil

	// no cgroup can be made below a file
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0644); err != nil {
		t.Fatal(err)
	}
	setCgroup(t, file)

	first := containerInit()
	if first == nil || containerInitSuccess {
		t.Fatalf("containerInit below a file: got %v, want an error", first)
	}
	if again := containerInit(); again != first {
		t.Errorf("second containerInit: got %v, want %v", again, first)
	}
}

// TestContainerShimReady checks that a launch fails, and does not freeze the
// cgroup of the VM, when the container shim exits before its setup is done.
func TestContainerShimReady(t *testing.T) {
	for script, ready := range map[string]bool{
		"printf x >&3": true,
		"exit 1":       false,
	} {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}

		cmd := exec.Command("sh", "-c", script)
		cmd.ExtraFiles = []*os.File{w}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		w.Close()

		err = containerShimReady(r)
		closeErr := r.Close()
		cmd.Wait()

		if ready && err != nil {
			t.Errorf("%v: got %v, want ready", script, err)
		} else if !ready && err == nil {
			t.Errorf("%v: got ready, want an error", script)
		}
		if !errors.Is(closeErr, os.ErrClosed) {
			t.Errorf("%v: containerShimReady did not close the pipe", script)
		}
	}
}

// containerShimExitEnv makes the test binary exit at once. launch runs
// /proc/self/exe as the container shim, so the test binary is then a shim that
// fails its setup.
const containerShimExitEnv = "MINIMEGA_TEST_SHIM_EXIT"

func init() {
	if os.Getenv(containerShimExitEnv) != "" {
		os.Exit(1)
	}
}

// setContainerInit makes containerInit return err, as if it ran before.
func setContainerInit(t *testing.T, err error) {
	t.Helper()
	once, success, initErr := containerInitOnce, containerInitSuccess, containerInitErr
	t.Cleanup(func() { containerInitOnce, containerInitSuccess, containerInitErr = once, success, initErr })
	containerInitOnce, containerInitSuccess, containerInitErr = true, err == nil, err
}

// testContainer returns a new container below a temporary -base, locked until
// Launch as every new VM is. Its ID is not the ID of a container of a minimega
// on the host, because the network namespace link of a container has the ID in
// its name.
func testContainer(t *testing.T, snapshot bool) *ContainerVM {
	t.Helper()
	original := *f_base
	t.Cleanup(func() { *f_base = original })
	*f_base = t.TempDir()

	config := NewVMConfig()
	config.FilesystemPath = t.TempDir()
	config.Snapshot = snapshot
	vm, err := NewContainer("", DefaultNamespace, config)
	if err != nil {
		t.Fatal(err)
	}
	vm.ID = 1<<20 + os.Getpid()
	vm.instancePath = filepath.Join(*f_base, strconv.Itoa(vm.ID))

	return vm
}

// TestContainerLaunchCgroupError checks that vm flush removes a container that
// failed to launch because cgroup setup failed.
func TestContainerLaunchCgroupError(t *testing.T) {
	for _, snapshot := range []bool{false, true} {
		t.Run(fmt.Sprintf("snapshot=%v", snapshot), func(t *testing.T) {
			if snapshot && os.Geteuid() != 0 {
				t.Skip("needs root to mount an overlay")
			}

			setContainerInit(t, errors.New("no cgroups"))
			vm := testContainer(t, snapshot)
			if snapshot {
				t.Cleanup(func() { unix.Unmount(vm.path("fs"), 0) })
			}

			err := vm.Launch()
			if snapshot && err != nil && strings.Contains(err.Error(), "overlayMount") {
				t.Skipf("unable to mount an overlay: %v", err)
			}
			if err == nil || !strings.Contains(err.Error(), "no cgroups") || vm.State != VM_ERROR {
				t.Fatalf("launch: got %v and state %v, want the cgroup error", err, vm.State)
			}
			if mounts, err := os.ReadFile("/proc/self/mounts"); err != nil {
				t.Fatal(err)
			} else if strings.Contains(string(mounts), fmt.Sprintf("megamount_%v ", vm.ID)) {
				t.Error("the overlay is mounted after the cgroup error")
			}

			if err := vm.Flush(); err != nil {
				t.Fatalf("flush: %v", err)
			}
			if _, err := os.Stat(vm.instancePath); !os.IsNotExist(err) {
				t.Errorf("instance directory: got %v, want it removed", err)
			}
		})
	}
}

// TestContainerFlushAfterOverlayError checks that vm flush removes a container
// that failed to launch because its overlay did not mount.
func TestContainerFlushAfterOverlayError(t *testing.T) {
	for name, filesystem := range map[string]func(*testing.T) string{
		"missing filesystem": func(t *testing.T) string {
			return filepath.Join(t.TempDir(), "missing")
		},
		// the lower directory of an overlay cannot be a file
		"filesystem is a file": func(t *testing.T) string {
			file := filepath.Join(t.TempDir(), "file")
			if err := os.WriteFile(file, nil, 0644); err != nil {
				t.Fatal(err)
			}
			return file
		},
	} {
		t.Run(name, func(t *testing.T) {
			setContainerInit(t, nil)
			vm := testContainer(t, true)
			vm.FilesystemPath = filesystem(t)

			err := vm.Launch()
			if err == nil || !strings.Contains(err.Error(), "overlayMount") || vm.State != VM_ERROR {
				t.Fatalf("launch: got %v and state %v, want the overlay error", err, vm.State)
			}

			if err := vm.Flush(); err != nil {
				t.Fatalf("flush: %v", err)
			}
			if _, err := os.Stat(vm.instancePath); !os.IsNotExist(err) {
				t.Errorf("instance directory: got %v, want it removed", err)
			}
		})
	}
}

// TestContainerOverlayUnmountNoOverlay checks that overlayUnmount does nothing
// for a container that has no overlay mount, as after a failed launch.
func TestContainerOverlayUnmountNoOverlay(t *testing.T) {
	vm := testContainer(t, false)
	vm.effectivePath = vm.FilesystemPath

	if err := vm.overlayUnmount(); err != nil {
		t.Errorf("overlayUnmount without an overlay: %v", err)
	}
}

// TestContainerUnlinkNetnsError checks that unlinkNetns keeps the name of a
// link that it cannot remove, and removes the link when it can.
func TestContainerUnlinkNetnsError(t *testing.T) {
	original := containerNetnsDir
	t.Cleanup(func() { containerNetnsDir = original })
	containerNetnsDir = t.TempDir()

	vm := testContainer(t, false)
	vm.netns = fmt.Sprintf("meganet_%v", vm.ID)

	// a directory that is not empty cannot be removed
	link := filepath.Join(containerNetnsDir, vm.netns)
	if err := os.MkdirAll(filepath.Join(link, "file"), 0755); err != nil {
		t.Fatal(err)
	}

	if err := vm.unlinkNetns(); err == nil {
		t.Error("unlinkNetns of a link that it cannot remove: got no error")
	}
	if vm.netns == "" {
		t.Fatal("unlinkNetns forgot the name of a link that it did not remove")
	}

	if err := os.Remove(filepath.Join(link, "file")); err != nil {
		t.Fatal(err)
	}
	if err := vm.unlinkNetns(); err != nil {
		t.Errorf("second unlinkNetns: %v", err)
	}
	if _, err := os.Lstat(link); !os.IsNotExist(err) {
		t.Errorf("link after the second unlinkNetns: got %v, want it removed", err)
	}
	if vm.netns != "" {
		t.Errorf("name after the link is removed: got %q, want none", vm.netns)
	}
}

// TestContainerNetnsLink checks the link to the network namespace of a
// container: a launch replaces a link that has no target, and it keeps the
// link of a container that still runs, also in its cleanup. The cleanup
// succeeds when the nuke command removed the link first.
func TestContainerNetnsLink(t *testing.T) {
	original := containerNetnsDir
	t.Cleanup(func() { containerNetnsDir = original })

	self := fmt.Sprintf("/proc/%d/ns/net", os.Getpid())

	for _, tt := range []struct {
		name  string
		old   string // target of a link that exists before the launch
		keep  bool   // the launch must fail and keep the link
		nuked bool   // the link is removed before the cleanup
	}{
		{name: "no link"},
		{name: "link without a target", old: "/proc/0/ns/net"},
		{name: "link of a running container", old: "/proc/self/ns/net", keep: true},
		{name: "link that nuke removed", nuked: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			containerNetnsDir = t.TempDir()

			vm := testContainer(t, false)
			vm.Pid = os.Getpid()
			link := filepath.Join(containerNetnsDir, fmt.Sprintf("meganet_%v", vm.ID))

			if tt.old != "" {
				if err := os.Symlink(tt.old, link); err != nil {
					t.Fatal(err)
				}
			}

			err := vm.symlinkNetns()
			if tt.keep {
				if err == nil || !strings.Contains(err.Error(), "nuke") {
					t.Errorf("symlinkNetns: got %v, want an error that names nuke", err)
				}
			} else if err != nil {
				t.Fatalf("symlinkNetns: %v", err)
			}

			want := self
			if tt.keep {
				want = tt.old
			}
			if got, err := os.Readlink(link); err != nil || got != want {
				t.Errorf("link after the launch: got %q, %v, want %q", got, err, want)
			}

			if tt.nuked {
				if err := os.Remove(link); err != nil {
					t.Fatal(err)
				}
			}

			// the cleanup of the launch
			if err := vm.unlinkNetns(); err != nil {
				t.Errorf("unlinkNetns: %v", err)
			}
			if vm.netns != "" {
				t.Errorf("name after the cleanup: got %q, want none", vm.netns)
			}
			if _, err := os.Lstat(link); tt.keep && err != nil {
				t.Errorf("the cleanup removed the link of the other container: %v", err)
			} else if !tt.keep && !os.IsNotExist(err) {
				t.Errorf("link after the cleanup: got %v, want it removed", err)
			}

			// a second cleanup has no link to remove, and keeps the directory
			if err := vm.unlinkNetns(); err != nil {
				t.Errorf("second unlinkNetns: %v", err)
			}
			if _, err := os.Stat(containerNetnsDir); err != nil {
				t.Errorf("directory of the links: %v", err)
			}
		})
	}
}

// syncBuffer is a log output that more than one goroutine can write.
type syncBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

// TestContainerTeardown checks that containerTeardown removes the minimega
// cgroups, logs no error for a cgroup that is gone, as after the nuke command,
// and logs an error for a cgroup that it cannot remove.
func TestContainerTeardown(t *testing.T) {
	success := containerInitSuccess
	t.Cleanup(func() { containerInitSuccess = success })
	containerInitSuccess = true

	// a directory that is not a cgroup v2 mount has the cgroup v1 layout
	root := t.TempDir()
	setCgroup(t, root)

	var logs syncBuffer
	log.AddLogger("teardown-test", &logs, log.ERROR, false)
	t.Cleanup(func() { log.DelLogger("teardown-test") })

	// all the cgroups are gone
	containerTeardown()
	if got := logs.String(); strings.Contains(got, root) {
		t.Errorf("teardown without cgroups logged an error: %v", got)
	}

	empty := filepath.Join(root, "freezer", "minimega")
	busy := filepath.Join(root, "memory", "minimega")
	for _, d := range []string{empty, filepath.Join(busy, "0")} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatal(err)
		}
	}

	containerTeardown()
	if _, err := os.Stat(empty); !os.IsNotExist(err) {
		t.Errorf("empty cgroup: got %v, want it removed", err)
	}
	if got := logs.String(); !strings.Contains(got, busy) {
		t.Errorf("teardown did not log the cgroup that it cannot remove: %q", got)
	} else if strings.Contains(got, empty) || strings.Contains(got, filepath.Join(root, "cpu")) {
		t.Errorf("teardown logged an error for a cgroup that is gone: %q", got)
	}
}

// TestContainerNukeWalker checks that the nuke command thaws the cgroup of a
// container and kills each process in its cgroup.procs file, which cgroup v1
// and cgroup v2 both have.
func TestContainerNukeWalker(t *testing.T) {
	// a directory that is not a cgroup v2 mount has the cgroup v1 layout
	setCgroup(t, t.TempDir())

	sleep := exec.Command("sleep", "60")
	if err := sleep.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() {
		sleep.Wait()
		close(exited)
	}()
	defer func() {
		sleep.Process.Kill()
		<-exited
	}()

	dir := cgroupDir("freezer", "5")
	fakeCgroup(t, dir, "cgroup.procs", strconv.Itoa(sleep.Process.Pid)+"\n")
	fakeCgroup(t, dir, "freezer.state", "FROZEN")

	if err := filepath.Walk(cgroupDir("freezer"), containerNukeWalker); err != nil {
		t.Fatal(err)
	}

	select {
	case <-exited:
	case <-time.After(10 * time.Second):
		t.Fatalf("process %v in cgroup.procs: still running, want it killed", sleep.Process.Pid)
	}
	if ws, ok := sleep.ProcessState.Sys().(syscall.WaitStatus); !ok || !ws.Signaled() || ws.Signal() != syscall.SIGKILL {
		t.Errorf("process %v: got %v, want it killed", sleep.Process.Pid, sleep.ProcessState)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "freezer.state")); err != nil || string(got) != "THAWED" {
		t.Errorf("freezer.state: got %q, %v, want THAWED", got, err)
	}
}

// TestContainerLaunchShimExit checks that a launch whose container shim exits
// during setup reaps the shim, closes the console of the container, and
// removes the empty cgroups of the VM.
// It needs root.
func TestContainerLaunchShimExit(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}

	setContainerInit(t, nil)
	t.Setenv(containerShimExitEnv, "1")
	vm := testContainer(t, false)

	original := containerNetnsDir
	t.Cleanup(func() { containerNetnsDir = original })
	containerNetnsDir = t.TempDir()

	// a directory that is not a cgroup v2 mount has the cgroup v1 layout. The
	// empty cgroups stand for those that the shim made, and the one with a
	// file for a cgroup with processes.
	setCgroup(t, t.TempDir())
	busy := cgroupDir("memory", strconv.Itoa(vm.ID))
	for _, d := range cgroupDirs(strconv.Itoa(vm.ID)) {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(busy, "cgroup.procs"), nil, 0644); err != nil {
		t.Fatal(err)
	}

	err := vm.Launch()
	// only the namespaces of the shim may fail in a container without privileges
	var pathErr *os.PathError
	if errors.As(err, &pathErr) && pathErr.Op == "fork/exec" &&
		(errors.Is(err, unix.EPERM) || errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOSPC)) {
		t.Skipf("unable to create the namespaces of a container: %v", err)
	}
	if err == nil || !strings.Contains(err.Error(), "container shim exited") {
		t.Fatalf("launch: got %v, want the shim error", err)
	}

	for _, d := range cgroupDirs(strconv.Itoa(vm.ID)) {
		if _, err := os.Stat(d); d == busy && err != nil {
			t.Errorf("cgroup with processes %v: got %v, want it kept", d, err)
		} else if d != busy && !os.IsNotExist(err) {
			t.Errorf("empty cgroup %v: got %v, want it removed", d, err)
		}
	}

	if _, err := os.Stat(fmt.Sprintf("/proc/%d", vm.Pid)); !os.IsNotExist(err) {
		t.Errorf("shim %d: got %v, want it reaped", vm.Pid, err)
	}
	if _, err := os.Stat(vm.path("console")); !os.IsNotExist(err) {
		t.Errorf("console socket: got %v, want it removed", err)
	}
	if vm.ConsolePort == 0 {
		t.Error("the launch did not open a console port")
	} else if c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", vm.ConsolePort)); err == nil {
		c.Close()
		t.Errorf("console port %d accepts connections", vm.ConsolePort)
	}
}

// threadCapabilities returns the effective and the bounding capabilities in a
// status file of /proc.
func threadCapabilities(path string) (eff, bnd uint64, err error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, 0, err
	}

	for _, line := range strings.Split(string(b), "\n") {
		name, value, _ := strings.Cut(line, ":")
		var p *uint64
		switch name {
		case "CapEff":
			p = &eff
		case "CapBnd":
			p = &bnd
		default:
			continue
		}
		if *p, err = strconv.ParseUint(strings.TrimSpace(value), 16, 64); err != nil {
			return 0, 0, fmt.Errorf("%v: %v", path, err)
		}
	}

	return eff, bnd, nil
}

// TestContainerSetCapabilities checks that containerSetCapabilities sets the
// capabilities of the calling thread, on which the container shim execs init,
// and not those of the main thread. It needs root.
func TestContainerSetCapabilities(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}

	mainStatus := fmt.Sprintf("/proc/self/task/%d/status", os.Getpid())
	before, _, err := threadCapabilities(mainStatus)
	if err != nil {
		t.Fatal(err)
	}
	if before&DEFAULT_CAPS != DEFAULT_CAPS {
		t.Skipf("needs the capabilities of a container: CapEff %x", before)
	}

	type result struct {
		tid      int
		err      error
		eff, bnd uint64
	}
	res := make(chan result, 1)
	// drop does not unlock its thread, so the thread ends with the goroutine
	drop := func() {
		runtime.LockOSThread()
		r := result{tid: unix.Gettid(), err: containerSetCapabilities()}
		if r.err == nil {
			r.eff, r.bnd, r.err = threadCapabilities("/proc/thread-self/status")
		}
		res <- r
	}
	go func() {
		runtime.LockOSThread()
		if unix.Gettid() != os.Getpid() {
			drop()
			return
		}
		// the main thread does not end with a goroutine: hold it while drop
		// runs on another thread
		defer runtime.UnlockOSThread()
		done := make(chan struct{})
		go func() {
			defer close(done)
			drop()
		}()
		<-done
	}()
	r := <-res

	if r.tid == os.Getpid() {
		t.Fatal("containerSetCapabilities ran on the main thread")
	}
	if r.err != nil {
		t.Fatalf("containerSetCapabilities on thread %v: %v", r.tid, r.err)
	}
	if r.eff != DEFAULT_CAPS {
		t.Errorf("CapEff of the thread: got %x, want %x", r.eff, DEFAULT_CAPS)
	}
	// only CAP_SETPCAP may drop from the bounding set, and the kernel may know
	// more capabilities than minimega
	if known := uint64(1)<<(CAP_LAST_CAP+1) - 1; before&CAP_SETPCAP != 0 && r.bnd&known != DEFAULT_CAPS {
		t.Errorf("CapBnd of the thread: got %x, want %x", r.bnd&known, DEFAULT_CAPS)
	}

	if after, _, err := threadCapabilities(mainStatus); err != nil {
		t.Error(err)
	} else if after != before {
		t.Errorf("CapEff of the main thread: got %x, want %x", after, before)
	}
}

// TestContainerCleanCgroupDirs checks that the cleanup of old cgroups removes
// empty cgroups below the cgroup of a VM before the cgroup of the VM, and keeps
// a cgroup v2 with processes and the cgroups above it.
func TestContainerCleanCgroupDirs(t *testing.T) {
	// a directory that is not a cgroup v2 mount has the cgroup v1 layout
	root := t.TempDir()
	setCgroup(t, root)

	minimega := cgroupDir("freezer")
	empty := filepath.Join(minimega, "7")
	busy := filepath.Join(minimega, "8")
	for _, d := range []string{
		filepath.Join(empty, "a", "b"),
		filepath.Join(busy, "child"),
		cgroupDir("memory", "9"),
	} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(busy, "cgroup.events"), []byte("populated 1\nfrozen 0\n"), 0644); err != nil {
		t.Fatal(err)
	}

	containerCleanCgroupDirs()

	if _, err := os.Stat(empty); !os.IsNotExist(err) {
		t.Errorf("empty cgroup with children: got %v, want it removed", err)
	}
	if _, err := os.Stat(cgroupDir("memory")); !os.IsNotExist(err) {
		t.Errorf("minimega cgroup without processes: got %v, want it removed", err)
	}
	if _, err := os.Stat(filepath.Join(busy, "child")); err != nil {
		t.Errorf("child of a cgroup with processes: got %v, want it kept", err)
	}
}

func TestCgroupDelegate(t *testing.T) {
	dir := t.TempDir()
	write := func(name, data string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0644); err != nil {
			t.Fatal(err)
		}
	}

	// the memory controller is disabled, or bound to a cgroup v1 hierarchy
	write("cgroup.controllers", "cpuset cpu io pids\n")
	if err := cgroupDelegate(dir, cgroupUnifiedControllers...); err == nil || !strings.Contains(err.Error(), "memory is not available") {
		t.Errorf("missing controller: got %v", err)
	}

	write("cgroup.controllers", "cpuset cpu io memory pids\n")
	if err := cgroupDelegate(dir, cgroupUnifiedControllers...); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "cgroup.subtree_control"))
	if err != nil {
		t.Fatal(err)
	}
	if want := "+cpu +memory"; string(got) != want {
		t.Errorf("subtree_control: got %q, want %q", got, want)
	}
}

// TestCgroupInitUnified runs the cgroup v2 setup on plain files.
func TestCgroupInitUnified(t *testing.T) {
	dir := t.TempDir()
	setCgroup(t, dir)
	write := func(name, data string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0644); err != nil {
			t.Fatal(err)
		}
	}

	// kernels before 5.2 have cgroup v2 without the freezer
	write("cgroup.controllers", "cpu memory\n")
	if err := cgroupInitUnified(); err == nil || !strings.Contains(err.Error(), "Linux 5.2") {
		t.Errorf("no cgroup.freeze: got %v", err)
	}

	write("minimega/cgroup.freeze", "0\n")
	write("minimega/cgroup.controllers", "cpu memory\n")
	if err := cgroupInitUnified(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"cgroup.subtree_control", "minimega/cgroup.subtree_control"} {
		got, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if want := "+cpu +memory"; string(got) != want {
			t.Errorf("%v: got %q, want %q", name, got, want)
		}
	}
}

func TestCgroupUnifiedPath(t *testing.T) {
	for _, c := range []struct {
		in   string
		path string
		ok   bool
	}{
		{"0::/system.slice/minimega.service\n", "/system.slice/minimega.service", true},
		{"12:memory:/user.slice\n1:name=systemd:/user.slice/session-1.scope\n0::/user.slice/session-1.scope\n", "/user.slice/session-1.scope", true},
		{"0::/\n", "/", true},
		// cgroup v1 only
		{"4:memory:/\n1:name=systemd:/init.scope\n", "", false},
	} {
		path, ok := cgroupUnifiedPath(c.in)
		if path != c.path || ok != c.ok {
			t.Errorf("cgroupUnifiedPath(%q): got %q, %v, want %q, %v", c.in, path, ok, c.path, c.ok)
		}
	}
}

// TestCgroupInitUnifiedDelegated runs the cgroup v2 setup in a cgroup that is
// marked as delegated, as systemd does with Delegate=yes, and holds the test.
// It needs root and a cgroup v2 mount.
func TestCgroupInitUnifiedDelegated(t *testing.T) {
	mount := cgroup2Mount()
	if os.Geteuid() != 0 || mount == "" {
		t.Skip("needs root and a cgroup v2 mount")
	}
	b, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		t.Fatal(err)
	}
	own, ok := cgroupUnifiedPath(string(b))
	if !ok {
		t.Skip("not in a cgroup v2")
	}
	setCgroup(t, mount)

	pid := []byte(strconv.Itoa(os.Getpid()))
	root := filepath.Join(mount, fmt.Sprintf("minimega-test-delegated-%d", os.Getpid()))
	if err := os.Mkdir(root, 0755); err != nil {
		t.Skipf("unable to create a cgroup: %v", err)
	}
	t.Cleanup(func() {
		cgroupRoot.Store(nil)
		if err := os.WriteFile(filepath.Join(mount, own, "cgroup.procs"), pid, 0644); err != nil {
			t.Errorf("move the test back to %v: %v", own, err)
		}
		for _, d := range []string{"minimega", "init", ""} {
			if err := cgroupRemove(filepath.Join(root, d)); err != nil && !os.IsNotExist(err) {
				t.Errorf("remove cgroup: %v", err)
			}
		}
	})

	if err := unix.Setxattr(root, "trusted.delegate", []byte("1"), 0); err != nil {
		t.Skipf("unable to mark the cgroup as delegated: %v", err)
	}
	if !cgroupDelegated(root) {
		t.Fatal("cgroupDelegated: got false for trusted.delegate=1")
	}

	// the test is not in the delegated cgroup yet
	if dir, ok := cgroupOwnDelegated(*f_cgroup); ok && dir == root {
		t.Fatalf("cgroupOwnDelegated outside of %v: got %v", root, dir)
	}

	if err := os.WriteFile(filepath.Join(root, "cgroup.procs"), pid, 0644); err != nil {
		t.Fatal(err)
	}
	if dir, ok := cgroupOwnDelegated(*f_cgroup); !ok || dir != root {
		t.Fatalf("cgroupOwnDelegated: got %v, %v, want %v, true", dir, ok, root)
	}

	// a child process of minimega, such as a QEMU, moves too
	sleep := exec.Command("sleep", "60")
	if err := sleep.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		sleep.Process.Kill()
		sleep.Wait()
	}()

	err = cgroupInitUnified()
	// the controllers may be bound to cgroup v1 (a hybrid hierarchy)
	if err != nil && !strings.Contains(err.Error(), "is not available") {
		t.Fatal(err)
	}

	if got := cgroupDir("", "3"); got != filepath.Join(root, "minimega", "3") {
		t.Errorf("cgroupDir: got %v", got)
	}
	procs := func(dir string) []string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(dir, "cgroup.procs"))
		if err != nil {
			t.Fatal(err)
		}
		got := strings.Fields(string(b))
		slices.Sort(got)
		return got
	}
	if got := procs(root); len(got) != 0 {
		t.Errorf("processes left in %v: %v", root, got)
	}
	want := []string{string(pid), strconv.Itoa(sleep.Process.Pid)}
	slices.Sort(want)
	if got := procs(filepath.Join(root, "init")); !reflect.DeepEqual(got, want) {
		t.Errorf("processes in init: got %v, want %v", got, want)
	}

	// a minimega that starts again in init gets the same cgroup, if the
	// controllers are enabled
	if dir, ok := cgroupOwnDelegated(*f_cgroup); err == nil && (!ok || dir != root) {
		t.Errorf("cgroupOwnDelegated in init: got %v, %v, want %v, true", dir, ok, root)
	} else if err != nil && ok {
		t.Errorf("cgroupOwnDelegated in init without the controllers: got %v", dir)
	}

	if err == nil {
		if _, err := os.Stat(filepath.Join(root, "minimega", "cgroup.freeze")); err != nil {
			t.Error(err)
		}
	}
}

// fakeCgroupSelf makes path the cgroup v2 of minimega, below a temporary
// -cgroup, and returns that -cgroup.
func fakeCgroupSelf(t *testing.T, path string) string {
	t.Helper()
	root := t.TempDir()
	setCgroup(t, root)

	self := filepath.Join(t.TempDir(), "cgroup")
	if err := os.WriteFile(self, []byte("0::"+path+"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	original := cgroupSelf
	t.Cleanup(func() { cgroupSelf = original })
	cgroupSelf = self

	return root
}

// fakeCgroup makes dir with a cgroup file name that has data.
func fakeCgroup(t *testing.T, dir, name, data string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0644); err != nil {
		t.Fatal(err)
	}
}

// setDelegated marks dir as delegated with user.delegate, as systemd does.
func setDelegated(t *testing.T, dir string) {
	t.Helper()
	if err := unix.Setxattr(dir, "user.delegate", []byte("1"), 0); err != nil {
		t.Skipf("unable to set user.delegate: %v", err)
	}
}

// TestCgroupOwnDelegated finds the delegated cgroup of minimega on plain files.
func TestCgroupOwnDelegated(t *testing.T) {
	pid := strconv.Itoa(os.Getpid())

	for _, tt := range []struct {
		name      string
		self      string // the cgroup of minimega
		delegated bool   // svc has the attribute
		subtree   string // cgroup.subtree_control of svc
		procs     string // cgroup.procs of self
		want      string // the delegated cgroup, "" for none
	}{
		{"delegated own cgroup", "/svc", true, "", pid, "/svc"},
		{"delegated own cgroup without minimega", "/svc", true, "", "1", ""},
		{"own cgroup that is not delegated", "/svc", false, "", pid, ""},
		{"init of a delegated parent", "/svc/init", true, "cpu memory", pid, "/svc"},
		{"init of a parent that is not delegated", "/svc/init", false, "cpu memory", pid, ""},
		{"init of a delegated parent without the controllers", "/svc/init", true, "cpu", pid, ""},
		{"init without minimega", "/svc/init", true, "cpu memory", "1", ""},
		{"other child of a delegated parent", "/svc/other", true, "cpu memory", pid, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := fakeCgroupSelf(t, tt.self)
			svc := filepath.Join(root, "svc")
			fakeCgroup(t, filepath.Join(root, tt.self), "cgroup.procs", tt.procs+"\n")
			fakeCgroup(t, svc, "cgroup.subtree_control", tt.subtree+"\n")
			if tt.delegated {
				setDelegated(t, svc)
			}

			dir, ok := cgroupOwnDelegated(root)
			if tt.want == "" && ok {
				t.Errorf("cgroupOwnDelegated: got %v, want none", dir)
			} else if want := filepath.Join(root, tt.want); tt.want != "" && (!ok || dir != want) {
				t.Errorf("cgroupOwnDelegated: got %v, %v, want %v, true", dir, ok, want)
			}
		})
	}
}

// TestCgroupNukeRoot checks that the nuke command looks for containers below
// the delegated parent of init before the first launch, as a minimega that
// crashed in that cgroup did, and below the cgroup of the first launch after it.
func TestCgroupNukeRoot(t *testing.T) {
	root := fakeCgroupSelf(t, "/svc/init")
	svc := filepath.Join(root, "svc")
	fakeCgroup(t, filepath.Join(svc, "init"), "cgroup.procs", strconv.Itoa(os.Getpid())+"\n")
	fakeCgroup(t, svc, "cgroup.subtree_control", "cpu memory\n")
	setDelegated(t, svc)

	original := cgroupRoot.Load()
	t.Cleanup(func() { cgroupRoot.Store(original) })

	// the first launch found no delegated cgroup
	setContainerInit(t, nil)
	cgroupRoot.Store(nil)
	cgroupNukeRoot()
	if got := cgroupBase(); got != root {
		t.Errorf("nuke after the first launch: got %v, want %v", got, root)
	}

	containerInitOnce = false
	cgroupNukeRoot()
	if got := cgroupBase(); got != svc {
		t.Errorf("nuke before the first launch: got %v, want %v", got, svc)
	}
}

// TestCgroupInitUnifiedVacateError checks on plain files that the cgroup v2
// setup fails when it cannot move minimega out of its delegated cgroup.
func TestCgroupInitUnifiedVacateError(t *testing.T) {
	root := fakeCgroupSelf(t, "/svc")
	svc := filepath.Join(root, "svc")
	fakeCgroup(t, svc, "cgroup.procs", strconv.Itoa(os.Getpid())+"\n")
	setDelegated(t, svc)

	original := cgroupRoot.Load()
	t.Cleanup(func() { cgroupRoot.Store(original) })

	// no process can be written to a directory
	if err := os.MkdirAll(filepath.Join(svc, "init", "cgroup.procs"), 0755); err != nil {
		t.Fatal(err)
	}

	if err := cgroupInitUnified(); err == nil || !strings.Contains(err.Error(), "move process") {
		t.Errorf("cgroupInitUnified: got %v, want the error of the move", err)
	}
}

func TestParseDeviceRule(t *testing.T) {
	const r, w, m = unix.BPF_DEVCG_ACC_READ, unix.BPF_DEVCG_ACC_WRITE, unix.BPF_DEVCG_ACC_MKNOD

	valid := map[string]deviceRule{
		"c 1:3 rwm":   {Type: unix.BPF_DEVCG_DEV_CHAR, Major: 1, Minor: 3, Access: r | w | m},
		"c 1:1 r":     {Type: unix.BPF_DEVCG_DEV_CHAR, Major: 1, Minor: 1, Access: r},
		"c 136:* rwm": {Type: unix.BPF_DEVCG_DEV_CHAR, Major: 136, Minor: -1, Access: r | w | m},
		"b *:* m":     {Type: unix.BPF_DEVCG_DEV_BLOCK, Major: -1, Minor: -1, Access: m},
		"a *:* rw":    {Major: -1, Minor: -1, Access: r | w},
	}
	for s, want := range valid {
		got, err := parseDeviceRule(s)
		if err != nil {
			t.Errorf("%q: %v", s, err)
		} else if got != want {
			t.Errorf("%q: got %+v, want %+v", s, got, want)
		}
	}

	for _, s := range []string{"", "c 1:3", "x 1:3 rwm", "c 13 rwm", "c 1:-3 rwm", "c one:3 rwm", "c 1:3 rwx"} {
		if _, err := parseDeviceRule(s); err == nil {
			t.Errorf("%q: expected an error", s)
		}
	}

	// every rule that containers use must parse
	for _, s := range containerDevices {
		if _, err := parseDeviceRule(s); err != nil {
			t.Errorf("containerDevices: %v", err)
		}
	}
}

// bpfRun interprets the instructions that cgroupDeviceProgram emits, with
// ctx as the struct bpf_cgroup_dev_ctx in r1, and returns r0.
func bpfRun(t *testing.T, prog []bpfInsn, ctx [3]uint32) uint64 {
	t.Helper()

	var reg [6]uint64
	for pc := 0; pc < len(prog); pc++ {
		in := prog[pc]

		dst, src := in.Regs&0xf, in.Regs>>4
		if bpfRegs(1, 0) != 1 {
			dst, src = src, dst
		}
		if dst > 5 || src > 5 {
			t.Fatalf("instruction %d: unexpected register in %+v", pc, in)
		}

		switch in.Code {
		case bpfLoad:
			if src != 1 || in.Off%4 != 0 || in.Off < 0 || in.Off > 8 {
				t.Fatalf("instruction %d: load outside of the context: %+v", pc, in)
			}
			reg[dst] = uint64(ctx[in.Off/4])
		case bpfAnd:
			reg[dst] = uint64(uint32(reg[dst]) & uint32(in.Imm))
		case bpfRsh:
			reg[dst] = uint64(uint32(reg[dst]) >> uint32(in.Imm))
		case bpfMovReg:
			reg[dst] = uint64(uint32(reg[src]))
		case bpfMov:
			reg[dst] = uint64(int64(in.Imm))
		case bpfJmpNe:
			if in.Off < 0 {
				t.Fatalf("instruction %d: backward jump: %+v", pc, in)
			}
			if reg[dst] != uint64(int64(in.Imm)) {
				pc += int(in.Off)
			}
		case bpfExit:
			return reg[0]
		default:
			t.Fatalf("instruction %d: unexpected %+v", pc, in)
		}
	}

	t.Fatal("program did not exit")
	return 0
}

func TestCgroupDeviceProgram(t *testing.T) {
	const (
		char, block = unix.BPF_DEVCG_DEV_CHAR, unix.BPF_DEVCG_DEV_BLOCK
		r, w, m     = unix.BPF_DEVCG_ACC_READ, unix.BPF_DEVCG_ACC_WRITE, unix.BPF_DEVCG_ACC_MKNOD
	)

	prog, err := cgroupDeviceProgram(containerDevices)
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name         string
		typ, access  uint32
		major, minor uint32
		allow        bool
	}{
		{"read /dev/null", char, r, 1, 3, true},
		{"read and write /dev/null", char, r | w, 1, 3, true},
		{"mknod /dev/null", char, m, 1, 3, true},
		{"write /dev/urandom", char, w, 1, 9, true},
		{"read /dev/mem", char, r, 1, 1, false},
		{"mknod /dev/mem", char, m, 1, 1, true},
		{"mknod and read /dev/mem", char, m | r, 1, 1, false},
		{"read /dev/kmsg", char, r, 1, 11, false},
		{"read /dev/tty1", char, r | w, 4, 1, true},
		{"read /dev/tty2", char, r | w, 4, 2, false},
		{"read /dev/console", char, r | w, 5, 1, true},
		{"write a pty", char, r | w, 136, 42, true},
		{"read /dev/net/tun", char, r | w, 10, 200, true},
		{"read /dev/fuse", char, r | w, 10, 229, false},
		{"read /dev/kvm", char, r | w, 10, 232, false},
		{"read /dev/sda", block, r, 8, 0, false},
		{"write /dev/sda", block, w, 8, 0, false},
		{"mknod /dev/sda", block, m, 8, 0, true},
		{"read a block device with the numbers of /dev/null", block, r, 1, 3, false},
		{"read /dev/loop0", block, r | w, 7, 0, false},
	}
	for _, tt := range tests {
		ctx := [3]uint32{tt.access<<16 | tt.typ, tt.major, tt.minor}
		if got := bpfRun(t, prog, ctx) == 1; got != tt.allow {
			t.Errorf("%v: allowed = %v, want %v", tt.name, got, tt.allow)
		}
	}

	// the first rule that matches everything ends the program
	prog, err = cgroupDeviceProgram([]string{"c 1:3 r", "a *:* rwm", "c 1:5 r"})
	if err != nil {
		t.Fatal(err)
	}
	if got := bpfRun(t, prog, [3]uint32{w<<16 | block, 8, 0}); got != 1 {
		t.Errorf("allow all: got %v", got)
	}
	if allow := prog[len(prog)-2]; allow.Code != bpfMov || allow.Imm != 1 {
		t.Errorf("unreachable instructions after the rule that allows all")
	}

	// no rules deny everything
	prog, err = cgroupDeviceProgram(nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := bpfRun(t, prog, [3]uint32{r<<16 | char, 1, 3}); got != 0 {
		t.Errorf("deny all: got %v", got)
	}

	if _, err := cgroupDeviceProgram([]string{"c 1:3 rwm", "bogus"}); err == nil {
		t.Error("expected an error for an invalid rule")
	}
}

// skipUnprivileged skips a test if err says that it may not use eBPF, as root
// in a container without privileges (a Docker build) may not.
func skipUnprivileged(t *testing.T, err error) {
	t.Helper()
	if errors.Is(err, unix.EPERM) {
		t.Skipf("needs CAP_BPF or CAP_SYS_ADMIN: %v", err)
	}
}

// TestCgroupDeviceProgramLoad checks that the kernel's verifier accepts the
// program. It needs root.
func TestCgroupDeviceProgramLoad(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}

	for name, rules := range map[string][]string{
		"containers": containerDevices,
		"allow all":  {"c 1:3 r", "a *:* rwm", "c 1:5 r"},
		"deny all":   nil,
	} {
		prog, err := cgroupDeviceProgram(rules)
		if err != nil {
			t.Fatal(err)
		}

		fd, err := bpfLoadDeviceProgram(prog)
		if err != nil {
			skipUnprivileged(t, err)
			t.Errorf("%v: %v", name, err)
			continue
		}
		unix.Close(fd)
	}
}

// TestBpfRetryLoad checks that a load is tried again after EAGAIN only.
func TestBpfRetryLoad(t *testing.T) {
	for _, tc := range []struct {
		name      string
		errnos    []unix.Errno // of each call, the last one repeats
		wantCalls int
		wantFd    uintptr
		wantErrno unix.Errno
	}{
		{"EAGAIN once", []unix.Errno{unix.EAGAIN, 0}, 2, 2, 0},
		{"EAGAIN always", []unix.Errno{unix.EAGAIN}, bpfLoadAttempts, 0, unix.EAGAIN},
		{"EPERM", []unix.Errno{unix.EPERM}, 1, 0, unix.EPERM},
	} {
		calls := 0
		fd, errno := bpfRetryLoad(func() (uintptr, unix.Errno) {
			errno := tc.errnos[min(calls, len(tc.errnos)-1)]
			calls++
			if errno != 0 {
				return 0, errno
			}
			return uintptr(calls), 0
		})

		if calls != tc.wantCalls || fd != tc.wantFd || errno != tc.wantErrno {
			t.Errorf("%v: got %v calls, fd %v, errno %v, want %v, %v, %v",
				tc.name, calls, fd, errno, tc.wantCalls, tc.wantFd, tc.wantErrno)
		}
	}
}

// TestCgroupDeviceProgramLoadSignal checks that a load survives signals, which
// stop the kernel's verifier with EAGAIN. It needs root.
func TestCgroupDeviceProgramLoadSignal(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}

	prog, err := cgroupDeviceProgram(containerDevices)
	if err != nil {
		t.Fatal(err)
	}

	// the signals go to one thread, so stay on it
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	load := func() time.Duration {
		t.Helper()
		start := time.Now()
		fd, err := bpfLoadDeviceProgram(prog)
		if err != nil {
			skipUnprivileged(t, err)
			t.Fatal(err)
		}
		unix.Close(fd)
		return time.Since(start)
	}

	// leave time for some loads between two signals, so that a retry can pass
	pause := load()
	for i := 0; i < 5; i++ {
		pause = min(pause, load())
	}
	pause *= 10

	var sent atomic.Int32
	pid, tid := os.Getpid(), unix.Gettid()
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			case <-time.After(pause):
				// the Go runtime ignores a SIGURG that it did not ask for
				if unix.Tgkill(pid, tid, unix.SIGURG) == nil {
					sent.Add(1)
				}
			}
		}
	}()
	defer func() { close(stop); <-done }()

	deadline := time.Now().Add(time.Minute)
	for sent.Load() < 50 {
		if time.Now().After(deadline) {
			t.Fatalf("sent %d signals in one minute, want 50", sent.Load())
		}
		load()
	}
}

// cgroup2Mount returns where a cgroup v2 hierarchy is mounted, if anywhere.
func cgroup2Mount() string {
	b, err := os.ReadFile("/proc/self/mounts")
	if err != nil {
		return ""
	}

	for _, line := range strings.Split(string(b), "\n") {
		if f := strings.Fields(line); len(f) > 2 && f[2] == "cgroup2" {
			return f[1]
		}
	}

	return ""
}

// TestCgroupUnified creates a cgroup v2, filters its devices, and freezes a
// process in it.
// It needs root and a cgroup v2 mount.
func TestCgroupUnified(t *testing.T) {
	mount := cgroup2Mount()
	if os.Geteuid() != 0 || mount == "" {
		t.Skip("needs root and a cgroup v2 mount")
	}

	root := filepath.Join(mount, fmt.Sprintf("minimega-test-%d", os.Getpid()))
	if err := os.Mkdir(root, 0755); err != nil {
		t.Skipf("unable to create a cgroup: %v", err)
	}
	setCgroup(t, root)

	const id = "0"
	dir := filepath.Join(root, "minimega", id)
	child := filepath.Join(dir, "child")
	t.Cleanup(func() {
		for _, d := range []string{child, dir, filepath.Dir(dir), root} {
			if err := cgroupRemove(d); err != nil && !os.IsNotExist(err) {
				t.Errorf("remove cgroup: %v", err)
			}
		}
	})

	if !cgroupUnified() {
		t.Fatalf("%v is a cgroup v2", root)
	}

	if got := cgroupDir("", id); got != dir {
		t.Fatalf("cgroupDir: got %v, want %v", got, dir)
	}
	if got := cgroupDirs(id); !reflect.DeepEqual(got, []string{dir}) {
		t.Errorf("cgroupDirs: got %v", got)
	}
	if err := os.Mkdir(filepath.Dir(dir), 0755); err != nil {
		t.Fatal(err)
	}
	if err := cgroupCreate(dir); err != nil {
		t.Fatal(err)
	}

	// /dev/zero opens without privileges, so only the filter can deny it
	rules := slices.DeleteFunc(slices.Clone(containerDevices), func(r string) bool { return r == "c 1:5 rwm" })
	if len(rules) == len(containerDevices) {
		t.Fatal("containerDevices has no rule for /dev/zero")
	}
	if err := cgroupDeviceFilter(dir, rules); err != nil {
		skipUnprivileged(t, err)
		t.Fatal(err)
	}

	// a container may attach a device filter of its own below the cgroup
	if err := os.Mkdir(child, 0755); err != nil {
		t.Fatal(err)
	}
	if err := cgroupDeviceFilter(child, containerDevices); err != nil {
		t.Errorf("device filter of a child cgroup: %v", err)
	}
	if err := cgroupRemove(child); err != nil {
		t.Fatal(err)
	}

	// run starts a command in the cgroup. A shell moves itself first, because
	// clone3 with CLONE_INTO_CGROUP needs Linux 5.7 and cgroup v2 only 5.2.
	run := func(args ...string) *exec.Cmd {
		script := `echo $$ > "$0" && exec "$@"`
		return exec.Command("sh", append([]string{"-c", script, filepath.Join(dir, "cgroup.procs")}, args...)...)
	}

	// devices: /dev/null is allowed, a new node for /dev/zero may be made but not
	// opened. The node is in /dev because a temporary directory may be nodev.
	if out, err := run("sh", "-c", ": < /dev/null").CombinedOutput(); err != nil {
		t.Errorf("open /dev/null: %v: %s", err, out)
	}
	devDir, err := os.MkdirTemp("/dev", "minimega-test-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(devDir)
	zero := filepath.Join(devDir, "zero")
	// the shell exits with 3 if it cannot move itself, so only the open can fail
	open := exec.Command("sh", "-c", `echo $$ > "$0" || exit 3; : < "$1"`, filepath.Join(dir, "cgroup.procs"), zero)
	if out, err := run("mknod", zero, "c", "1", "5").CombinedOutput(); err != nil {
		t.Errorf("mknod: %v: %s", err, out)
	} else if out, err := exec.Command("sh", "-c", ": < "+zero).CombinedOutput(); err != nil {
		t.Errorf("open %v outside of the cgroup: %v: %s", zero, err, out)
	} else if out, err := open.CombinedOutput(); err == nil {
		t.Errorf("open of a device that no rule allows succeeded: %s", out)
	} else if open.ProcessState.ExitCode() == 3 {
		t.Errorf("move to %v: %v: %s", dir, err, out)
	} else if !strings.Contains(string(out), "not permitted") {
		t.Errorf("open of a device that no rule allows: %v: %s", err, out)
	}

	// freezer
	sleep := run("sleep", "60")
	if err := sleep.Start(); err != nil {
		t.Fatal(err)
	}
	stop := sync.OnceFunc(func() {
		sleep.Process.Kill()
		sleep.Wait()
	})
	defer stop()

	// wait for the shell to move itself
	var procs []byte
	for i := 0; i < 100 && len(procs) == 0; i++ {
		b, err := os.ReadFile(filepath.Join(dir, "cgroup.procs"))
		if err != nil {
			t.Fatal(err)
		}
		procs = b
		time.Sleep(10 * time.Millisecond)
	}
	if got, want := strings.TrimSpace(string(procs)), fmt.Sprint(sleep.Process.Pid); got != want {
		t.Errorf("cgroup.procs: got %q, want %q", got, want)
	}

	for _, freeze := range []bool{true, false} {
		if err := cgroupFreeze(id, freeze); err != nil {
			t.Fatal(err)
		}

		want := "frozen 0"
		if freeze {
			want = "frozen 1"
		}
		var events []byte
		for i := 0; i < 100; i++ {
			events, _ = os.ReadFile(filepath.Join(dir, "cgroup.events"))
			if strings.Contains(string(events), want) {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if !strings.Contains(string(events), want) {
			t.Errorf("freeze %v: cgroup.events is %q", freeze, events)
		}
	}

	// a cgroup with processes is not reused or removed, an empty one is replaced
	if err := cgroupCreate(dir); err == nil || !strings.Contains(err.Error(), "has processes") || !strings.Contains(err.Error(), "nuke") {
		t.Errorf("cgroupCreate with a process in the cgroup: got %v, want an error that names nuke", err)
	}
	if err := cgroupRemoveAll(dir); !errors.Is(err, unix.EBUSY) {
		t.Errorf("cgroupRemoveAll with a process in the cgroup: got %v, want EBUSY", err)
	}
	stop()
	if err := cgroupCreate(dir); err != nil {
		t.Errorf("cgroupCreate with an empty cgroup: %v", err)
	}

	// the same for a process in a child cgroup, such as one of a container
	if err := os.Mkdir(child, 0755); err != nil {
		t.Fatal(err)
	}
	if err := cgroupCreate(dir); err != nil {
		t.Errorf("cgroupCreate with an empty child cgroup: %v", err)
	}
	if err := os.Mkdir(child, 0755); err != nil {
		t.Fatal(err)
	}
	sleep = exec.Command("sh", "-c", `echo $$ > "$0" && exec sleep 60`, filepath.Join(child, "cgroup.procs"))
	if err := sleep.Start(); err != nil {
		t.Fatal(err)
	}
	stop = sync.OnceFunc(func() {
		sleep.Process.Kill()
		sleep.Wait()
	})
	defer stop()
	for i := 0; i < 100; i++ {
		if b, _ := os.ReadFile(filepath.Join(child, "cgroup.procs")); len(b) > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := cgroupCreate(dir); err == nil || !strings.Contains(err.Error(), "has processes") || !strings.Contains(err.Error(), "nuke") {
		t.Errorf("cgroupCreate with a process in a child cgroup: got %v, want an error that names nuke", err)
	}
	stop()
	if err := cgroupCreate(dir); err != nil {
		t.Errorf("cgroupCreate after the process in the child cgroup exits: %v", err)
	}

	// an empty cgroup with a child is removed
	if err := os.Mkdir(filepath.Join(dir, "child"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := cgroupRemoveAll(dir); err != nil {
		t.Errorf("cgroupRemoveAll: %v", err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("cgroup after cgroupRemoveAll: got %v, want it removed", err)
	}
}
