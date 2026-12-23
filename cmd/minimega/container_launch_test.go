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
