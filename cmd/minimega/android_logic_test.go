// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/internal/qmp"
	"github.com/sandia-minimega/minimega/v2/internal/testenv"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// recTAndroid returns a VM that is not launched and whose emulator is a script.
func recTAndroid(t *testing.T, script string, edit func(*VMConfig)) *AndroidVM {
	t.Helper()

	nsTRegistry(t)
	newVMIDs(t)

	nsTTool(t, "lsmod", "echo kvm")
	nsTTool(t, "emulator", script)
	nsTTool(t, "adb", "exit 0")
	nsTTool(t, "qemu-img", `if [ "$1" = info ]; then
	echo '{"filename":"base","format":"qcow2","virtual-size":1,"actual-size":1}'
else
	for a; do last=$a; done
	: > "$last"
fi`)

	retry, delay := androidQMPConnectRetry, androidQMPConnectDelay
	androidQMPConnectRetry, androidQMPConnectDelay = 3, time.Millisecond
	t.Cleanup(func() { androidQMPConnectRetry, androidQMPConnectDelay = retry, delay })

	androidPortMu.Lock()
	ports := maps.Clone(androidReservedPort)
	androidPortMu.Unlock()
	t.Cleanup(func() {
		androidPortMu.Lock()
		defer androidPortMu.Unlock()
		androidReservedPort = ports
	})

	cfg := testAndroidConfig()
	cfg.UUID = generateUUID()
	if edit != nil {
		edit(&cfg)
	}

	vm, err := NewAndroid("phone0", DefaultNamespace, cfg)
	if err != nil {
		t.Fatal(err)
	}

	return vm
}

// recTPorts lists the ports that Android VMs hold.
func recTPorts() []int {
	androidPortMu.Lock()
	defer androidPortMu.Unlock()

	return slices.Sorted(maps.Keys(androidReservedPort))
}

// Bug: a launch that could not make the folder of the VM left it in BUILDING, and
// its kill waited forever.
func TestAndroidLaunchWithoutFolder(t *testing.T) {
	for _, tc := range []struct {
		name string
		file string // the file in the way of the folder sub/0
	}{
		{"parent is a file", "sub"},
		// Bug: the start after the failed launch ended minimega.
		{"folder is a file", filepath.Join("sub", "0")},
	} {
		t.Run(tc.name, func(t *testing.T) { recTLaunchWithoutFolder(t, tc.file) })
	}
}

func recTLaunchWithoutFolder(t *testing.T, file string) {
	t.Helper()

	vm := recTAndroid(t, "exec sleep 60", nil)

	base := *f_base
	t.Cleanup(func() { *f_base = base })
	*f_base = filepath.Join(base, "sub")
	vm.instancePath = filepath.Join(*f_base, "0")

	file = filepath.Join(base, file)
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := vm.Launch(); err == nil || !strings.Contains(err.Error(), "unable to create VM dir") {
		t.Errorf("Launch() = %v, want an error about the VM dir", err)
	}
	polltest.Within(t, "kill", func() {
		if err := vm.Kill(); err == nil {
			t.Error("kill of a VM with no process succeeded")
		}
	})
	if got := vm.GetState(); got != VM_ERROR {
		t.Errorf("state = %v, want ERROR", got)
	}
	if err := vm.Start(); err == nil || vm.Tag("error") != err.Error() {
		t.Errorf("Start() with no folder = %v, and the error tag is %q", err, vm.Tag("error"))
	}

	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(*f_base, 0o755); err != nil {
		t.Fatal(err)
	}

	// the test serves QMP only after Start makes the folder
	androidQMPConnectRetry = 5000
	started := make(chan error, 1)
	go func() { started <- vm.Start() }()
	polltest.Until(t, "VM folder exists", func() bool {
		_, err := os.Stat(vm.path("name"))
		return err == nil
	})
	recTQMP(t, vm.path("qmp"), nil)
	if err := <-started; err != nil {
		t.Fatal(err)
	}

	alias := filepath.Join(*f_base, "namespaces", vm.Namespace, vm.UUID)
	if got, err := os.Readlink(alias); err != nil || got != vm.instancePath {
		t.Errorf("alias = %q, %v; want %q", got, err, vm.instancePath)
	}
	polltest.Within(t, "kill", func() {
		if err := vm.Kill(); err != nil {
			t.Error(err)
		}
	})
}

// Bug: "clear vm net bond" ended minimega when the launch could not make the
// folder of the VM.
func TestClearBondWithoutFolder(t *testing.T) {
	vm := recTAndroid(t, "exit 1", func(c *VMConfig) {
		c.Bonds = BondConfigs{{Name: "b0", Mode: "active-backup", Interfaces: []int{0, 1}}}
	})
	ns := GetOrCreateNamespace(DefaultNamespace)
	ns.VMs.m[vm.ID] = vm

	file := filepath.Join(*f_base, "file")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	vm.instancePath = filepath.Join(file, "0")
	if err := vm.Launch(); err == nil || !strings.Contains(err.Error(), "unable to create VM dir") {
		t.Fatalf("Launch() = %v, want an error about the VM dir", err)
	}

	if got := runCmdErr(t, ns, "clear vm net bond phone0"); !strings.Contains(got, "unable to write bonds") {
		t.Errorf("error %q, want one about the bonds file", got)
	}
	if len(vm.Bonds) != 1 || vm.GetState() != VM_ERROR {
		t.Errorf("bonds %v and state %v after the error, want b0 and ERROR", vm.Bonds, vm.GetState())
	}

	vm.instancePath = t.TempDir()
	runCmdOK(t, ns, "clear vm net bond phone0")
	if len(vm.Bonds) != 0 {
		t.Errorf("bonds %v, want none", vm.Bonds)
	}
}

// Bug: after a relaunch, the QMP logger of the old emulator read the new
// connection, which was a data race.
func TestAndroidLifecycle(t *testing.T) {
	disk, sdk := filepath.Join(t.TempDir(), "disk.qcow2"), t.TempDir()
	if err := os.WriteFile(disk, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LD_LIBRARY_PATH", "/no/lib")

	vm := recTAndroid(t, `echo "args $*"; echo "sdk $ANDROID_SDK_ROOT"; echo "lib $LD_LIBRARY_PATH"; echo end; exec sleep 60`, func(c *VMConfig) {
		c.Disks = DiskConfigs{{Path: disk}}
		c.Snapshot = true
		c.SDKPath = sdk
	})
	if err := os.Mkdir(vm.instancePath, 0o755); err != nil {
		t.Fatal(err)
	}
	f := recTQMP(t, vm.path("qmp"), nil)
	before := recTPorts()

	if err := vm.Launch(); err != nil {
		t.Fatal(err)
	}
	pid := vm.GetPID()

	ports := append([]int{vm.ConsolePort, vm.ConsolePort + 1, vm.GRPCPort}, before...)
	slices.Sort(ports)
	if diff := cmp.Diff(ports, recTPorts()); diff != "" {
		t.Errorf("reserved ports (-want +got):\n%s", diff)
	}

	var out string
	polltest.Until(t, "emulator printed its arguments", func() bool {
		b, err := os.ReadFile(vm.path("android-emulator.log"))
		out = string(b)
		return err == nil && strings.HasSuffix(out, "\nend\n")
	})
	lib := filepath.Join(sdk, "emulator", "lib")
	for _, want := range []string{
		fmt.Sprintf("args -avd Pixel_9a -port %d ", vm.ConsolePort),
		fmt.Sprintf(" -grpc %d ", vm.GRPCPort),
		vm.path("disk-0.qcow2"),
		"\nsdk " + sdk + "\n",
		"\nlib /no/lib:" + lib + ":" + lib + "64:" + filepath.Join(lib+"64", "qt", "lib") + "\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the emulator printed %q, want %q in it", out, want)
		}
	}
	if _, err := os.Stat(vm.path("disk-0.qcow2")); err != nil {
		t.Errorf("snapshot of the disk: %v", err)
	}

	info := func(field, want string) {
		t.Helper()
		if got, err := vm.Info(field); err != nil || got != want {
			t.Errorf("Info(%q) = %q, %v; want %q", field, got, err, want)
		}
	}
	info("android_serial", fmt.Sprintf("emulator-%d", vm.ConsolePort))
	info("android_adb_port", strconv.Itoa(vm.ConsolePort+1))
	info("android_grpc_port", strconv.Itoa(vm.GRPCPort))
	info("pid", strconv.Itoa(pid))
	info("android-no-window", "true")
	if got, want := vm.String(), hostname+":0:android"; got != want {
		t.Errorf("String() = %q, want %q", got, want)
	}
	if stats, err := vm.ProcStats(); err != nil || stats[pid] == nil {
		t.Errorf("ProcStats() = %v, %v; want the stats of process %v", stats, err, pid)
	}

	if err := vm.Stop(); err == nil {
		t.Error("Stop() before the first start succeeded")
	}
	for range 2 {
		if err := vm.Start(); err != nil {
			t.Fatal(err)
		}
	}
	if got := vm.GetState(); got != VM_RUNNING {
		t.Errorf("state after the start = %v, want RUNNING", got)
	}
	if err := vm.Stop(); err != nil {
		t.Fatal(err)
	}
	if got := vm.GetState(); got != VM_PAUSED {
		t.Errorf("state after the stop = %v, want PAUSED", got)
	}
	if cont, stop := len(f.executed("cont")), len(f.executed("stop")); cont != 1 || stop != 1 {
		t.Errorf("QMP got cont %v times and stop %v times, want 1 and 1", cont, stop)
	}

	polltest.Within(t, "kill", func() {
		if err := vm.Kill(); err != nil {
			t.Error(err)
		}
	})
	if got := vm.GetState(); got != VM_QUIT {
		t.Errorf("state after the kill = %v, want QUIT", got)
	}
	polltest.Until(t, "ports are free", func() bool { return slices.Equal(recTPorts(), before) })
	vm.GRPCPort = 0
	info("android_grpc_port", "")

	// the emulator of the relaunch fails
	end := filepath.Join(t.TempDir(), "end")
	nsTTool(t, "emulator", "while [ ! -e "+end+" ]; do sleep 0.01; done; exit 3")
	if err := vm.Start(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(end, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	polltest.Until(t, "state ERROR", func() bool { return vm.GetState() == VM_ERROR })
	if got, want := vm.Tag("error"), "android emulator exited: exit status 3"; got != want {
		t.Errorf("error tag = %q, want %q", got, want)
	}
	polltest.Until(t, "ports are free", func() bool { return slices.Equal(recTPorts(), before) })

	if err := vm.Flush(); err != nil {
		t.Error(err)
	}
	if _, err := os.Stat(vm.instancePath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("VM folder after the flush: %v", err)
	}
}

// Bug: the command "check" read the map of namespaces with no lock.
func TestAndroidConfiguredAny(t *testing.T) {
	ns := nsTNew(t, "droid")
	if androidConfiguredAny() {
		t.Error("androidConfiguredAny() = true with no Android configuration")
	}

	nsTRace(
		func(int) { androidConfiguredAny() },
		func(i int) { GetOrCreateNamespace("n" + strconv.Itoa(i%5)) },
	)

	runCmdOK(t, ns, "vm config android-avd x")
	if !androidConfiguredAny() {
		t.Error("androidConfiguredAny() = false with an Android configuration")
	}
}

// Bug: the command "check" read the map of namespaces with no lock, also after it found an Android configuration.
func TestCheckAndroidRuntime(t *testing.T) {
	ns := nsTNew(t, "droid")
	for name := range externalDependencies {
		nsTTool(t, name, "echo kvm version 99.0 99.0")
	}
	nsTTool(t, "emulator", "exit 0")
	runCmdOK(t, ns, "vm config android-avd x")

	check := func(want string) {
		t.Helper()

		ring := vmcTLog(t, log.INFO)
		done := make(chan error, 1)
		go func() { done <- checkExternal() }()
		for running := true; running; {
			namespaceLock.Lock()
			namespaces["alias"] = ns
			namespaceLock.Unlock()

			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("checkExternal() = %v", err)
				}
				running = false
			default:
			}
		}
		namespaceLock.Lock()
		delete(namespaces, "alias")
		namespaceLock.Unlock()

		if got := strings.Join(ring.Dump(), ""); !strings.Contains(got, want) {
			t.Errorf("log = %q, want %q", got, want)
		}
	}

	check("android runtime unavailable: android adb not found")
	nsTTool(t, "adb", "exit 0")
	check("android runtime available")
}

// Bug: a relaunch replaced the kill channel while the goroutine of the old
// emulator read it, which was a data race.
func TestAndroidRelaunchWhileExiting(t *testing.T) {
	dir := t.TempDir()
	first, end := filepath.Join(dir, "first"), filepath.Join(dir, "end")
	// the first emulator waits for the file end, and the second one runs
	vm := recTAndroid(t, "[ -e "+first+" ] && exec sleep 60; : > "+first+"; while [ ! -e "+end+" ]; do sleep 0.01; done; exit 3", nil)
	if err := os.Mkdir(vm.instancePath, 0o755); err != nil {
		t.Fatal(err)
	}
	recTQMP(t, vm.path("qmp"), nil)
	if err := vm.Launch(); err != nil {
		t.Fatal(err)
	}

	// The first emulator cannot release its ports, so the goroutines of its
	// launch do not end before the relaunch.
	androidPortMu.Lock()
	unlock := sync.OnceFunc(androidPortMu.Unlock)
	defer unlock()

	if err := os.WriteFile(end, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	polltest.Until(t, "state ERROR", func() bool { return vm.GetState() == VM_ERROR })
	if err := os.Remove(vm.path("name")); err != nil {
		t.Fatal(err)
	}

	started := make(chan error, 1)
	go func() { started <- vm.Start() }()
	polltest.Until(t, "relaunch wrote the VM name", func() bool {
		_, err := os.Stat(vm.path("name"))
		return err == nil
	})
	unlock()
	if err := <-started; err != nil {
		t.Fatal(err)
	}

	polltest.Within(t, "kill", func() {
		if err := vm.Kill(); err != nil {
			t.Error(err)
		}
	})
	if got := vm.GetState(); got != VM_QUIT {
		t.Errorf("state after the kill = %v, want QUIT", got)
	}
}

// Bug: the exit of the emulator of a failed launch set the state of the VM after
// a new start, so a VM with a running emulator had the state QUIT.
func TestAndroidExitOfOldEmulator(t *testing.T) {
	for _, tc := range []struct{ name, script string }{
		{"killed", "kill -9 $$"},
		{"error", "exit 3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vm := recTAndroid(t, "", nil)
			if err := os.Mkdir(vm.instancePath, 0o755); err != nil {
				t.Fatal(err)
			}
			before := recTPorts()
			console, _, err := reserveAndroidPortPair(0)
			if err != nil {
				t.Fatal(err)
			}
			grpc, err := reserveAndroidGRPCPort(0)
			if err != nil {
				t.Fatal(err)
			}
			logFile, err := os.Create(filepath.Join(t.TempDir(), "log"))
			if err != nil {
				t.Fatal(err)
			}

			old := exec.Command("sh", "-c", tc.script)
			if err := old.Start(); err != nil {
				t.Fatal(err)
			}
			vm.cmd, vm.State = &exec.Cmd{}, VM_RUNNING // the new emulator
			vm.lock.Unlock()

			done, _ := vm.waitForExit(old, logFile, console, grpc)
			polltest.Within(t, "the exit", func() { <-done })
			if got := vm.GetState(); got != VM_RUNNING || vm.Tag("error") != "" {
				t.Errorf("state %v and error tag %q after the exit of the old emulator, want RUNNING and none", got, vm.Tag("error"))
			}
			if diff := cmp.Diff(before, recTPorts()); diff != "" {
				t.Errorf("reserved ports (-want +got):\n%s", diff)
			}
			if err := logFile.Close(); !errors.Is(err, os.ErrClosed) {
				t.Errorf("close of the log file: %v, want %v", err, os.ErrClosed)
			}
		})
	}
}

func TestAndroidLaunchErrors(t *testing.T) {
	folder := func(name string) func(*testing.T, *AndroidVM) {
		return func(t *testing.T, vm *AndroidVM) {
			if err := os.MkdirAll(vm.path(name), 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}
	reserve := func(min, max int) func(*testing.T, *AndroidVM) {
		return func(*testing.T, *AndroidVM) {
			androidPortMu.Lock()
			defer androidPortMu.Unlock()
			for port := min; port <= max; port++ {
				androidReservedPort[port] = true
			}
		}
	}

	for _, tc := range []struct {
		name string
		cfg  func(*VMConfig)
		prep func(*testing.T, *AndroidVM)
		want string
	}{
		{"alias", nil, func(t *testing.T, vm *AndroidVM) {
			if err := os.MkdirAll(filepath.Join(*f_base, "namespaces", vm.Namespace, vm.UUID), 0o755); err != nil {
				t.Fatal(err)
			}
		}, "createInstancePathAlias: "},
		{"no adb", func(c *VMConfig) { c.ADBPath = "/no/adb" }, nil, "android config invalid: android adb not found"},
		{"snapshot", func(c *VMConfig) { c.Snapshot, c.Disks = true, DiskConfigs{{Path: "/no/disk"}} }, nil, "unable to snapshot /no/disk"},
		{"bridge", func(c *VMConfig) { c.Networks = NetConfigs{{Bridge: "br", VLAN: 1}} }, nil, "unable to create android tap 0: unable to get bridge br"},
		{"taps file", func(c *VMConfig) { c.Networks = NetConfigs{{Bridge: "br", VLAN: 1, Tap: "t0"}} }, folder("taps"), "unable to write android taps"},
		{"bond", func(c *VMConfig) { c.Bonds = BondConfigs{{Interfaces: []int{0, 1}}} }, nil, "unable to create android bond 0: interface 0 not found"},
		{"bonds file", func(c *VMConfig) { c.Bonds = BondConfigs{{Created: true}} }, folder("bonds"), "unable to write android bonds"},
		{"console ports", nil, reserve(MinAndroidConsolePort, MaxAndroidConsolePort+1), "at most 64 concurrent"},
		{"gRPC ports", nil, reserve(MinAndroidGRPCPort, MaxAndroidGRPCPort), "unable to reserve android gRPC port"},
		{"log", nil, folder("android-emulator.log"), "unable to open android emulator log"},
		{"override", func(c *VMConfig) { c.QemuOverride = QemuOverrides{{"-usb", `-usb "`}} }, nil, "unable to apply qemu-override: a double quote has no end"},
		{"emulator", func(c *VMConfig) { c.EmulatorPath = "/etc/passwd" }, nil, "unable to start android emulator"},
		{"QMP", nil, nil, "unable to connect to android QMP socket: android qmp timeout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vm := recTAndroid(t, "exec sleep 60", tc.cfg)
			if tc.prep != nil {
				tc.prep(t, vm)
			}
			before := recTPorts()

			err := vm.Launch()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Launch() = %v, want %q", err, tc.want)
			}
			// Bug: the launch did not wait for the end of the emulator. One launch
			// shows it about 1 time in 20.
			for i := 0; tc.name == "QMP" && i < 100; i++ {
				if killErr := syscall.Kill(vm.Pid, 0); killErr != syscall.ESRCH {
					t.Fatalf("signal to the emulator after %v starts: %v, want no process", i, killErr)
				}
				if err = vm.Start(); err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("Start() = %v, want %q", err, tc.want)
				}
			}
			if vm.GetState() != VM_ERROR || vm.Tag("error") != err.Error() {
				t.Errorf("state %v and error tag %q, want ERROR and %q", vm.GetState(), vm.Tag("error"), err)
			}
			polltest.Until(t, "ports are free", func() bool { return slices.Equal(recTPorts(), before) })
		})
	}
}

func TestAndroidQMPErrors(t *testing.T) {
	kvm, _ := newTestKVM(t, func(map[string]interface{}) interface{} { return map[string]interface{}{"error": "x"} })
	vm := &AndroidVM{BaseVM: kvm.BaseVM, q: kvm.q}

	for _, tc := range []struct {
		state VMState
		run   func() error
		want  string
	}{
		{VM_PAUSED, vm.Start, "unable to start android VM: "},
		{VM_RUNNING, vm.Stop, "unable to stop android VM: "},
	} {
		vm.State = tc.state
		err := tc.run()
		if err == nil || !strings.HasPrefix(err.Error(), tc.want) {
			t.Fatalf("error %v, want %q", err, tc.want)
		}
		if vm.State != tc.state || vm.Tags["error"] != err.Error() {
			t.Errorf("state %v and error tag %q, want %v and %q", vm.State, vm.Tags["error"], tc.state, err)
		}
	}
}

func TestAndroidConflicts(t *testing.T) {
	base := func(name, uuid string, snapshot bool) *BaseVM {
		return &BaseVM{Name: name, BaseConfig: BaseConfig{UUID: uuid, Snapshot: snapshot}}
	}
	disk, other := KVMConfig{Disks: DiskConfigs{{Path: "/d"}}}, KVMConfig{Disks: DiskConfigs{{Path: "/e"}}}

	for _, tc := range []struct {
		name     string
		snapshot bool
		vm       VM
		want     string
	}{
		{"Android", false, &AndroidVM{BaseVM: base("b", "2", false)}, ""},
		{"Android name", false, &AndroidVM{BaseVM: base("a", "2", false)}, "duplicate VM name"},
		{"Android UUID", false, &AndroidVM{BaseVM: base("b", "1", false)}, "duplicate VM UUID"},
		{"Android disk", false, &AndroidVM{BaseVM: base("b", "2", false), KVMConfig: disk}, "disk conflict with android vm a"},
		{"Android disk, first snapshot", true, &AndroidVM{BaseVM: base("b", "2", false), KVMConfig: disk}, "disk conflict with android vm a"},
		{"Android disk, second snapshot", false, &AndroidVM{BaseVM: base("b", "2", true), KVMConfig: disk}, "disk conflict with android vm a"},
		{"Android disk, both snapshots", true, &AndroidVM{BaseVM: base("b", "2", true), KVMConfig: disk}, ""},
		{"Android other disk", false, &AndroidVM{BaseVM: base("b", "2", false), KVMConfig: other}, ""},
		{"KVM", false, &KvmVM{BaseVM: base("b", "2", false)}, ""},
		{"KVM UUID", false, &KvmVM{BaseVM: base("b", "1", false)}, "duplicate VM UUID"},
		{"KVM disk", false, &KvmVM{BaseVM: base("b", "2", false), KVMConfig: disk}, "disk conflict with android vm a"},
		{"KVM disk, both snapshots", true, &KvmVM{BaseVM: base("b", "2", true), KVMConfig: disk}, ""},
		{"container", false, &ContainerVM{BaseVM: base("b", "2", false)}, ""},
		{"container name", false, &ContainerVM{BaseVM: base("a", "2", false)}, "duplicate VM name"},
		{"no VM", false, nil, "unknown VM type"},
	} {
		vm := &AndroidVM{BaseVM: base("a", "1", tc.snapshot), KVMConfig: disk}
		err := vm.Conflicts(tc.vm)
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: error %v, want %q", tc.name, err, tc.want)
		}
	}
}

func TestAndroidFlushErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		root bool
		net  NetConfig
		log  string
		want string
	}{
		{"no tap", false, NetConfig{Bridge: "br"}, "", ""},
		{"disconnected tap that is gone", false, NetConfig{Tap: "recgone", VLAN: DisconnectedVLAN}, "leaked android tap recgone", ""},
		{"bridge that is gone", false, NetConfig{Tap: "recgone", Bridge: "br"}, "", ""},
		{"tap that is not on the bridge", true, NetConfig{Tap: "recgone", Bridge: "lo"}, "leaked android tap recgone", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nsTRegistry(t)
			if tc.root {
				recTBridge(t)
			}
			ring := vmcTLog(t, log.ERROR)

			dir := filepath.Join(*f_base, "1")
			if err := os.Mkdir(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			vm := &AndroidVM{BaseVM: &BaseVM{instancePath: dir, Namespace: "n", BaseConfig: BaseConfig{UUID: "u", Networks: NetConfigs{tc.net}}}}

			err := vm.Flush()
			_, stat := os.Stat(dir)
			if tc.want == "" && (err != nil || !errors.Is(stat, os.ErrNotExist)) {
				t.Errorf("Flush() = %v, and the VM folder gives %v; want no error and no folder", err, stat)
			}
			if tc.want != "" && (err == nil || !strings.HasPrefix(err.Error(), tc.want) || stat != nil) {
				t.Errorf("Flush() = %v, and the VM folder gives %v; want %q and the folder", err, stat, tc.want)
			}
			if got := strings.Join(ring.Dump(), ""); (tc.log == "") != (got == "") || !strings.Contains(got, tc.log) {
				t.Errorf("log = %q, want %q", got, tc.log)
			}
		})
	}
}

// recTTaps lists the tap devices of minimega in the network namespace of the test.
func recTTaps(t *testing.T) []string {
	t.Helper()

	ifaces, err := net.Interfaces()
	if err != nil {
		t.Fatal(err)
	}

	var taps []string
	for _, iface := range ifaces {
		if strings.HasPrefix(iface.Name, "mega_tap") {
			taps = append(taps, iface.Name)
		}
	}

	return taps
}

func TestAndroidAddNIC(t *testing.T) {
	const (
		netdev = "netdev_add type=tap,id=TAP,ifname=TAP,script=no,downscript=no"
		device = "device_add id=TAP,netdev=TAP,bus=pci.1,driver=virtio-net-pci,mac=MAC"
	)

	for _, tc := range []struct {
		name  string
		nic   NetConfig
		fail  string      // the HMP command that fails
		reply interface{} // the reply to that command
		want  string
		lines []string
	}{
		{"QinQ", NetConfig{Bridge: "lo", VLAN: 5, QinQ: true}, "", nil, "", []string{netdev, device}},
		{"KVM driver", NetConfig{Bridge: "lo", VLAN: 5, Driver: DefaultKVMDriver}, "", nil, "", []string{netdev, device}},
		{"netdev_add text", NetConfig{Bridge: "lo", VLAN: 5}, "netdev_add", ret("no\r\n"), "android qmp netdev_add failed: no", []string{netdev}},
		{"device_add text", NetConfig{Bridge: "lo", VLAN: 5}, "device_add", ret("no\r\n"), "android qmp device_add failed: no",
			[]string{netdev, device, "netdev_del TAP"}},
		{"device_add error", NetConfig{Bridge: "lo", VLAN: 5}, "device_add", map[string]interface{}{"error": "x"}, "received nil response",
			[]string{netdev, device, "netdev_del TAP"}},
		{"no QMP", NetConfig{Bridge: "lo", VLAN: 5}, "", nil, "qmp is not ready", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testenv.NetNS(t)
			nsTRegistry(t)
			recTBridge(t)

			var tap, mac string
			kvm, f := newTestKVM(t, func(cmd map[string]interface{}) interface{} {
				line, _ := cmd["arguments"].(map[string]interface{})["command-line"].(string)
				if tc.fail != "" && strings.HasPrefix(line, tc.fail) {
					return tc.reply
				}
				return ret("")
			})
			vm := &AndroidVM{BaseVM: kvm.BaseVM, q: kvm.q}
			if tc.want == "qmp is not ready" {
				vm.q = qmp.Conn{}
			}

			err := vm.AddNIC(tc.nic)
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || err.Error() != tc.want) {
				t.Errorf("AddNIC() = %v, want %q", err, tc.want)
			}

			// each line has a random name or a random MAC
			var lines []string
			for _, line := range hmpLines(f) {
				if _, after, ok := strings.Cut(line, "ifname="); ok {
					tap, _, _ = strings.Cut(after, ",")
				}
				if _, after, ok := strings.Cut(line, ",mac="); ok {
					mac = after
				}
				line = strings.ReplaceAll(line, tap, "TAP")
				if mac != "" {
					line = strings.ReplaceAll(line, mac, "MAC")
				}
				lines = append(lines, line)
			}
			if diff := cmp.Diff(tc.lines, lines); diff != "" {
				t.Errorf("HMP commands (-want +got):\n%s", diff)
			}

			if tc.want != "" {
				reapTaps()
				if len(vm.Networks) != 0 {
					t.Errorf("networks after a failure = %+v, want none", vm.Networks)
				}
				if taps := recTTaps(t); len(taps) != 0 {
					t.Errorf("tap devices after a failure = %q, want none", taps)
				}
				return
			}

			want := tc.nic
			want.Tap, want.MAC, want.GeneratedMAC, want.Driver = tap, mac, true, DefaultAndroidNetDriver
			if diff := cmp.Diff(NetConfigs{want}, vm.Networks); diff != "" {
				t.Errorf("networks (-want +got):\n%s", diff)
			}
			if _, err := net.ParseMAC(mac); err != nil {
				t.Errorf("MAC address: %v", err)
			}
			if got, err := os.ReadFile(vm.path("taps")); err != nil || string(got) != tap {
				t.Errorf("taps file = %q, %v; want %q", got, err, tap)
			}
			if taps := recTTaps(t); !slices.Equal(taps, []string{tap}) {
				t.Errorf("tap devices = %q, want %q", taps, tap)
			}

			if err := vm.Flush(); err != nil {
				t.Error(err)
			}
			reapTaps()
			if taps := recTTaps(t); len(taps) != 0 {
				t.Errorf("tap devices after the flush = %q, want none", taps)
			}
		})
	}
}

func TestAndroidAddNICErrors(t *testing.T) {
	for _, tc := range []struct {
		name   string
		script string
		nic    NetConfig
		want   string
	}{
		{"bridge", "exit 1", NetConfig{Bridge: "br", VLAN: 5}, "unable to get bridge br"},
		{"port", `case "$*" in *add-port*) echo refused; exit 1 ;; esac`, NetConfig{Bridge: "lo", VLAN: 5}, "unable to add android tap mega_tap"},
		{"QinQ", `case "$*" in *dot1q-tunnel*) echo refused; exit 1 ;; esac`, NetConfig{Bridge: "lo", VLAN: 5, QinQ: true}, "unable to add android tap mega_tap"},
		{"taps file", "exit 0", NetConfig{Bridge: "lo", VLAN: 5}, "unable to write android taps"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testenv.NetNS(t)
			nsTRegistry(t)
			if tc.nic.Bridge == "lo" {
				recTBridge(t)
			}
			nsTTool(t, "ovs-vsctl", tc.script)

			kvm, f := newTestKVM(t, hmpHandler(func(string) string { return "" }))
			vm := &AndroidVM{BaseVM: kvm.BaseVM, q: kvm.q}
			vm.State = VM_RUNNING
			added := tc.name == "taps file"
			if added {
				if err := os.Mkdir(vm.path("taps"), 0o755); err != nil {
					t.Fatal(err)
				}
			}

			if err := vm.AddNIC(tc.nic); err == nil || !strings.HasPrefix(err.Error(), tc.want) {
				t.Errorf("AddNIC() = %v, want %q", err, tc.want)
			}
			// Bug: the state was ERROR, but the emulator still ran.
			if vm.State != VM_RUNNING {
				t.Errorf("state %v, want %v", vm.State, VM_RUNNING)
			}
			if added {
				// the emulator has the interface, so the record stays
				if len(vm.Networks) != 1 {
					t.Errorf("networks %+v, want the new one", vm.Networks)
				}
				return
			}
			if len(vm.Networks) != 0 || len(hmpLines(f)) != 0 {
				t.Errorf("networks %+v and HMP commands %q, want none", vm.Networks, hmpLines(f))
			}
			reapTaps()
			if taps := recTTaps(t); len(taps) != 0 {
				t.Errorf("tap devices = %q, want none", taps)
			}
		})
	}
}

func TestAndroidLaunchNIC(t *testing.T) {
	testenv.NetNS(t)
	vm := recTAndroid(t, `echo "$*"; exec sleep 60`, func(c *VMConfig) { c.Networks = NetConfigs{{Bridge: "lo", VLAN: 5}} })
	recTBridge(t)
	if err := os.Mkdir(vm.instancePath, 0o755); err != nil {
		t.Fatal(err)
	}
	recTQMP(t, vm.path("qmp"), nil)
	if err := vm.Launch(); err != nil {
		t.Fatal(err)
	}

	tap := vm.Networks[0].Tap
	if taps := recTTaps(t); tap == "" || !slices.Equal(taps, []string{tap}) {
		t.Errorf("tap devices = %q, want %q", taps, tap)
	}
	if got, err := os.ReadFile(vm.path("taps")); err != nil || string(got) != tap {
		t.Errorf("taps file = %q, %v; want %q", got, err, tap)
	}
	polltest.Until(t, "emulator got the tap", func() bool {
		b, err := os.ReadFile(vm.path("android-emulator.log"))
		return err == nil && strings.Contains(string(b), "ifname="+tap+" ")
	})

	polltest.Within(t, "kill", func() {
		if err := vm.Kill(); err != nil {
			t.Error(err)
		}
	})
	if err := vm.Flush(); err != nil {
		t.Error(err)
	}
	reapTaps()
	if taps := recTTaps(t); len(taps) != 0 {
		t.Errorf("tap devices after the flush = %q, want none", taps)
	}
}

func TestAndroidPortBusy(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	busy := l.Addr().(*net.TCPAddr).Port
	before := recTPorts()

	if port, err := reserveAndroidPort(uint64(busy), 1, busy, 1, false, nil); err == nil {
		t.Errorf("reserved port %v, which is in use", port)
	}
	if port, err := reserveAndroidPort(uint64(busy-1), 1, busy-1, 1, true, nil); err == nil {
		t.Errorf("reserved port %v, but the port after it is in use", port)
	}
	if console, _, err := reserveAndroidPortPair(MinAndroidConsolePort + 1); err == nil {
		t.Errorf("reserved console port %v from an odd base", console)
	}
	if diff := cmp.Diff(before, recTPorts()); diff != "" {
		t.Errorf("reserved ports (-want +got):\n%s", diff)
	}
}

func TestAndroidDependencies(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	tool := func(name string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\necho kvm\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	tool("emulator")
	if err := os.Mkdir(filepath.Join(dir, "x.avd"), 0o755); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		cfg  AndroidConfig
		tool string // added before the check
		want string
	}{
		{AndroidConfig{ConsoleBasePort: 5555}, "", "android-console-base-port must be 0 or an even port"},
		{AndroidConfig{SDKPath: "/no/sdk"}, "", "android sdk path invalid"},
		{AndroidConfig{EmulatorPath: "other"}, "", "android emulator not found"},
		{AndroidConfig{EmulatorPath: "/no/emulator"}, "", "android emulator not found"},
		{AndroidConfig{}, "", "android adb not found"},
		{AndroidConfig{}, "adb", "android requires kvm"},
		{AndroidConfig{AVDDir: dir, AVDName: "y"}, "lsmod", "android avd invalid"},
		{AndroidConfig{AVDDir: dir, AVDName: "x", EmulatorPath: "emulator"}, "", ""},
	} {
		if tc.tool != "" {
			tool(tc.tool)
		}
		err := checkAndroidDependencies(tc.cfg)
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.HasPrefix(err.Error(), tc.want)) {
			t.Errorf("checkAndroidDependencies(%+v) = %v, want %q", tc.cfg, err, tc.want)
		}
	}
}

func TestAndroidProcStatsErrors(t *testing.T) {
	for pid, want := range map[int]string{0: "android VM has no PID", 1 << 30: "unable to read process stat"} {
		vm := &AndroidVM{BaseVM: &BaseVM{Pid: pid}}
		if _, err := vm.ProcStats(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("ProcStats() of PID %v = %v, want %q", pid, err, want)
		}
	}
}
