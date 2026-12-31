// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
)

// Bug: vm flush could not remove a VM whose launch failed at its bridge.
func TestKVMFlushAfterBridgeError(t *testing.T) {
	vm := kvmTNew(t, "exit 1", func(c *VMConfig) {
		c.Networks = NetConfigs{{Bridge: "br", VLAN: 1}, {Bridge: "br", VLAN: 2}}
	})
	ns := GetOrCreateNamespace(vm.Namespace)
	ns.VMs.m[vm.ID] = vm

	if err := vm.Launch(); err == nil {
		t.Fatal("the launch with no bridge succeeded")
	}
	runCmdOK(t, ns, "vm flush vm0")

	if len(ns.VMs.m) != 0 {
		t.Errorf("VMs after the flush: %v, want none", ns.VMs.m)
	}
	if _, err := os.Stat(vm.instancePath); !os.IsNotExist(err) {
		t.Errorf("instance folder after the flush: %v, want none", err)
	}
}

// Bug: a VM that started again kept the records of the drives of its old QEMU.
func TestKVMRelaunchHasNoHotplug(t *testing.T) {
	vm, _ := kvmTCanLaunch(t, "exec sleep 60", nil)
	if err := vm.Launch(); err != nil {
		t.Fatal(err)
	}
	if err := vm.Start(); err != nil {
		t.Fatal(err)
	}
	vm.lock.Lock()
	vm.hotplug[0] = vmHotplug{"/img", "1.1"}
	vm.lock.Unlock()

	if err := vm.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := vm.Start(); err != nil {
		t.Fatal(err)
	}
	if got := vm.HotplugInfo(); len(got) != 0 {
		t.Errorf("drives of the new QEMU: %v, want none", got)
	}
}

// Bug: the error of a bare-metal QEMU that refused its arguments had no output
// of QEMU, and did not name the log that has it.
func TestKVMLaunchBaremetalNoQMP(t *testing.T) {
	vm := kvmTNew(t, `echo "no such machine" >&2; echo > "$0.ready"; exit 1`, func(c *VMConfig) {
		c.Baremetal, c.KernelPath = true, "/kernel"
	})
	kvmTRefuseQMP(t, vm)

	var err error
	polltest.Within(t, "the launch to fail", func() { err = vm.Launch() })
	if want := "qmp timeout. qemu output: see " + vm.path("qemu.log"); err == nil || !strings.HasSuffix(err.Error(), want) {
		t.Errorf("launch error %v, want %q at its end", err, want)
	}
	if got, err := os.ReadFile(vm.path("qemu.log")); err != nil || string(got) != "no such machine\n" {
		t.Errorf("log of QEMU: %q, %v, want its error", got, err)
	}
}

// Bug: a start that the new process of a VM refused gave the state ERROR (Android
// kept QUIT). Then vm kill did not work, and the next start made a second process.
func TestStartRefusedAfterRelaunch(t *testing.T) {
	type handler = func(map[string]interface{}) interface{}

	for _, tc := range []struct {
		name string
		vm   func(*testing.T, handler) VM
	}{
		{"kvm", func(t *testing.T, h handler) VM {
			vm := kvmTNew(t, "exec sleep 60", nil)
			kvmTServeQMP(t, vm.path("qmp"), h)
			return vm
		}},
		{"android", func(t *testing.T, h handler) VM {
			vm := recTAndroid(t, "exec sleep 60", nil)
			if err := os.Mkdir(vm.instancePath, 0o755); err != nil {
				t.Fatal(err)
			}
			recTQMP(t, vm.path("qmp"), h)
			return vm
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var refuse atomic.Bool
			vm := tc.vm(t, func(cmd map[string]interface{}) interface{} {
				if cmd["execute"] == "cont" && refuse.Load() {
					return map[string]interface{}{"error": map[string]interface{}{"desc": "not now"}}
				}
				return ret(map[string]interface{}{})
			})
			ns := GetOrCreateNamespace(vm.GetNamespace())
			ns.VMs.m[vm.GetID()] = vm

			var pids []int // each process of the VM
			t.Cleanup(func() {
				for _, pid := range pids {
					syscall.Kill(pid, syscall.SIGKILL)
				}
				recTStopped(t, ").waitForExit")
			})
			start := func() error {
				err := vm.Start()
				if pid := vm.GetPID(); !slices.Contains(pids, pid) {
					pids = append(pids, pid)
				}
				return err
			}
			// refused starts the VM, and returns the PID of the process that refuses
			refused := func(when string) int {
				t.Helper()
				if err := start(); err == nil || !strings.Contains(err.Error(), "not now") || vm.Tag("error") != err.Error() {
					t.Errorf("%v: error %v with the tag %q, want the refusal of the process", when, err, vm.Tag("error"))
				}
				if got := vm.GetState(); got != VM_PAUSED {
					t.Errorf("%v: state %v, want %v", when, got, VM_PAUSED)
				}
				if got, err := os.ReadFile(filepath.Join(vm.GetInstancePath(), "state")); err != nil || string(got) != "PAUSED" {
					t.Errorf("%v: state file %q, %v, want PAUSED", when, got, err)
				}
				if err := syscall.Kill(vm.GetPID(), 0); err != nil {
					t.Errorf("%v: signal to the process: %v", when, err)
				}
				return vm.GetPID()
			}
			kill := func() {
				t.Helper()
				polltest.Within(t, "the kill", func() {
					if err := vm.Kill(); err != nil {
						t.Error(err)
					}
				})
				if got := vm.GetState(); got != VM_QUIT {
					t.Fatalf("state after the kill: %v, want %v", got, VM_QUIT)
				}
				if err := syscall.Kill(vm.GetPID(), 0); err != syscall.ESRCH {
					t.Errorf("signal to the killed process: %v, want no process", err)
				}
			}

			if err := vm.Launch(); err != nil {
				t.Fatal(err)
			}
			if err := start(); err != nil {
				t.Fatal(err)
			}
			kill()

			refuse.Store(true)
			second := refused("start after the kill")
			if pid := refused("one more start"); pid != second {
				t.Errorf("PID after one more start: %v, want the PID %v of the process that runs", pid, second)
			}
			runCmdOK(t, ns, "vm flush")
			if ns.VMs.m[vm.GetID()] == nil {
				t.Error("vm flush removed a VM that has a process")
			}
			kill()

			// the process can also end with no vm kill
			third := refused("start after the second kill")
			if err := syscall.Kill(third, syscall.SIGKILL); err != nil {
				t.Fatal(err)
			}
			polltest.Until(t, "state QUIT", func() bool { return vm.GetState() == VM_QUIT })

			refuse.Store(false)
			if err := start(); err != nil {
				t.Fatal(err)
			}
			if pid := vm.GetPID(); pid == third || vm.GetState() != VM_RUNNING {
				t.Errorf("last start: state %v with the PID %v, want %v with a new PID", vm.GetState(), pid, VM_RUNNING)
			}
			kill()
		})
	}
}

// Bug: a container whose freezer refused a start or a stop got the state ERROR.
// Then vm kill did not work, and the next start made a second process.
func TestContainerFreezerErrors(t *testing.T) {
	vm, logs := ctrTLaunchable(t)
	ctrTUseHostTools(vm)
	if err := vm.Launch(); err != nil {
		t.Fatalf("launch: %v\n%v", err, logs)
	}
	pid := vm.GetPID()
	t.Cleanup(func() {
		if t.Failed() {
			syscall.Kill(vm.GetPID(), syscall.SIGKILL)
		}
		recTStopped(t, "(*ContainerVM).launch")
	})

	// a folder in the place of the file makes each write fail
	freezer := filepath.Join(vm.cgroup("freezer"), "freezer.state")
	block := func() {
		t.Helper()
		if err := os.Remove(freezer); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(freezer, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	unblock := func() {
		t.Helper()
		if err := os.Remove(freezer); err != nil {
			t.Fatal(err)
		}
	}
	fails := func(name string, run func() error, want string, state VMState) {
		t.Helper()
		if err := run(); err == nil || !strings.HasPrefix(err.Error(), want) || vm.Tag("error") != err.Error() {
			t.Errorf("%v: %v with the tag %q, want %q", name, err, vm.Tag("error"), want)
		}
		if got := vm.GetState(); got != state {
			t.Fatalf("state after the %v: %v, want %v", name, got, state)
		}
	}
	start := func() {
		t.Helper()
		if err := vm.Start(); err != nil {
			t.Fatal(err)
		}
		if got := vm.GetState(); got != VM_RUNNING {
			t.Fatalf("state after the start: %v, want %v", got, VM_RUNNING)
		}
	}

	block()
	fails("refused start", vm.Start, "unstartable: freezer: ", VM_BUILDING)
	unblock()
	start()
	block()
	fails("refused stop", vm.Stop, "unstoppable: freezer: ", VM_RUNNING)
	start()
	if got := vm.GetPID(); got != pid {
		t.Errorf("PID after the refused stop and a start: %v, want %v", got, pid)
	}
	unblock()
	ctrTKill(t, vm)
	ctrTReaped(t, vm)

	// the thaw of the second process can also fail, so the state changes before it
	start()
	if !strings.Contains(logs.String(), "state: QUIT -> PAUSED") {
		t.Error("the start of a container that quit did not set the state PAUSED before the thaw")
	}
	ctrTKill(t, vm)
	ctrTReaped(t, vm)
}

// Bug: when the thaw failed, vm kill waited forever for a frozen container
// while holding the lock on all VMs.
func TestContainerKillThawFails(t *testing.T) {
	for _, tc := range []struct {
		name    string
		state   VMState
		unified bool
		refused bool
		again   bool // a second kill, and not an exit, ends the container
	}{
		{"building", VM_BUILDING, false, true, false},
		{"paused", VM_PAUSED, false, true, true},
		{"running", VM_RUNNING, false, false, false},
		{"paused with cgroup v2", VM_PAUSED, true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vm, logs := ctrTLaunchable(t)
			if tc.unified {
				ctrTCgroup2(t)
			}
			ctrTUseHostTools(vm)
			if err := vm.Launch(); err != nil {
				t.Fatalf("launch: %v\n%v", err, logs)
			}
			t.Cleanup(func() {
				if t.Failed() {
					syscall.Kill(vm.Pid, syscall.SIGKILL)
				}
				recTStopped(t, "(*ContainerVM).launch")
			})
			if tc.state != VM_BUILDING {
				if err := vm.Start(); err != nil {
					t.Fatal(err)
				}
			}
			if tc.state == VM_PAUSED {
				if err := vm.Stop(); err != nil {
					t.Fatal(err)
				}
			}
			if got := vm.GetState(); got != tc.state {
				t.Fatalf("state before the kill: %v, want %v", got, tc.state)
			}

			freezer := filepath.Join(vm.cgroup("freezer"), "freezer.state")
			if tc.unified {
				// the files of a cgroup v2 cannot be replaced, so thaw in plain files
				dir, old, root := vm.cgroup("freezer"), cgroupRoot.Load(), t.TempDir()
				t.Cleanup(func() {
					cgroupRoot.Store(old)
					cgroupRemoveAll(dir)
				})
				cgroupRoot.Store(&root)
				freezer = filepath.Join(vm.cgroup("freezer"), "cgroup.freeze")
			}
			// a folder in the place of the file makes the thaw fail
			if err := os.RemoveAll(freezer); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(freezer, 0o755); err != nil {
				t.Fatal(err)
			}
			// the kernel does not take the process out of a plain file
			ctrTWrite(t, filepath.Join(vm.cgroup("freezer"), "cgroup.procs"), "")

			const want = "unable to thaw container: freezer: "
			var err error
			if !tc.refused {
				polltest.Within(t, "the kill", func() { err = vm.Kill() })
				if err != nil {
					t.Errorf("kill: %v", err)
				}
				if got, tag := vm.GetState(), vm.Tag("error"); got != VM_ERROR || !strings.HasPrefix(tag, want) {
					t.Errorf("state %v with the error tag %q, want %v with %q", got, tag, VM_ERROR, want)
				}
				ctrTReaped(t, vm)
				return
			}

			release := ctrTHold(t, vm)
			polltest.Within(t, "the kill", func() { err = vm.Kill() })
			if err == nil || !strings.HasPrefix(err.Error(), want) {
				t.Errorf("kill: %v, want %q", err, want)
			}
			if got := vm.GetState(); got != tc.state {
				t.Errorf("state after the refused kill: %v, want %v", got, tc.state)
			}

			if !tc.again {
				release()
				polltest.Until(t, "state ERROR", func() bool { return vm.GetState() == VM_ERROR })
				if got, want := vm.Tag("error"), "killed container: signal: killed"; got != want {
					t.Errorf("error tag %q, want %q", got, want)
				}
				ctrTReaped(t, vm)
				return
			}

			// the thaw works now
			if err := os.Remove(freezer); err != nil {
				t.Fatal(err)
			}
			killed := make(chan error, 1)
			go func() { killed <- vm.Kill() }()
			polltest.Until(t, "the container gets the second kill", func() bool {
				return strings.Count(logs.String(), "Killing VM ") == 2
			})
			release()
			polltest.Within(t, "the second kill", func() { err = <-killed })
			if got := vm.GetState(); err != nil || got != VM_QUIT {
				t.Errorf("second kill: %v with the state %v, want no error and %v", err, got, VM_QUIT)
			}
			ctrTReaped(t, vm)
		})
	}
}

// Bug: vm save of a VM that ended gave it the state PAUSED, so vm start and vm
// flush did not work on it. When the VM had no folder, the save ended minimega.
func TestVMSaveOfEndedVM(t *testing.T) {
	for _, tc := range []struct {
		state  VMState
		folder string // below the folder of the test
	}{
		{VM_QUIT, ""},
		{VM_ERROR, "gone"},
	} {
		t.Run(tc.state.String(), func(t *testing.T) {
			ns := nsTNew(t, "save-ended")
			vm, rec := nsTKVM(t, ns, 1, "vm0", tc.state, nil)
			vm.instancePath = filepath.Join(vm.instancePath, tc.folder)

			if got, want := runCmdErr(t, ns, "vm save vm0"), "vm not running: 1"; got != want {
				t.Errorf("error %q, want %q", got, want)
			}
			if got := vm.GetState(); got != tc.state {
				t.Errorf("state %v, want %v", got, tc.state)
			}
			if got := rec.executed("migrate"); len(got) != 0 {
				t.Errorf("migrations %v, want none", got)
			}
			runCmdOK(t, ns, "vm flush vm0")
			if len(ns.VMs.m) != 0 {
				t.Errorf("VMs after the flush: %v, want none", ns.VMs.m)
			}
		})
	}
}

// Bug: a vm save that QEMU refused gave a running VM the state PAUSED.
func TestVMSaveRefused(t *testing.T) {
	for _, state := range []VMState{VM_BUILDING, VM_RUNNING, VM_PAUSED} {
		t.Run(state.String(), func(t *testing.T) {
			ns := nsTNew(t, "save-refused")
			refuse := true
			vm, rec := nsTKVM(t, ns, 1, "vm0", state, func(cmd map[string]interface{}) interface{} {
				if refuse && cmd["execute"] == "migrate" {
					return map[string]interface{}{"error": map[string]interface{}{"desc": "not now"}}
				}
				return ret(map[string]interface{}{})
			})

			if got, want := runCmdErr(t, ns, "vm save vm0"), "migrate"; got != want {
				t.Errorf("error %q, want %q", got, want)
			}
			if got := vm.GetState(); got != state {
				t.Errorf("state after the refused save: %v, want %v", got, state)
			}

			refuse = false
			runCmdOK(t, ns, "vm save vm0")
			if got, n := vm.GetState(), len(rec.executed("migrate")); got != VM_PAUSED || n != 2 {
				t.Errorf("state after the second save: %v after %v migrate commands, want %v after 2", got, n, VM_PAUSED)
			}
		})
	}
}

// Bug: a start that the new QEMU refused saved no configuration, so recovery
// skipped the VM, and its QEMU had no owner.
func TestStartRefusedSavesConfig(t *testing.T) {
	vm := kvmTNew(t, "exec sleep 60", nil)
	kvmTServeQMP(t, vm.path("qmp"), func(cmd map[string]interface{}) interface{} {
		if cmd["execute"] == "cont" {
			return map[string]interface{}{"error": map[string]interface{}{"desc": "not now"}}
		}
		return ret(map[string]interface{}{})
	})
	ns := GetOrCreateNamespace(vm.Namespace)
	ns.VMs.m[vm.ID] = vm
	vm.State = VM_ERROR // a launch that failed saves no configuration
	vm.lock.Unlock()

	wantErr(t, ns.Start("vm0"), "not now")
	t.Cleanup(func() {
		if err := vm.Kill(); err != nil {
			t.Error(err)
		}
	})
	if got := vm.GetState(); got != VM_PAUSED {
		t.Errorf("state %v, want %v", got, VM_PAUSED)
	}
	if cfg, err := readSavedConfig(ns, filepath.Base(vm.instancePath)); err != nil || cfg.UUID != vm.UUID {
		t.Errorf("saved configuration: UUID %q, %v, want %q", cfg.UUID, err, vm.UUID)
	}
}

// Bug: recovery gave a VM in ERROR or QUIT no process, also when its QEMU ran.
// The next vm start then made a second QEMU.
func TestRecoverQEMUOfEndedState(t *testing.T) {
	for _, state := range []string{"ERROR", "QUIT"} {
		t.Run(state, func(t *testing.T) {
			ns := recTNamespace(t)
			uuid := recTVM(t, ns, 7, map[string]string{"name": "vm7", "config": "vm config backchannel false\n", "state": state})
			pid := recTQEMU(t, 7, uuid).Process.Pid
			recTQMP(t, filepath.Join(*f_base, "7", "qmp"), nil)

			if err := recoverState(); err != nil {
				t.Fatal(err)
			}
			vm := recTKVM(t, ns, 7)
			if got := vm.GetState(); got != VM_PAUSED || vm.GetPID() != pid {
				t.Fatalf("recovered VM: state %v and PID %v, want %v and %v", got, vm.GetPID(), VM_PAUSED, pid)
			}

			runCmdOK(t, ns, "vm flush")
			if ns.VMs.m[7] == nil {
				t.Error("vm flush removed a VM that has a process")
			}
			if err := vm.Start(); err != nil {
				t.Error(err)
			}
			if got := vm.GetState(); got != VM_RUNNING || vm.GetPID() != pid {
				t.Errorf("after the start: state %v and PID %v, want %v and %v", got, vm.GetPID(), VM_RUNNING, pid)
			}
			polltest.Within(t, "the kill", func() {
				if err := vm.Kill(); err != nil {
					t.Error(err)
				}
			})
			if got := vm.GetState(); got != VM_QUIT {
				t.Errorf("state after the kill: %v, want %v", got, VM_QUIT)
			}
		})
	}
}

// Bug: minimega ended when a launch could not make the folder of the VM, because
// it then could not write the state in the folder.
func TestLaunchWithoutFolder(t *testing.T) {
	image := filepath.Join(t.TempDir(), "base")
	if err := os.WriteFile(image, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		vm   func(*testing.T) VM
		want string // the error after the folder is there
	}{
		{"kvm", func(t *testing.T) VM {
			nsTTool(t, "qemu-img", `if [ "$1" = info ]; then
	echo '{"filename":"base","format":"qcow2","virtual-size":1,"actual-size":1}'
else
	for a; do last=$a; done
	: > "$last"
fi`)
			vm := kvmTNew(t, "", func(c *VMConfig) {
				c.QemuPath, c.Snapshot, c.Disks = "/", true, DiskConfigs{{Path: image}}
			})
			if err := os.Remove(vm.instancePath); err != nil {
				t.Fatal(err)
			}
			return vm
		}, "unable to start qemu"},
		{"container", func(t *testing.T) VM {
			setContainerInit(t, nil)
			vm := testContainer(t, false)
			file := filepath.Join(t.TempDir(), "file")
			if err := os.WriteFile(file, nil, 0o644); err != nil {
				t.Fatal(err)
			}
			vm.VolumePaths = map[string]string{"/v": filepath.Join(file, "v")}
			return vm
		}, "start container: mkdir"},
		{"android", func(t *testing.T) VM {
			return recTAndroid(t, "", func(c *VMConfig) {
				c.EmulatorPath, c.Snapshot, c.Disks = "/etc/passwd", true, DiskConfigs{{Path: image}}
			})
		}, "unable to start android emulator"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vm := tc.vm(t)
			dir := vm.GetInstancePath()
			if err := os.WriteFile(dir, nil, 0o644); err != nil {
				t.Fatal(err)
			}

			fails := func(name string, run func() error, want string) {
				t.Helper()
				if err := run(); err == nil || !strings.HasPrefix(err.Error(), want) || vm.Tag("error") != err.Error() {
					t.Errorf("%v: %v with the tag %q, want %q", name, err, vm.Tag("error"), want)
				}
				if got := vm.GetState(); got != VM_ERROR {
					t.Errorf("state after the %v: %v, want %v", name, got, VM_ERROR)
				}
				polltest.Within(t, "the kill", func() {
					if err := vm.Kill(); err == nil {
						t.Error("kill of a VM with no process succeeded")
					}
				})
			}
			fails("launch", vm.Launch, "unable to create VM dir: ")
			fails("start", vm.Start, "unable to create VM dir: ")

			// Bug: after the loss of a folder that a launch made, the next start
			// failed at the old link, and the disks kept the paths of lost snapshots.
			for _, when := range []string{"start with no file in the way", "start after the loss of the folder"} {
				if err := os.RemoveAll(dir); err != nil {
					t.Fatal(err)
				}
				fails(when, vm.Start, tc.want)
				if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
					t.Errorf("%v: folder of the VM: %v, %v, want a folder", when, fi, err)
				}
				alias := filepath.Join(*f_base, "namespaces", vm.GetNamespace(), vm.GetUUID())
				if got, err := os.Readlink(alias); err != nil || got != dir {
					t.Errorf("%v: link to the folder: %q, %v, want %q", when, got, err, dir)
				}

				var disks DiskConfigs
				switch vm := vm.(type) {
				case *KvmVM:
					disks = vm.Disks
				case *AndroidVM:
					disks = vm.Disks
				}
				for _, d := range disks {
					if _, err := os.Stat(d.SnapshotPath); err != nil {
						t.Errorf("%v: snapshot of the disk: %v", when, err)
					}
				}
			}
		})
	}
}
