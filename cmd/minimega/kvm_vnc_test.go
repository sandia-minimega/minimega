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
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestValidVNCPort(t *testing.T) {
	for _, port := range []uint64{0, 1, 5901, 65535} {
		if err := validVNCPort(VMConfig{}, port); err != nil {
			t.Errorf("validVNCPort(%v) = %v, want nil", port, err)
		}
	}

	if err := validVNCPort(VMConfig{}, 65536); err == nil {
		t.Errorf("validVNCPort(65536) = nil, want error")
	}
}

func TestVNCPortConfigRoundTrip(t *testing.T) {
	c := NewVMConfig()
	c.VNCListenPort = 5901

	var b strings.Builder
	if err := c.WriteConfig(&b); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(b.String(), "vm config vnc-port 5901\n") {
		t.Fatalf("saved config missing vnc-port:\n%v", b.String())
	}

	c2 := NewVMConfig()
	if err := c2.ReadConfig(strings.NewReader(b.String()), "test-vnc-port-config"); err != nil {
		t.Fatal(err)
	}
	if c2.VNCListenPort != 5901 {
		t.Fatalf("restored vnc-port = %v, want 5901", c2.VNCListenPort)
	}

	if v, err := c2.KVMConfig.Info("vnc-port"); err != nil || v != "5901" {
		t.Fatalf("Info(vnc-port) = %q, %v", v, err)
	}

	c2.Clear("vnc-port")
	if c2.VNCListenPort != 0 {
		t.Fatalf("clear vm config vnc-port left %v", c2.VNCListenPort)
	}
}

// freePort returns a TCP port that is free on all interfaces right now.
func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func TestReserveVNCPortAcrossNamespaces(t *testing.T) {
	port := freePort(t)
	newVM := func(name, namespace string) *KvmVM {
		return &KvmVM{
			BaseVM:    &BaseVM{Name: name, Namespace: namespace},
			KVMConfig: KVMConfig{VNCListenPort: uint64(port)},
		}
	}

	a := newVM("a", "ns-a")
	if err := reserveVNCPort(a); err != nil {
		t.Fatal(err)
	}
	defer releaseVNCPort(a)

	// same host, different namespace
	b := newVM("b", "ns-b")
	if err := reserveVNCPort(b); err == nil || !strings.Contains(err.Error(), "already reserved by vm a in namespace ns-a") {
		t.Fatalf("second reservation: got %v, want already reserved", err)
	}

	// releasing a VM that does not hold the port must not free it
	releaseVNCPort(b)
	if err := reserveVNCPort(b); err == nil {
		t.Fatalf("port freed by a VM that did not hold it")
	}

	releaseVNCPort(a)
	if err := reserveVNCPort(b); err != nil {
		t.Fatalf("reservation after release: %v", err)
	}
	releaseVNCPort(b)

	unset := newVM("unset", "ns-a")
	unset.VNCListenPort = 0
	if err := reserveVNCPort(unset); err != nil {
		t.Fatal(err)
	}

	androidPortMu.Lock()
	defer androidPortMu.Unlock()
	if vncPortOwner[0] != nil || vncPortOwner[port] != nil {
		t.Fatalf("VM without a vnc-port left a reservation")
	}
}

func TestVNCPortAndAndroidPortsDoNotOverlap(t *testing.T) {
	// a fixed VNC port inside the Android console range is skipped by the Android allocator
	port := -1
	for p := MinAndroidConsolePort; p <= MaxAndroidConsolePort; p += 2 {
		if !androidReservedPort[p] && !androidReservedPort[p+1] && tcpPortAvailable(p) && tcpPortAvailable(p+1) {
			port = p
			break
		}
	}
	if port < 0 {
		t.Skip("no free Android console port pair on this host")
	}

	vm := &KvmVM{BaseVM: &BaseVM{Name: "vnc"}, KVMConfig: KVMConfig{VNCListenPort: uint64(port)}}
	if err := reserveVNCPort(vm); err != nil {
		t.Fatal(err)
	}
	defer releaseVNCPort(vm)

	console, _, err := reserveAndroidPortPair(uint64(port))
	if err == nil {
		defer releaseAndroidPortPair(console)
		if console == port {
			t.Fatalf("android allocator handed out reserved vnc port %v", port)
		}
	}

	// and a fixed VNC port cannot take a port an Android VM holds
	releaseVNCPort(vm)
	console, adb, err := reserveAndroidPortPair(uint64(port))
	if err != nil {
		t.Skipf("android port reservation: %v", err)
	}
	defer releaseAndroidPortPair(console)
	vm2 := &KvmVM{BaseVM: &BaseVM{Name: "vnc2"}, KVMConfig: KVMConfig{VNCListenPort: uint64(adb)}}
	if err := reserveVNCPort(vm2); err == nil || !strings.Contains(err.Error(), "android") {
		releaseVNCPort(vm2)
		t.Fatalf("vnc reservation of android adb port %v: got %v, want android error", adb, err)
	}
}

func TestAndroidRejectsVNCPort(t *testing.T) {
	c := NewVMConfig()
	c.AVDName = "test-avd"
	c.VNCListenPort = 5901
	if _, err := NewAndroid("droid", "test", c); err != errAndroidVNCPort {
		t.Fatalf("NewAndroid with vnc-port: got %v, want %v", err, errAndroidVNCPort)
	}

	n := &Namespace{Name: "test-vnc-port-android"}
	if _, err := n.Queue("droid", ANDROID, c); err != errAndroidVNCPort {
		t.Fatalf("Queue android with vnc-port: got %v, want %v", err, errAndroidVNCPort)
	}
}

func TestQueueRejectsMultipleVMsWithVNCPort(t *testing.T) {
	c := NewVMConfig()
	c.VNCListenPort = 5901

	n := &Namespace{Name: "test-vnc-port-queue"}
	if _, err := n.Queue("vm[1-2]", KVM, c); err == nil || !strings.Contains(err.Error(), "VNC port") {
		t.Fatalf("Queue of two VMs with a vnc-port = %v, want error", err)
	}
}

func TestBaremetalRejectsVNCPort(t *testing.T) {
	c := NewVMConfig()
	c.Baremetal = true
	c.Backchannel = false
	c.KernelPath = "/firmware/RTOSDemo.out"
	c.VNCListenPort = 5901
	if _, err := NewKVM("freertos", "test", c); err == nil || !strings.Contains(err.Error(), "VNC") {
		t.Fatalf("expected VNC error, got %v", err)
	}
}

func TestListenVNCShimSkipsReservedPort(t *testing.T) {
	// a fixed-port VM that exited keeps its reservation, but nothing listens on the port
	port := freePort(t)
	vm := &KvmVM{BaseVM: &BaseVM{Name: "fixed"}, KVMConfig: KVMConfig{VNCListenPort: uint64(port)}}
	if err := reserveVNCPort(vm); err != nil {
		t.Fatal(err)
	}
	defer releaseVNCPort(vm)

	// the OS picks the reserved port first. Each bind holds androidPortMu, so
	// a fixed-port bind cannot run while a skipped listener holds the port.
	var calls int
	listen := func(network, address string) (net.Listener, error) {
		calls++
		if androidPortMu.TryLock() {
			androidPortMu.Unlock()
			t.Errorf("listen %v without androidPortMu", address)
		}
		if calls == 1 {
			return net.Listen(network, fmt.Sprintf(":%d", port))
		}
		return net.Listen(network, address)
	}

	l, err := listenVNCShim(0, listen)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	if got := l.Addr().(*net.TCPAddr).Port; got == port {
		t.Fatalf("automatic VNC port took port %v that a fixed-port VM reserved", port)
	}
	if calls != 2 {
		t.Fatalf("listen calls = %v, want 2", calls)
	}

	// the skipped listener is closed, so the fixed-port VM can bind its port again
	l2, err := listenVNCShim(port, listen)
	if err != nil {
		t.Fatalf("fixed port %v after skip: %v", port, err)
	}
	l2.Close()
}

func TestRecoverReservesVNCPort(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("recovery reads /proc")
	}

	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	origBase := *f_base
	*f_base = base
	t.Cleanup(func() { *f_base = origBase })

	const ns = "test-vnc-port-recover"
	namespace := &Namespace{Name: ns, VMs: VMs{m: map[int]VM{}}}
	namespaceLock.Lock()
	namespaces[ns] = namespace
	namespaceLock.Unlock()
	t.Cleanup(func() {
		namespaceLock.Lock()
		delete(namespaces, ns)
		namespaceLock.Unlock()
	})

	// VMs that a previous minimega left behind
	writeVM := func(id, name, state string, port int) {
		c := NewVMConfig()
		c.Backchannel = false
		c.VNCListenPort = uint64(port)
		var config strings.Builder
		if err := c.WriteConfig(&config); err != nil {
			t.Fatal(err)
		}

		dir := filepath.Join(base, id)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		for file, data := range map[string]string{"name": name, "state": state, "config": config.String()} {
			if err := os.WriteFile(filepath.Join(dir, file), []byte(data), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.MkdirAll(filepath.Join(base, "namespaces", ns), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(dir, filepath.Join(base, "namespaces", ns, "uuid-"+name)); err != nil {
			t.Fatal(err)
		}
	}

	port := freePort(t)

	// another process took the port of a stopped VM: recovery goes on without a reservation
	taken, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { taken.Close() })
	takenPort := taken.Addr().(*net.TCPAddr).Port

	t.Cleanup(func() {
		for _, p := range []int{port, takenPort} {
			androidPortMu.Lock()
			owner := vncPortOwner[p]
			androidPortMu.Unlock()
			if owner != nil && owner.Namespace == ns {
				releaseVNCPort(owner)
			}
		}
	})

	writeVM("1", "fixed", "QUIT", port)
	writeVM("2", "taken", "QUIT", takenPort)

	// a running VM with an automatic VNC port, before the fixed-port VM in the walk
	writeVM("3", "auto", "RUNNING", 0)

	qmpListener, err := net.Listen("unix", filepath.Join(base, "3", "qmp"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { qmpListener.Close() })

	// recovery connects QMP right before VNC, so check the fixed reservation then
	reservedAtConnect := make(chan bool, 1)
	qmpConn := make(chan net.Conn, 1)
	go func() {
		conn, err := qmpListener.Accept()
		if err != nil {
			return
		}
		qmpConn <- conn

		androidPortMu.Lock()
		reservedAtConnect <- vncPortOwner[port] != nil
		androidPortMu.Unlock()

		fmt.Fprintln(conn, `{"QMP":{}}`)
		dec := json.NewDecoder(conn)
		for {
			var req map[string]interface{}
			if dec.Decode(&req) != nil {
				return
			}
			fmt.Fprintln(conn, `{"return":{}}`)
		}
	}()
	t.Cleanup(func() {
		select {
		case conn := <-qmpConn:
			conn.Close()
		default:
		}
	})

	// The fake QEMU blocks in the read builtin, so it never forks a child with the
	// same name and arguments that the /proc scan of recovery could find instead.
	qemu := filepath.Join(t.TempDir(), "qemu-system-x86")
	if err := os.Symlink("/bin/sh", qemu); err != nil {
		t.Fatal(err)
	}
	stdin, stdinWriter, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	proc := exec.Command(qemu, "-c", "read x", "-name", "3", "-uuid", "uuid-auto")
	proc.Stdin = stdin
	proc.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	err = proc.Start()
	stdin.Close()
	if err != nil {
		stdinWriter.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// EOF ends the read. The process exits with status 1, which the exit
		// goroutine of a recovered VM reaps and turns into VM_QUIT.
		stdinWriter.Close()

		auto, ok := namespace.VMs.m[3].(*KvmVM)
		if !ok || auto.Pid != proc.Process.Pid {
			syscall.Kill(-proc.Process.Pid, syscall.SIGKILL)
			proc.Wait()
			return
		}

		deadline := time.Now().Add(10 * time.Second)
		for auto.GetState() != VM_QUIT {
			if time.Now().After(deadline) {
				syscall.Kill(-proc.Process.Pid, syscall.SIGKILL)
				proc.Wait()
				t.Errorf("recovered VM state after the fake QEMU exit = %v, want %v", auto.GetState(), VM_QUIT)
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	})

	if err := recover(); err != nil {
		t.Fatal(err)
	}

	auto, ok := namespace.VMs.m[3].(*KvmVM)
	if !ok || auto.VNCPort == 0 {
		t.Fatalf("running VM was not recovered with a VNC shim: %v", namespace.VMs.m)
	}
	if auto.Pid != proc.Process.Pid {
		t.Fatalf("recovered VM has PID %v, want fake QEMU PID %v", auto.Pid, proc.Process.Pid)
	}

	select {
	case reserved := <-reservedAtConnect:
		if !reserved {
			t.Fatalf("recovery connected a running VM before it reserved fixed vnc port %v of a later VM", port)
		}
	default:
		t.Fatal("recovery did not connect QMP of the running VM")
	}

	if _, ok := namespace.VMs.m[2].(*KvmVM); !ok {
		t.Fatalf("stopped VM with a taken vnc port was not recovered: %v", namespace.VMs.m)
	}

	androidPortMu.Lock()
	owner := vncPortOwner[port]
	takenOwner := vncPortOwner[takenPort]
	androidPortMu.Unlock()
	if takenOwner != nil {
		t.Fatalf("recovered VM reserved vnc port %v that another process uses", takenPort)
	}
	if owner == nil {
		t.Fatalf("recovered VM does not reserve vnc port %v", port)
	}

	vm := &KvmVM{BaseVM: &BaseVM{Name: "other"}, KVMConfig: KVMConfig{VNCListenPort: uint64(port)}}
	if err := reserveVNCPort(vm); err == nil || !strings.Contains(err.Error(), "already reserved by vm fixed in namespace "+ns) {
		releaseVNCPort(vm)
		t.Fatalf("reservation of a recovered VM's port: got %v, want already reserved", err)
	}
}

func TestConnectVNCFixedPort(t *testing.T) {
	port := freePort(t)

	// the shim goroutine looks up the namespace, which needs a running mesh to create
	registerNamespace(t, "test-vnc-port-shim")

	vm := &KvmVM{
		BaseVM:    &BaseVM{Name: "vnc", Namespace: "test-vnc-port-shim"},
		KVMConfig: KVMConfig{VNCListenPort: uint64(port)},
	}
	if err := vm.connectVNC(); err != nil {
		t.Fatal(err)
	}
	defer vm.vncShim.Close()

	if vm.VNCPort != port {
		t.Fatalf("VNCPort = %v, want %v", vm.VNCPort, port)
	}

	// a second VM asking for the same port must fail to bind
	vm2 := &KvmVM{
		BaseVM:    &BaseVM{Name: "vnc2", Namespace: "test-vnc-port-shim"},
		KVMConfig: KVMConfig{VNCListenPort: uint64(port)},
	}
	if err := vm2.connectVNC(); err == nil {
		vm2.vncShim.Close()
		t.Fatalf("second shim bound in-use port %v", port)
	}
}
