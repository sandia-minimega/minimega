// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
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
	info("pid", strconv.Itoa(pid))
	info("android-no-window", "true")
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
	end := filepath.Join(t.TempDir(), "end")
	vm := recTAndroid(t, "[ -e "+end+" ] && exec sleep 60; while [ ! -e "+end+" ]; do sleep 0.01; done; exit 3", nil)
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
