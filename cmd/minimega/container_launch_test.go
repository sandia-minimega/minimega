// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"flag"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/internal/testenv"
	"github.com/sandia-minimega/minimega/v2/internal/vlans"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// ctrTShimEnv lets this test binary be the container shim, because launch runs
// /proc/self/exe as the shim.
const ctrTShimEnv = "MINIMEGA_TEST_SHIM"

// ctrTRunShim runs the container shim when launch started this test binary.
// Otherwise it returns at once.
func ctrTRunShim() {
	if !slices.Contains(os.Args, CONTAINER_MAGIC) {
		return
	}
	// a launch that no test expects must not run all tests again
	if os.Getenv(ctrTShimEnv) == "" {
		os.Exit(1)
	}

	flag.Parse()
	containerShim()
}

// ctrTLaunchable returns a container that Launch can start for real as root,
// and the log. Its cgroups are plain files in a temporary folder.
func ctrTLaunchable(t *testing.T) (*ContainerVM, *syncBuffer) {
	t.Helper()
	testenv.RequirePrivileged(t)

	setContainerInit(t, nil)
	containerInitOnce = false
	setCgroup(t, t.TempDir())

	original := containerNetnsDir
	t.Cleanup(func() { containerNetnsDir = original })
	containerNetnsDir = t.TempDir()

	t.Setenv(ctrTShimEnv, "1")

	var logs syncBuffer
	log.AddLogger("ctr-test", &logs, log.DEBUG, false)
	t.Cleanup(func() { log.DelLogger("ctr-test") })

	vm := testContainer(t, false)
	vm.VCPUs, vm.Memory = 2, 64
	vm.VolumePaths = map[string]string{}
	// a shim that fails writes its coverage to this folder, also after its chroot
	if dir := flag.Lookup("test.gocoverdir").Value.String(); dir != "" {
		t.Setenv("GOCOVERDIR", dir)
		vm.VolumePaths[dir] = dir
	}

	return vm, &logs
}

// ctrTUseHostTools gives the container the programs of the host, and an init
// that waits.
func ctrTUseHostTools(vm *ContainerVM) {
	for _, dir := range []string{"/usr", "/bin", "/lib", "/lib64"} {
		if _, err := os.Stat(dir); err == nil {
			vm.VolumePaths[dir] = dir
		}
	}
	vm.Init = []string{"/bin/sleep", "1000"}
}

// ctrTPreinit gives the container a preinit program that runs the shell script.
func ctrTPreinit(t *testing.T, vm *ContainerVM, script string) {
	t.Helper()

	vm.Preinit = filepath.Join(t.TempDir(), "preinit")
	ctrTWrite(t, vm.Preinit, "#!/bin/sh\n"+script+"\n")
	if err := os.Chmod(vm.Preinit, 0o755); err != nil {
		t.Fatal(err)
	}
}

// ctrTKill kills a launched container. The kernel does not take its process out
// of cgroup.procs, which is a plain file, so ctrTKill does it.
func ctrTKill(t *testing.T, vm *ContainerVM) {
	t.Helper()

	if err := os.Truncate(filepath.Join(vm.cgroup("freezer"), "cgroup.procs"), 0); err != nil {
		t.Fatal(err)
	}
	if err := vm.Kill(); err != nil {
		t.Fatal(err)
	}
	if got := vm.GetState(); got != VM_QUIT {
		t.Fatalf("state after the kill: got %v, want %v", got, VM_QUIT)
	}
}

// ctrTReaped fails the test when the process of the container still exists, or
// is a zombie.
func ctrTReaped(t *testing.T, vm *ContainerVM) {
	t.Helper()

	if _, err := os.Stat(fmt.Sprintf("/proc/%d", vm.Pid)); !os.IsNotExist(err) {
		t.Errorf("process of the container: %v, want it reaped", err)
	}
}

// ctrTHold keeps the container's process alive after a kill until release, as
// the cgroup v1 freezer does, with a process that PID 1 has to wait for.
func ctrTHold(t *testing.T, vm *ContainerVM) (release func()) {
	t.Helper()

	ns, err := os.Open(fmt.Sprintf("/proc/%d/ns/pid", vm.GetPID()))
	if err != nil {
		t.Fatal(err)
	}
	defer ns.Close()

	cmd := exec.Command("sleep", "1000")
	started := make(chan error)
	go func() {
		// never unlocked, so the thread ends with the goroutine
		runtime.LockOSThread()
		err := unix.Setns(int(ns.Fd()), unix.CLONE_NEWPID)
		if err == nil {
			err = cmd.Start()
		}
		started <- err
	}()
	if err := <-started; err != nil {
		t.Fatal(err)
	}

	release = sync.OnceFunc(func() {
		cmd.Process.Kill()
		cmd.Wait()
	})
	t.Cleanup(release)

	return release
}

// ctrTCgroup2 gives the test a real cgroup v2 of its own in place of the plain
// files of ctrTLaunchable.
func ctrTCgroup2(t *testing.T) {
	t.Helper()

	mount := cgroup2Mount()
	if mount == "" {
		testenv.Skipf(t, "no cgroup v2 mount")
	}
	root := filepath.Join(mount, fmt.Sprintf("minimega-test-launch-%d", os.Getpid()))
	if err := os.Mkdir(root, 0o755); err != nil {
		testenv.Skipf(t, "unable to create a cgroup: %v", err)
	}
	t.Cleanup(func() {
		for _, dir := range []string{filepath.Join(root, "minimega"), root} {
			if err := cgroupRemove(dir); err != nil && !os.IsNotExist(err) {
				t.Errorf("remove cgroup: %v", err)
			}
		}
	})
	setCgroup(t, root)
}

// ctrTNet makes a bridge and the VLANs lan1 (101) and lan2 (102), gives the
// container the interfaces on that bridge, and returns its namespace.
func ctrTNet(t *testing.T, vm *ContainerVM, logs *syncBuffer, bridge string, nics ...NetConfig) *Namespace {
	t.Helper()
	testenv.RequirePrivileged(t, "ovs-vsctl", "ip")

	originalVLANs := vlans.Default
	t.Cleanup(func() { vlans.Default = originalVLANs })
	vlans.Default = vlans.NewVLANs()
	for i, alias := range []string{"lan1", "lan2"} {
		if err := vlans.Default.AddAlias("ctr", alias, 101+i); err != nil {
			t.Fatal(err)
		}
	}

	// the ip command finds network namespaces only here
	containerNetnsDir = "/var/run/netns"

	ctrTDestroyBridge(t, logs, bridge)
	if _, err := bridges.Get(bridge); err != nil {
		t.Fatal(err)
	}

	vm.Name, vm.Namespace = "ct0", "ctr"
	for i, nic := range nics {
		nic.MAC = fmt.Sprintf("02:00:00:00:00:%02x", i+1)
		nic.Tap = fmt.Sprintf("mmctr%d", i)
		nic.Bridge = bridge
		vm.Networks = append(vm.Networks, nic)
	}

	ns := &Namespace{Name: "ctr", Hosts: map[string]bool{hostname: true}, VMs: VMs{m: map[int]VM{vm.ID: vm}}}
	addTestNamespace(t, ns)

	return ns
}

// ctrTDestroyBridge destroys the bridge when the test ends. The goroutine that
// reads its packets can end up to a second later, too late for goleak.
func ctrTDestroyBridge(t *testing.T, logs *syncBuffer, bridge string) {
	t.Helper()
	t.Cleanup(func() {
		if err := bridges.DestroyBridge(bridge); err != nil {
			t.Errorf("destroy bridge %v: %v", bridge, err)
			return
		}
		polltest.Until(t, "the end of the snooper", func() bool {
			return strings.Contains(logs.String(), bridge+" snoop out")
		})
	})
}

// ctrTOVS returns the words of the ovs-vsctl output, sorted.
func ctrTOVS(t *testing.T, args ...string) string {
	t.Helper()

	out, err := processWrapper(append([]string{"ovs-vsctl"}, args...)...)
	if err != nil {
		t.Fatalf("ovs-vsctl %v: %v: %v", args, err, out)
	}
	words := strings.Fields(out)
	slices.Sort(words)

	return strings.Join(words, " ")
}

// Bug: vm net connect and vm net disconnect of a container before its first
// start changed the record and not the tap.
func TestContainerNetBeforeStart(t *testing.T) {
	vm, logs := ctrTLaunchable(t)
	ctrTUseHostTools(vm)
	ns := ctrTNet(t, vm, logs, "mmctr_br", NetConfig{Alias: "lan1", VLAN: 101}, NetConfig{Alias: "lan2", VLAN: 102, QinQ: true})
	if err := vm.Launch(); err != nil {
		t.Fatalf("launch: %v\n%v", err, logs)
	}
	defer ctrTKill(t, vm)

	if got, want := ctrTOVS(t, "get", "Port", "mmctr1", "vlan_mode", "tag"), "102 dot1q-tunnel"; got != want {
		t.Errorf("port of the QinQ interface: %q, want %q", got, want)
	}

	runCmdOK(t, ns, "vm net connect ct0 0 lan2")
	if got := ctrTOVS(t, "get", "Port", "mmctr0", "tag"); got != "102" {
		t.Errorf("VLAN of the tap after connect: %v, want 102", got)
	}

	runCmdOK(t, ns, "vm net disconnect ct0 0")
	if got := ctrTOVS(t, "list-ports", "mmctr_br"); got != "mmctr1" {
		t.Errorf("ports of the bridge after disconnect: %q, want only mmctr1", got)
	}
}

// Bug: a container did not make the bonds of vm config bonds, at its first
// launch and at each later one.
func TestContainerBondRelaunch(t *testing.T) {
	vm, logs := ctrTLaunchable(t)
	ctrTUseHostTools(vm)
	lan := NetConfig{Alias: "lan1", VLAN: 101}
	ctrTNet(t, vm, logs, "mmctr_br", lan, lan)
	vm.Bonds = BondConfigs{{Name: "b0", Mode: "active-backup", LACP: "active", Fallback: true, Interfaces: []int{0, 1}}}

	check := func(when string) {
		t.Helper()
		if got := ctrTOVS(t, "list-ports", "mmctr_br"); got != "b0" {
			t.Errorf("ports of the bridge after the %v: %q, want the bond", when, got)
		}
		if got, err := os.ReadFile(vm.path("bonds")); err != nil || string(got) != "b0" {
			t.Errorf("bonds file after the %v: %q, %v, want b0", when, got, err)
		}
	}

	if err := vm.Launch(); err != nil {
		t.Fatalf("launch: %v\n%v", err, logs)
	}
	check("launch")
	ctrTKill(t, vm)

	if err := vm.Start(); err != nil {
		t.Fatalf("second start: %v", err)
	}
	check("second start")
	ctrTKill(t, vm)
}

// Bug: clear vm net bond of a stopped container failed, because the bridge does
// not have the bond, and the record of the bond stayed.
func TestContainerBondClear(t *testing.T) {
	vm, logs := ctrTLaunchable(t)
	ctrTUseHostTools(vm)
	lan := NetConfig{Alias: "lan1", VLAN: 101}
	ns := ctrTNet(t, vm, logs, "mmctr_br", lan, lan)
	bond := BondConfig{Name: "b0", Mode: "active-backup", LACP: "active", Fallback: true, Interfaces: []int{0, 1}}
	vm.Bonds = BondConfigs{bond}

	check := func(when string) {
		t.Helper()
		if got, want := ctrTOVS(t, "list-ports", "mmctr_br"), "mmctr0 mmctr1"; got != want {
			t.Errorf("ports of the bridge after the %v: %q, want %q", when, got, want)
		}
		if got, err := os.ReadFile(vm.path("bonds")); err != nil || len(got) != 0 {
			t.Errorf("bonds file after the %v: %q, %v, want it empty", when, got, err)
		}
	}

	if err := vm.Launch(); err != nil {
		t.Fatalf("launch: %v\n%v", err, logs)
	}
	runCmdOK(t, ns, "clear vm net bond ct0 b0")
	check("clear before the kill")
	if err := vm.AddBond(&bond); err != nil {
		t.Fatal(err)
	}
	ctrTKill(t, vm)

	runCmdOK(t, ns, "clear vm net bond ct0")
	if err := vm.ClearBond("b0"); err == nil || err.Error() != "bond b0 doesn't exist on VM ct0" {
		t.Errorf("second clear: %v, want an error for the missing bond", err)
	}
	if err := vm.Start(); err != nil {
		t.Fatalf("second start: %v", err)
	}
	defer ctrTKill(t, vm)
	check("second start")
}

// Bug: vm net bond of a stopped container made a bond of the taps of the last
// launch, and each later start failed. With no such taps, the command failed.
func TestContainerBondWhileStopped(t *testing.T) {
	vm, logs := ctrTLaunchable(t)
	ctrTUseHostTools(vm)
	lan := NetConfig{Alias: "lan1", VLAN: 101}
	ns := ctrTNet(t, vm, logs, "mmctr_br", lan, lan, lan)
	if err := vm.Launch(); err != nil {
		t.Fatalf("launch: %v\n%v", err, logs)
	}

	for _, tc := range []struct {
		name string
		reap bool // remove the taps of the last launch before the command
		cmd  string
	}{
		{"right after the kill", false, "vm net bond ct0 0,1 active-backup active name b0"},
		{"after the taps are gone", true, "vm net bond ct0 0,1 active-backup active name b0"},
		{"no name", true, "vm net bond ct0 0,1 active-backup active"},
	} {
		ctrTKill(t, vm)
		if tc.reap {
			reapTaps()
		}

		runCmdOK(t, ns, tc.cmd)
		if got := ctrTOVS(t, "list-ports", "mmctr_br"); strings.Contains(got, "b") {
			t.Errorf("%v: ports of the bridge before the start: %q, want no bond", tc.name, got)
		}
		if err := vm.Start(); err != nil {
			t.Fatalf("%v: start: %v", tc.name, err)
		}

		bond := vm.GetBonds()[0].Name
		if got, want := ctrTOVS(t, "list-ports", "mmctr_br"), bond+" mmctr2"; bond == "" || got != want {
			t.Errorf("%v: ports of the bridge after the start: %q, want %q", tc.name, got, want)
		}
		// a running container refuses what a stopped one refuses
		runCmdErr(t, ns, "vm net bond ct0 1,2 active-backup active name b1")
		runCmdOK(t, ns, "clear vm net bond ct0")
	}
	ctrTKill(t, vm)
}

// Bug: a container with a disconnected interface did not start again, also when
// the bridge still had the taps of the last launch.
func TestContainerStartDisconnected(t *testing.T) {
	vm, logs := ctrTLaunchable(t)
	ctrTUseHostTools(vm)
	lan := NetConfig{Alias: "lan1", VLAN: 101}
	// QinQ needs a port, which the disconnected interface does not have
	ns := ctrTNet(t, vm, logs, "mmctr_br", NetConfig{Alias: "lan1", VLAN: 101, QinQ: true}, lan)
	if err := vm.Launch(); err != nil {
		t.Fatalf("launch: %v\n%v", err, logs)
	}
	ctrTKill(t, vm)

	runCmdOK(t, ns, "vm net disconnect ct0 0")
	// the interface has no bridge, so its tap starts on the default one
	ctrTDestroyBridge(t, logs, DefaultBridge)
	if err := vm.Start(); err != nil {
		t.Fatalf("start with a disconnected interface: %v", err)
	}
	defer ctrTKill(t, vm)

	for bridge, want := range map[string]string{DefaultBridge: "", "mmctr_br": "mmctr1"} {
		if got := ctrTOVS(t, "list-ports", bridge); got != want {
			t.Errorf("ports of %v: %q, want %q", bridge, got, want)
		}
	}

	// the container has the interface, so a connect gives it its VLAN
	runCmdOK(t, ns, "vm net connect ct0 0 lan2 mmctr_br")
	if got := ctrTOVS(t, "get", "Port", "mmctr0", "tag"); got != "102" {
		t.Errorf("VLAN of the tap after connect: %v, want 102", got)
	}
}

// Bug: the exit of a container left the device of a disconnected interface to
// the kernel, and a start before the kernel removed it failed.
func TestContainerRestartDisconnected(t *testing.T) {
	vm, logs := ctrTLaunchable(t)
	ctrTUseHostTools(vm)
	ns := ctrTNet(t, vm, logs, "mmctr_br", NetConfig{Alias: "lan1", VLAN: 101})
	if err := vm.Launch(); err != nil {
		t.Fatalf("launch: %v\n%v", err, logs)
	}
	runCmdOK(t, ns, "vm net disconnect ct0 0")

	// the kernel keeps the device while this file is open
	netns, err := os.Open(fmt.Sprintf("/proc/%d/ns/net", vm.Pid))
	if err != nil {
		t.Fatal(err)
	}
	defer netns.Close()
	ctrTKill(t, vm)

	ctrTDestroyBridge(t, logs, DefaultBridge)
	if err := vm.Start(); err != nil {
		t.Fatalf("start after the kill: %v", err)
	}
	ctrTKill(t, vm)
}

// Killing a container removes its port, while the port of a KVM VM stays until
// the flush.
func TestKilledVMsNet(t *testing.T) {
	testenv.RequirePrivileged(t, "ovs-vsctl")
	ovs, err := exec.LookPath("ovs-vsctl")
	if err != nil {
		t.Fatal(err)
	}
	kvm, _ := kvmTCanLaunch(t, "exec sleep 60", func(c *VMConfig) {
		c.Networks = NetConfigs{{Alias: "lan1", VLAN: 101, Bridge: "mmctr_br"}}
	})
	nsTTool(t, "ovs-vsctl", "exec "+ovs+` "$@"`) // the one of kvmTCanLaunch fails

	ct, logs := ctrTLaunchable(t)
	ctrTUseHostTools(ct)
	ct.Backchannel = false
	ns := ctrTNet(t, ct, logs, "mmctr_br", NetConfig{Alias: "lan1", VLAN: 101})
	kvm.Namespace = ns.Name
	ns.VMs.m[kvm.ID] = kvm
	for _, vm := range []VM{ct, kvm} {
		if err := vm.Launch(); err != nil {
			t.Fatalf("launch: %v\n%v", err, logs)
		}
	}

	tap := kvm.Networks[0].Tap
	if got, want := ctrTOVS(t, "list-ports", "mmctr_br"), tap+" mmctr0"; got != want {
		t.Errorf("ports of the bridge after the launch: %q, want %q", got, want)
	}
	ctrTKill(t, ct)
	if err := kvm.Kill(); err != nil {
		t.Fatal(err)
	}
	reapTaps()

	for _, tc := range []struct{ cmd, vlan, bridge, tag string }{
		{"vm info", "[lan1 (101)]", "[mmctr_br]", "101"},
		{"vm net connect all 0 lan2", "[lan2 (102)]", "[mmctr_br]", "102"},
		{"vm net disconnect all 0", "[disconnected]", "[]", ""},
		{"vm net connect all 0 lan1 mmctr_br", "[lan1 (101)]", "[mmctr_br]", "101"},
	} {
		runCmdOK(t, ns, tc.cmd)
		for _, vm := range []VM{ct, kvm} {
			vlan, _ := vm.Info("vlan")
			bridge, _ := vm.Info("bridge")
			if vlan != tc.vlan || bridge != tc.bridge {
				t.Errorf("%q: %v has the VLAN %v and the bridge %v, want %v and %v", tc.cmd, vm.GetName(), vlan, bridge, tc.vlan, tc.bridge)
			}
		}

		ports, tag := "", ""
		if tc.tag != "" {
			ports, tag = tap, ctrTOVS(t, "get", "Port", tap, "tag")
		}
		if got := ctrTOVS(t, "list-ports", "mmctr_br"); got != ports || tag != tc.tag {
			t.Errorf("%q: ports of the bridge %q and VLAN %q, want %q and %q", tc.cmd, got, tag, ports, tc.tag)
		}
	}

	runCmdOK(t, ns, "vm flush")
	if got := ctrTOVS(t, "list-ports", "mmctr_br"); got != "" {
		t.Errorf("ports of the bridge after the flush: %q, want none", got)
	}
}

// Bug: the log lacked the reason for a missing init, because the shim closed
// the log before the exec.
func TestContainerInitMissing(t *testing.T) {
	vm, logs := ctrTLaunchable(t)
	vm.Init = []string{"/no-such-init"}
	vm.Fifos = 2
	ctrTPreinit(t, vm, "echo from the preinit")

	if err := vm.Launch(); err != nil {
		t.Fatalf("launch: %v\n%v", err, logs)
	}
	polltest.Until(t, "the end of the container", func() bool { return vm.GetState() != VM_BUILDING })

	if got := vm.GetState(); got != VM_ERROR {
		t.Errorf("state %v, want %v", got, VM_ERROR)
	}
	if got, want := vm.Tag("error"), "killed container: exit status 1"; got != want {
		t.Errorf("error tag %q, want %q", got, want)
	}
	ctrTReaped(t, vm)
	polltest.Until(t, "the reason in the log", func() bool {
		return strings.Contains(logs.String(), "Exec: no such file or directory")
	})
	if !strings.Contains(logs.String(), "containerPreinit: from the preinit") {
		t.Error("the log does not have the output of the preinit program")
	}

	// the shim is the process 1 of its pid namespace
	id := strconv.Itoa(vm.ID)
	for file, want := range map[string]string{
		filepath.Join(cgroupDir("cpu", id), "cpu.cfs_quota_us"):         "2000000",
		filepath.Join(cgroupDir("memory", id), "memory.limit_in_bytes"): "64M",
		filepath.Join(cgroupDir("freezer", id), "cgroup.procs"):         "1",
	} {
		if got, err := os.ReadFile(file); err != nil || string(got) != want {
			t.Errorf("%v: %q, %v, want %q", file, got, err, want)
		}
	}

	if links, err := os.ReadDir(containerNetnsDir); err != nil || len(links) != 0 {
		t.Errorf("links to network namespaces: %v, %v, want none", links, err)
	}
	if c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", vm.ConsolePort)); err == nil {
		c.Close()
		t.Error("the console still accepts connections")
	}
}

// Bug: init kept the file that the shim waits on open.
func TestContainerInitFiles(t *testing.T) {
	vm, logs := ctrTLaunchable(t)
	ctrTUseHostTools(vm)
	if err := vm.Launch(); err != nil {
		t.Fatalf("launch: %v\n%v", err, logs)
	}
	defer ctrTKill(t, vm)

	proc := fmt.Sprintf("/proc/%d", vm.Pid)
	polltest.Until(t, "the start of init", func() bool {
		comm, err := os.ReadFile(filepath.Join(proc, "comm"))
		return err == nil && string(comm) == "sleep\n"
	})
	// init opens and closes its libraries at first
	polltest.Until(t, "init has only the files 0, 1, and 2 open", func() bool {
		files, err := os.ReadDir(filepath.Join(proc, "fd"))
		if err != nil {
			t.Fatal(err)
		}
		var fds []string
		for _, f := range files {
			fds = append(fds, f.Name())
		}
		return slices.Equal(fds, []string{"0", "1", "2"})
	})
}

// A step of the shim that fails ends the launch with an error, and the log has
// the step and the reason.
func TestContainerShimErrors(t *testing.T) {
	file := func(name string) func(*testing.T, *ContainerVM) {
		return func(t *testing.T, vm *ContainerVM) { ctrTWrite(t, vm.FilesystemPath+name, "") }
	}
	volume := func(name string) func(*testing.T, *ContainerVM) {
		return func(t *testing.T, vm *ContainerVM) { vm.VolumePaths[name] = t.TempDir() }
	}

	for _, tt := range []struct {
		name    string
		prepare func(t *testing.T, vm *ContainerVM)
		reason  string
	}{
		{"hostname too long", func(_ *testing.T, vm *ContainerVM) {
			vm.Hostname = strings.Repeat("h", 65)
		}, "set hostname: invalid argument"},
		{"no filesystem", func(_ *testing.T, vm *ContainerVM) {
			vm.FilesystemPath += "/missing"
		}, "containerSetupRoot: no such file or directory"},
		{"proc is a file", file("/proc"), "containerMountDefaults: mkdir"},
		{"dev is a file", file("/dev"), "containerMountDefaults: mkdir"},
		{"sys is a file", file("/sys"), "containerMountDefaults: mkdir"},
		{"volume with a colon", volume("/a:b"), "containerMountVolumes: invalid volume"},
		{"volume below a file", func(t *testing.T, vm *ContainerVM) {
			file("/f")(t, vm)
			volume("/f/v")(t, vm)
		}, "containerMountVolumes: mkdir"},
		{"volume on a device", volume("/dev/null"), "containerMknodDevices: file exists"},
		{"volume on ptmx", volume("/dev/ptmx"), "containerPtmx: symlink"},
		{"volume on console", volume("/dev/console"), "containerPtmx: open"},
		{"volume on fd", volume("/dev/fd"), "containerSymlinks: symlink"},
		{"preinit fails", func(t *testing.T, vm *ContainerVM) {
			ctrTPreinit(t, vm, "echo no luck; exit 3")
		}, "containerPreinit: exit status 3: no luck"},
		{"fifo is gone", func(t *testing.T, vm *ContainerVM) {
			vm.Fifos = 1
			ctrTPreinit(t, vm, "rm "+vm.path("fifo0"))
		}, "containerFifos: stat"},
		// Bug: the container started without its fifos.
		{"volume on fifos", func(t *testing.T, vm *ContainerVM) {
			vm.Fifos = 1
			volume("/dev/fifos")(t, vm)
		}, "containerFifos: mkdir"},
		{"cgroup below a file", func(t *testing.T, vm *ContainerVM) {
			ctrTWrite(t, vm.cgroup("cpu"), "")
		}, "containerPopulateCgroups: mkdir"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			vm, logs := ctrTLaunchable(t)
			tt.prepare(t, vm)

			err := vm.Launch()
			if err == nil {
				// init does not exist, so the container ends without a kill
				polltest.Until(t, "the end of the container", func() bool { return vm.GetState() != VM_BUILDING })
				t.Fatal("the launch succeeded")
			}
			if want := "container shim exited during setup"; !strings.Contains(err.Error(), want) {
				t.Errorf("launch: %v, want %q", err, want)
			}
			if got := vm.GetState(); got != VM_ERROR {
				t.Errorf("state %v, want %v", got, VM_ERROR)
			}
			ctrTReaped(t, vm)

			polltest.Until(t, "the end of the shim in the log", func() bool { return strings.Contains(logs.String(), "FATAL") })
			if !strings.Contains(logs.String(), tt.reason) {
				t.Errorf("the log does not have the reason %q:\n%v", tt.reason, logs)
			}
		})
	}
}

// Bug: a container whose process still ran after an error raced with its next
// start, which replaces the kill channel.
func TestContainerStartAfterError(t *testing.T) {
	vm, logs := ctrTLaunchable(t)
	ctrTUseHostTools(vm)
	if err := vm.Launch(); err != nil {
		t.Fatalf("launch: %v\n%v", err, logs)
	}

	vm.lock.Lock()
	vm.setState(VM_ERROR)
	vm.lock.Unlock()
	// the next start fails before it makes a second process
	if err := os.Remove(vm.path("uuid")); err != nil {
		t.Fatal(err)
	}
	ctrTWrite(t, vm.path("uuid/file"), "")
	if err := vm.Start(); err == nil || !strings.HasPrefix(err.Error(), "uuid: ") {
		t.Errorf("start: %v, want an error for the UUID file", err)
	}

	if err := syscall.Kill(vm.Pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	polltest.Until(t, "the cleanup of the first launch", func() bool {
		links, err := os.ReadDir(containerNetnsDir)
		return err == nil && len(links) == 0
	})
	// the cleanup holds the lock of the VM until its end
	if got := vm.GetState(); got != VM_ERROR {
		t.Errorf("state %v, want %v", got, VM_ERROR)
	}
	ctrTReaped(t, vm)
}

// With a real cgroup v2, the launch leaves a frozen shim with the limits of the
// container, and the end of the container removes its cgroup.
func TestContainerInitMissingUnified(t *testing.T) {
	vm, logs := ctrTLaunchable(t)
	ctrTCgroup2(t)
	vm.Init = []string{"/no-such-init"}
	// a volume in place of the fifos is an error only for a container with fifos
	vm.VolumePaths["/dev/fifos"] = t.TempDir()

	if err := vm.Launch(); err != nil {
		t.Fatalf("launch: %v\n%v", err, logs)
	}
	dir := vm.cgroup("freezer")
	for file, want := range map[string]string{
		"cpu.max":       "2000000 1000000",
		"memory.max":    "67108864",
		"cgroup.freeze": "1",
		"cgroup.procs":  strconv.Itoa(vm.Pid),
	} {
		if got, err := os.ReadFile(filepath.Join(dir, file)); err != nil || strings.TrimSpace(string(got)) != want {
			t.Errorf("%v: %q, %v, want %q", file, got, err, want)
		}
	}

	if err := vm.Start(); err != nil {
		t.Fatal(err)
	}
	polltest.Until(t, "the end of the container", func() bool { return vm.GetState() == VM_ERROR })
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("cgroup after the exit: %v, want it removed", err)
	}
}

// A launch that fails after the start of the shim ends the shim, and removes
// what the launch made.
func TestContainerLaunchLateErrors(t *testing.T) {
	for _, tt := range []struct {
		name    string
		prepare func(t *testing.T, vm *ContainerVM)
		want    string
	}{
		{"no folder for the links", func(t *testing.T, _ *ContainerVM) {
			file := filepath.Join(t.TempDir(), "file")
			ctrTWrite(t, file, "")
			containerNetnsDir = filepath.Join(file, "netns")
		}, "symlinkNetns: mkdir"},
		{"no bridge", func(t *testing.T, vm *ContainerVM) {
			nsTTool(t, "ovs-vsctl", "echo no switch; exit 1")
			vm.Networks = NetConfigs{{VLAN: 101, Bridge: "mmctr_none"}}
		}, "get bridge: "},
		{"bond of no interface", func(_ *testing.T, vm *ContainerVM) {
			vm.Bonds = BondConfigs{{Interfaces: []int{0}, Mode: "active-backup"}}
		}, "create bond 0: interface 0 not found"},
		{"no freezer", func(t *testing.T, vm *ContainerVM) {
			ctrTPreinit(t, vm, "mkdir -p "+vm.cgroup("freezer")+"/freezer.state")
		}, "freezer: open"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			vm, logs := ctrTLaunchable(t)
			tt.prepare(t, vm)

			err := vm.Launch()
			if err == nil || !strings.HasPrefix(err.Error(), tt.want) {
				t.Errorf("launch: %v, want %q\n%v", err, tt.want, logs)
			}
			if got := vm.GetState(); got != VM_ERROR {
				t.Errorf("state %v, want %v", got, VM_ERROR)
			}
			ctrTReaped(t, vm)
			if links, _ := os.ReadDir(containerNetnsDir); len(links) != 0 {
				t.Errorf("links to network namespaces: %v, want none", links)
			}
			if _, err := os.Stat(vm.path("console")); !os.IsNotExist(err) {
				t.Errorf("console socket: %v, want it removed", err)
			}
		})
	}
}

// A launch that fails destroys only the taps that it made, and not a tap that
// already has the name of one of its interfaces.
func TestContainerLaunchTapExists(t *testing.T) {
	vm, logs := ctrTLaunchable(t)
	lan := NetConfig{Alias: "lan1", VLAN: 101}
	ctrTNet(t, vm, logs, "mmctr_br", lan, lan, lan)
	br, err := getBridge("mmctr_br")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := br.CreateTap("mmctr1", "", 7); err != nil {
		t.Fatal(err)
	}

	if err, want := vm.Launch(), "create tap: tap already on bridge"; err == nil || err.Error() != want {
		t.Errorf("launch: %v, want %q", err, want)
	}
	reapTaps()
	if got := ctrTOVS(t, "list-ports", "mmctr_br"); got != "mmctr1" {
		t.Errorf("ports after the launch: %q, want only the tap from before", got)
	}
}

// A kill ends a container whose cgroup is gone, and the error state tells that
// something is wrong.
func TestContainerKillNoCgroup(t *testing.T) {
	vm, logs := ctrTLaunchable(t)
	ctrTUseHostTools(vm)
	if err := vm.Launch(); err != nil {
		t.Fatalf("launch: %v\n%v", err, logs)
	}
	if err := os.RemoveAll(vm.cgroup("freezer")); err != nil {
		t.Fatal(err)
	}

	if err := vm.Kill(); err != nil {
		t.Fatal(err)
	}
	if got := vm.GetState(); got != VM_ERROR {
		t.Errorf("state %v, want %v", got, VM_ERROR)
	}
	if got, want := vm.Tag("error"), "unable to read tasks: "; !strings.HasPrefix(got, want) {
		t.Errorf("error tag %q, want %q", got, want)
	}
	if !strings.Contains(logs.String(), "unable to thaw container") {
		t.Error("the log does not have the error of the thaw")
	}
	ctrTReaped(t, vm)
}
