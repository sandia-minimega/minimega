// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"flag"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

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

// A container whose init does not exist ends right after its launch. The launch
// sets the error state and removes what it made.
// Bug: the log did not have the reason, because the shim closed it before the
// exec of init.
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
