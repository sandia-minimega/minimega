// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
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
