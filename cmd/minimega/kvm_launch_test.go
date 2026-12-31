// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// kvmTNew returns a new VM whose QEMU is a shell script. The VM is locked, as
// NewKVM leaves it for Launch.
func kvmTNew(t *testing.T, script string, change func(c *VMConfig)) *KvmVM {
	t.Helper()

	ns := nsTNew(t, "kvmt")

	delay := qmpConnectDelay
	qmpConnectDelay = time.Millisecond
	t.Cleanup(func() { qmpConnectDelay = delay })

	path := filepath.Join(t.TempDir(), "qemu")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	cfg := NewVMConfig()
	cfg.QemuPath = path
	cfg.Backchannel = false
	if change != nil {
		change(&cfg)
	}

	vm, err := NewKVM("vm0", ns.Name, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(vm.instancePath, 0o755); err != nil {
		t.Fatal(err)
	}

	return vm
}

// kvmTRefuseQMP accepts one QMP connection, and closes it when the QEMU script
// writes to the FIFO "$0.ready". Then nothing listens on the socket.
func kvmTRefuseQMP(t *testing.T, vm *KvmVM) {
	t.Helper()

	ready := vm.QemuPath + ".ready"
	if err := syscall.Mkfifo(ready, 0o600); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("unix", vm.path("qmp"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })

	go func() {
		c, err := l.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		os.ReadFile(ready)
		l.Close()
	}()
}

// Bug: after a failed QMP connection, launch read the output of QEMU while
// os/exec still copied it, and did not wait for all of it.
func TestKVMLaunchNoQMP(t *testing.T) {
	for _, tt := range []struct {
		name, script, want string
	}{
		{"exits", `echo "no such machine" >&2; echo > "$0.ready"; exit 1`, "no such machine\n"},
		{"runs", `echo noise >&2; echo > "$0.ready"; while :; do echo noise >&2; sleep 0.005; done`, "noise\n"},
		{"child keeps the pipe", `sleep 10 & echo "from the wrapper" >&2; echo > "$0.ready"; wait`, "from the wrapper\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			vm := kvmTNew(t, tt.script, nil)
			kvmTRefuseQMP(t, vm)

			var err error
			polltest.Within(t, "the launch to fail", func() { err = vm.Launch() })
			if want := "unable to connect to qmp socket: qmp timeout. qemu output: " + tt.want; err == nil || !strings.HasPrefix(err.Error(), want) {
				t.Fatalf("launch error %.200v, want %q", err, want)
			}
			if s := vm.GetState(); s != VM_ERROR {
				t.Errorf("state %v, want %v", s, VM_ERROR)
			}
			if got := vm.Tag("error"); got != err.Error() {
				t.Errorf("error tag %q, want %q", got, err)
			}
			if err := syscall.Kill(vm.Pid, 0); err != syscall.ESRCH {
				t.Errorf("signal to QEMU: %v, want no process", err)
			}
		})
	}
}

// Bug: a launch that copy and paste refused left the VM in the state BUILDING
// with no QEMU, and then vm kill waited for ever.
func TestKVMLaunchCopyPasteUnsupported(t *testing.T) {
	for _, tt := range []struct{ name, kvm, want string }{
		{"no version", "exit 1", "check qemu version failed"},
		{"old", `echo "QEMU emulator version 2.0.0"`, "qemu version does not meet minimum"},
		{"no vdagent", `case "$1" in -chardev) echo pipe ;; *) echo "QEMU emulator version 99.0.0" ;; esac`,
			"qemu does not have required chardev: qemu-vdagent"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			vm := kvmTNew(t, "exit 1", func(c *VMConfig) { c.BidirectionalCopyPaste = true })
			nsTTool(t, "kvm", tt.kvm)

			err := vm.Launch()
			if err == nil || !strings.HasPrefix(err.Error(), "bidirectional-copy-paste not supported. Please disable: "+tt.want) {
				t.Fatalf("launch error %v, want %q", err, tt.want)
			}

			done := make(chan struct{})
			go func() {
				defer close(done)
				vm.Kill()
			}()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Errorf("vm kill does not return, state %v", vm.GetState())
				// end the goroutine of the kill
				vm.lock.Lock()
				vm.State = VM_QUIT
				vm.cond.Signal()
				vm.lock.Unlock()
				<-done
				return
			}
			if s := vm.GetState(); s != VM_ERROR || vm.Tag("error") != err.Error() {
				t.Errorf("state %v with the tag %q, want %v with the error", s, vm.Tag("error"), VM_ERROR)
			}
		})
	}
}

// Bug: the goroutine that waits for vm kill read the kill channel with no lock,
// so it raced with a relaunch, which replaces the channel.
func TestKVMKillChannelOfRelaunch(t *testing.T) {
	vm := testRunningKVM(1, "vm0", "kvmt")
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill() })

	wait := make(chan bool)
	vm.waitToKill(cmd.Process, wait)
	old := vm.kill
	vm.kill = make(chan bool)
	close(old)

	polltest.Within(t, "the old QEMU to end", func() { cmd.Wait() })
	close(wait)
}

// kvmTServeQMP serves QMP on the socket at path until the test ends. A handler
// that returns a []interface{} sends each entry, so it can add events.
func kvmTServeQMP(t *testing.T, path string, handler func(map[string]interface{}) interface{}) *qmpRecorder {
	t.Helper()

	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}

	f := &qmpRecorder{}
	serve := func(c net.Conn) {
		defer c.Close()

		enc, dec := json.NewEncoder(c), json.NewDecoder(c)
		enc.Encode(map[string]interface{}{"QMP": map[string]interface{}{}})
		for {
			var cmd map[string]interface{}
			if dec.Decode(&cmd) != nil {
				return
			}
			if cmd["execute"] == "qmp_capabilities" {
				enc.Encode(qmpTCaps(cmd))
				continue
			}
			f.mu.Lock()
			f.cmds = append(f.cmds, cmd)
			f.mu.Unlock()

			resp := handler(cmd)
			out, ok := resp.([]interface{})
			if !ok {
				out = []interface{}{resp}
			}
			for _, v := range out {
				enc.Encode(v)
			}
		}
	}

	var (
		conns    []net.Conn
		servers  sync.WaitGroup
		accepted = make(chan struct{})
	)
	go func() {
		defer close(accepted)
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			conns = append(conns, c)
			servers.Add(1)
			go func() {
				defer servers.Done()
				serve(c)
			}()
		}
	}()

	// the close of a connection also ends the QMP reader of the VM
	t.Cleanup(func() {
		l.Close()
		<-accepted
		for _, c := range conns {
			c.Close()
		}
		servers.Wait()
	})

	return f
}

// kvmTCanLaunch is kvmTNew with a QMP server, so that the launch succeeds.
func kvmTCanLaunch(t *testing.T, script string, change func(c *VMConfig)) (*KvmVM, *qmpRecorder) {
	t.Helper()

	vm := kvmTNew(t, script, change)
	rec := kvmTServeQMP(t, vm.path("qmp"), func(cmd map[string]interface{}) interface{} {
		if cmd["execute"] == "cont" {
			return []interface{}{
				map[string]interface{}{"event": "RTC_CHANGE", "data": map[string]interface{}{"offset": 0}},
				map[string]interface{}{"event": "RESUME"},
				ret(map[string]interface{}{}),
			}
		}
		return ret(map[string]interface{}{})
	})
	t.Cleanup(func() {
		if vm.GetState()&VM_KILLABLE != 0 {
			if err := vm.Kill(); err != nil {
				t.Error(err)
			}
		}
	})

	return vm, rec
}

// The output of a bare-metal QEMU goes to its log, and the VM has no VNC.
func TestKVMLaunchBaremetal(t *testing.T) {
	vm, rec := kvmTCanLaunch(t, `echo out; echo err >&2; exec sleep 60`, func(c *VMConfig) {
		c.Baremetal, c.KernelPath = true, "/kernel"
	})
	if err := vm.Launch(); err != nil {
		t.Fatal(err)
	}
	if err := vm.Start(); err != nil {
		t.Fatal(err)
	}

	polltest.Until(t, "the log of QEMU", func() bool {
		data, _ := os.ReadFile(vm.path("qemu.log"))
		return string(data) == "out\nerr\n"
	})
	if vm.VNCPort != 0 || vm.vncShim != nil {
		t.Errorf("VNC shim on port %v, want none", vm.VNCPort)
	}
	if n := len(rec.executed("cont")); n != 1 {
		t.Errorf("%v cont commands, want 1", n)
	}
	if data, err := os.ReadFile(vm.path("name")); string(data) != "vm0" {
		t.Errorf("name file %q, error %v, want vm0", data, err)
	}
}

// kvmTShimCloses waits until nothing listens on the VNC port.
func kvmTShimCloses(t *testing.T, port int) {
	t.Helper()

	polltest.Until(t, "the VNC shim to close", func() bool {
		c, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
		if err == nil {
			c.Close()
		}
		return err != nil
	})
}
func TestKVMLaunchErrors(t *testing.T) {
	mkdir := func(name string) func(*testing.T, *KvmVM) {
		return func(t *testing.T, vm *KvmVM) {
			if err := os.Mkdir(vm.path(name), 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}
	baremetal := func(c *VMConfig) { c.Baremetal, c.KernelPath = true, "/kernel" }

	for _, tt := range []struct {
		name   string
		change func(c *VMConfig)
		setup  func(t *testing.T, vm *KvmVM)
		want   string
	}{
		{"snapshot", func(c *VMConfig) { c.Snapshot, c.Disks = true, DiskConfigs{{Path: "/none"}} },
			func(t *testing.T, vm *KvmVM) { nsTTool(t, "qemu-img", "echo no image; exit 1") }, "unable to snapshot /none"},
		{"alias", nil, func(t *testing.T, vm *KvmVM) {
			if err := vm.createInstancePathAlias(); err != nil {
				t.Fatal(err)
			}
		}, "already exists"},
		{"bridge", func(c *VMConfig) { c.Networks = NetConfigs{{Bridge: "br", VLAN: 1}} }, nil,
			"unable to create tap 0: unable to get bridge br"},
		{"taps file", func(c *VMConfig) { c.Networks = NetConfigs{{Bridge: "br", VLAN: 1, Tap: "t0"}} }, mkdir("taps"),
			"unable to write taps"},
		{"bond", func(c *VMConfig) { c.Bonds = BondConfigs{{Interfaces: []int{0}}} }, nil,
			"unable to create bond 0: interface 0 not found"},
		{"bonds file", func(c *VMConfig) { c.Bonds = BondConfigs{{Name: "b0", Created: true}} }, mkdir("bonds"),
			"unable to write bonds"},
		{"override", func(c *VMConfig) { c.QemuOverride = QemuOverrides{{"-usb", `-usb "`}} }, nil,
			"unable to apply qemu-override: a double quote has no end"},
		{"QEMU not on PATH", func(c *VMConfig) { c.QemuPath = "no-such-qemu" }, nil,
			`unable to launch VM: exec: "no-such-qemu"`},
		{"QEMU is a folder", func(c *VMConfig) { c.QemuPath = "/" }, nil, "unable to start qemu"},
		{"bare metal, QEMU is a folder", func(c *VMConfig) { baremetal(c); c.QemuPath = "/" }, nil, "unable to start qemu"},
		{"bare metal, log", baremetal, mkdir("qemu.log"), "unable to create bare-metal QEMU log"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			vm := kvmTNew(t, "exit 1", tt.change)
			if tt.setup != nil {
				tt.setup(t, vm)
			}

			err := vm.Launch()
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error %v, want %q", err, tt.want)
			}
			if s := vm.GetState(); s != VM_ERROR || vm.Tag("error") != err.Error() {
				t.Errorf("state %v with the tag %q, want %v with the error", s, vm.Tag("error"), VM_ERROR)
			}
			if vm.Pid != 0 {
				t.Errorf("PID %v, want no QEMU", vm.Pid)
			}
		})
	}
}

// kvmTStartAgain starts a VM in the state ERROR, and checks that it has a QEMU.
func kvmTStartAgain(t *testing.T, vm *KvmVM) {
	t.Helper()

	if err := vm.Start(); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(vm.Pid, 0); err != nil {
		vm.State = VM_QUIT // a kill in the cleanup would wait for ever
		t.Fatalf("start after the error: signal to QEMU: %v", err)
	}
	if s := vm.GetState(); s != VM_RUNNING {
		t.Errorf("start after the error: state %v, want %v", s, VM_RUNNING)
	}
}

func TestKVMRelaunch(t *testing.T) {
	vm, rec := kvmTCanLaunch(t, "exec sleep 60", nil)
	if err := vm.Launch(); err != nil {
		t.Fatal(err)
	}

	for i := 1; i <= 3; i++ {
		for range 2 { // the second start has no effect
			if err := vm.Start(); err != nil {
				t.Fatal(err)
			}
		}
		// the flag of a save of the QEMU before it, see below
		if vm.isSaving() {
			t.Error("a new QEMU counts as saved")
		}
		if n := len(rec.executed("cont")); n != i {
			t.Errorf("%v cont commands, want %v", n, i)
		}
		if err := vm.Kill(); err != nil {
			t.Fatal(err)
		}
		if s := vm.GetState(); s != VM_QUIT {
			t.Fatalf("state %v, want %v", s, VM_QUIT)
		}
		vm.setSaving(true) // a save that did not see the kill yet
		kvmTShimCloses(t, vm.VNCPort)
	}

	qemu := vm.QemuPath
	vm.QemuPath = "/"
	if err := vm.Start(); err == nil || !strings.HasPrefix(err.Error(), "unable to start qemu") {
		t.Errorf("start with a bad QEMU: error %v", err)
	}
	if s := vm.GetState(); s != VM_ERROR {
		t.Errorf("start with a bad QEMU: state %v, want %v", s, VM_ERROR)
	}

	vm.QemuPath, vm.ccDialed = qemu, true
	kvmTStartAgain(t, vm)
	if vm.ccDialed {
		t.Error("cc does not dial the serial port of the new QEMU")
	}
}

// seamTArgsScript is a QEMU that writes its arguments for seamTArgs.
const seamTArgsScript = `echo "$*" > "$0.tmp"; mv "$0.tmp" "$0.args"; exec sleep 60`

// seamTArgs waits for the arguments of the QEMU at path.
func seamTArgs(t *testing.T, path string) string {
	t.Helper()

	var args []byte
	polltest.Until(t, "QEMU wrote its arguments", func() bool {
		var err error
		args, err = os.ReadFile(path + ".args")
		return err == nil
	})
	return string(args)
}

// seamTQemuImg puts a qemu-img on PATH that writes "new" to each image it makes.
func seamTQemuImg(t *testing.T) {
	t.Helper()

	nsTTool(t, "qemu-img", `if [ "$1" = info ]; then
	echo '{"filename":"base","format":"qcow2","virtual-size":1,"actual-size":1}'
else
	for a; do last=$a; done
	echo new > "$last"
fi`)
}

// Bug: a VM whose first launch failed at the snapshot of a disk started later
// with the base image as its disk, and wrote to it.
func TestKVMStartAfterSnapshotError(t *testing.T) {
	dir := t.TempDir()
	good, late := filepath.Join(dir, "good.qcow2"), filepath.Join(dir, "late.qcow2")
	vm, _ := kvmTCanLaunch(t, seamTArgsScript, func(c *VMConfig) {
		c.Snapshot, c.Disks = true, DiskConfigs{{Path: good}, {Path: late}}
	})
	seamTQemuImg(t)
	if err := os.WriteFile(good, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := vm.Launch(); err == nil || !strings.Contains(err.Error(), "unable to snapshot "+late) {
		t.Fatalf("launch: %v, want an error about the snapshot of %v", err, late)
	}
	// the later start must not make the first snapshot again
	if err := os.WriteFile(vm.path("disk-0.qcow2"), []byte("kept"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(late, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := vm.Start(); err != nil {
		t.Fatal(err)
	}

	args := seamTArgs(t, vm.QemuPath)
	for i, want := range []string{"kept", "new\n"} {
		disk := vm.path(fmt.Sprintf("disk-%v.qcow2", i))
		if !strings.Contains(args, "file="+disk+",") {
			t.Errorf("QEMU arguments %q, want the disk %v", args, disk)
		}
		if got, err := os.ReadFile(disk); err != nil || string(got) != want {
			t.Errorf("%v: %q, %v, want %q", disk, got, err, want)
		}
	}
	if strings.Contains(args, dir) {
		t.Errorf("QEMU arguments %q have a base image", args)
	}
	// recovery finds the VM with this link
	alias := filepath.Join(*f_base, "namespaces", vm.Namespace, vm.UUID)
	if got, err := os.Readlink(alias); err != nil || got != vm.instancePath {
		t.Errorf("link to the folder: %q, %v, want %q", got, err, vm.instancePath)
	}
}

// Bug: a VM whose first launch failed and whose later start worked had no saved
// configuration, so recovery skipped it.
func TestRecoverAfterLaunchError(t *testing.T) {
	vm, _ := kvmTCanLaunch(t, "exec sleep 60", nil)
	ns := GetOrCreateNamespace(vm.Namespace)
	ns.VMs.m[vm.ID] = vm
	ring := vmcTLog(t, log.WARN)

	qemu := vm.QemuPath
	vm.QemuPath = "/"
	if err := vm.Launch(); err == nil {
		t.Fatal("the launch with a bad QEMU succeeded")
	}
	runCmdErr(t, ns, "vm start vm0")
	if _, err := os.Stat(vm.path("config")); !os.IsNotExist(err) {
		t.Errorf("configuration of a VM that never ran: %v, want no file", err)
	}

	vm.QemuPath = qemu
	runCmdOK(t, ns, "vm start vm0")
	if err := vm.Kill(); err != nil {
		t.Fatal(err)
	}
	ns.VMs.m = map[int]VM{}
	if err := recoverState(); err != nil {
		t.Fatal(err)
	}
	if got := recTKVM(t, ns, vm.ID); got.Name != "vm0" || got.QemuPath != qemu || got.GetState() != VM_QUIT {
		t.Errorf("recovered VM %v with QEMU %v and state %v, want vm0, %v, and QUIT", got.Name, got.QemuPath, got.GetState(), qemu)
	}

	// the start works also when it cannot write the configuration
	ns.VMs.m = map[int]VM{vm.ID: vm}
	if err := os.Remove(vm.path("config")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(vm.path("config"), 0o755); err != nil {
		t.Fatal(err)
	}
	runCmdOK(t, ns, "vm start vm0")
	if got, want := strings.Join(ring.Dump(), ""), fmt.Sprintf("unable to update vm config for %v: ", vm.ID); !strings.Contains(got, want) {
		t.Errorf("log = %q, want %q", got, want)
	}
}

// seamTTaggedVM is a VM that gets a tag from another goroutine after its start,
// as a client of cc can do it.
type seamTTaggedVM struct {
	*KvmVM
	tagged sync.WaitGroup
}

func (v *seamTTaggedVM) Start() error {
	v.tagged.Add(1)
	go func() {
		defer v.tagged.Done()
		v.SetTag("k", "v")
	}()
	return nil
}

// The write of the configuration after a start is no data race with a new tag.
func TestStartWhileTagsChange(t *testing.T) {
	vm := &seamTTaggedVM{KvmVM: vmTKVM(t, 1, "vm0")}
	vm.State, vm.Backchannel, vm.Tags = VM_QUIT, false, map[string]string{"first": "x"}
	ns := vmcTNamespace(t, vm)

	runCmdOK(t, ns, "vm start vm0")
	vm.tagged.Wait()
	if config, _ := savedBonds(t, vm.instancePath); !strings.Contains(config, `vm config tags "first" "x"`) {
		t.Errorf("saved configuration %q, want the first tag", config)
	}
}

// QEMU can exit during the launch. The VM then ends, leaves no VNC shim, and
// can start again.
func TestKVMRelaunchAfterExit(t *testing.T) {
	vm, _ := kvmTCanLaunch(t, "exit 0", nil)
	if err := vm.Launch(); err != nil {
		t.Fatal(err)
	}

	for i := range 4 {
		if i > 0 {
			if err := vm.Start(); err != nil {
				t.Fatal(err)
			}
		}
		polltest.Until(t, "QEMU to exit", func() bool { return vm.GetState() == VM_QUIT })
		kvmTShimCloses(t, vm.VNCPort)
	}
}

// QEMU is not a child of a minimega that recovered it.
func TestKVMWaitForExitOfNoChild(t *testing.T) {
	vm := kvmTNew(t, "", nil)
	vm.State = VM_RUNNING
	vm.lock.Unlock()

	// the shell is the parent of the sleep, and reaps it
	sh := exec.Command("sh", "-c", "sleep 60 & echo $!; wait; exit 0")
	out, err := sh.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := sh.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sh.Process.Kill() })
	var pid int
	if _, err := fmt.Fscan(out, &pid); err != nil {
		t.Fatal(err)
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		t.Fatal(err)
	}

	wait := make(chan bool)
	vm.waitForExit(p, wait)
	vm.waitToKill(p, wait)
	select { // waitForExit looks for the process each second
	case <-wait:
		t.Fatalf("state %v while QEMU runs, want %v", vm.GetState(), VM_RUNNING)
	case <-time.After(1200 * time.Millisecond):
	}
	if s := vm.GetState(); s != VM_RUNNING {
		t.Errorf("state %v while QEMU runs, want %v", s, VM_RUNNING)
	}

	polltest.Within(t, "the kill", func() { err = vm.Kill() })
	if err != nil {
		t.Fatal(err)
	}
	if err := sh.Wait(); err != nil {
		t.Errorf("the shell of QEMU: %v", err)
	}
	if err := syscall.Kill(pid, 0); err != syscall.ESRCH {
		t.Errorf("signal to QEMU: %v, want no process", err)
	}
	// Bug: the end of a recovered QEMU was an error of the VM.
	if s := vm.GetState(); s != VM_QUIT || vm.Tag("error") != "" {
		t.Errorf("state %v with the error %q, want %v with none", s, vm.Tag("error"), VM_QUIT)
	}
}

// The error of a wait is different for a QEMU that ended before minimega found
// it.
func TestKVMWaitForExitOfEndedProcess(t *testing.T) {
	vm := kvmTNew(t, "", nil)
	vm.State = VM_RUNNING
	vm.lock.Unlock()

	cmd := exec.Command("true")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	p, err := os.FindProcess(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}

	wait := make(chan bool)
	vm.waitForExit(p, wait)
	polltest.Within(t, "the wait", func() { <-wait })
	if s := vm.GetState(); s != VM_QUIT || vm.Tag("error") != "" {
		t.Errorf("state %v with the error %q, want %v with none", s, vm.Tag("error"), VM_QUIT)
	}
}

// The exit of QEMU does not hide an earlier error of the VM.
func TestKVMExitKeepsError(t *testing.T) {
	vm := kvmTNew(t, "", nil)
	vm.State = VM_ERROR
	vm.lock.Unlock()

	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	wait := make(chan bool)
	vm.waitForExit(cmd.Process, wait)
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}

	polltest.Within(t, "the exit", func() { <-wait })
	if s := vm.GetState(); s != VM_ERROR {
		t.Errorf("state %v, want %v", s, VM_ERROR)
	}
}
