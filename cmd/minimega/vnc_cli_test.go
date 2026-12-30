// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"encoding/binary"
	"io"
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
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/testenv"
	"github.com/sandia-minimega/minimega/v2/internal/vnc"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// minimega does not set a keymap, so QEMU uses the scancodes of extended key
// events.
func TestKVMQemuArgsNoKeymap(t *testing.T) {
	args := NewVMConfig().qemuArgs(7, "/tmp/minimega/7")
	if slices.Contains(args, "-k") {
		t.Errorf("arguments contain -k: %q", args)
	}
}

func TestVMInfoVGA(t *testing.T) {
	kvm := &KvmVM{
		BaseVM:    &BaseVM{ID: 1, Name: "kvm-vm", Type: KVM},
		KVMConfig: KVMConfig{Vga: "virtio"},
	}
	container := &ContainerVM{BaseVM: &BaseVM{ID: 2, Name: "container-vm", Type: CONTAINER}}
	ns := &Namespace{Name: "test", VMs: VMs{m: map[int]VM{1: kvm, 2: container}}}

	c, err := minicli.Compile("vm info")
	if err != nil {
		t.Fatal(err)
	}

	resp := &minicli.Response{}
	if err := cliVMInfo(ns, c, resp); err != nil {
		t.Fatal(err)
	}

	col := slices.Index(resp.Header, "vga")
	if col < 0 {
		t.Fatalf("vm info header has no vga column: %q", resp.Header)
	}
	name := slices.Index(resp.Header, "name")

	want := map[string]string{"kvm-vm": "virtio", "container-vm": "N/A"}
	got := map[string]string{}
	for _, row := range resp.Tabular {
		got[row[name]] = row[col]
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("vm info vga = %v, want %v", got, want)
	}
}

// fakeRFBServer accepts connections, completes an RFB 3.3 handshake with no
// security on each, and then reads the client messages. It answers each
// FramebufferUpdateRequest with a small update, and it keeps the key events in
// keys.
type fakeRFBServer struct {
	addr string

	mu   sync.Mutex
	keys []vnc.KeyEvent
}

func newFakeRFBServer(t *testing.T) *fakeRFBServer {
	t.Helper()
	return listenFakeRFB(t, "tcp", "127.0.0.1:0")
}

func listenFakeRFB(t *testing.T, network, address string) *fakeRFBServer {
	t.Helper()

	ln, err := net.Listen(network, address)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })

	f := &fakeRFBServer{addr: ln.Addr().String()}

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}

			go f.serve(conn)
		}
	}()

	return f
}

func (f *fakeRFBServer) serve(conn net.Conn) {
	defer conn.Close()

	if _, err := io.WriteString(conn, "RFB 003.003\n"); err != nil {
		return
	}
	if _, err := io.ReadFull(conn, make([]byte, 12)); err != nil {
		return
	}
	if err := binary.Write(conn, binary.BigEndian, uint32(1)); err != nil {
		return
	}
	if _, err := io.ReadFull(conn, make([]byte, 1)); err != nil {
		return
	}

	init := struct {
		Width, Height uint16
		PixelFormat   vnc.PixelFormat
		NameLength    uint32
	}{Width: 640, Height: 480}
	if err := binary.Write(conn, binary.BigEndian, &init); err != nil {
		return
	}

	for {
		msg, err := vnc.ReadClientMessage(conn)
		if err != nil {
			return
		}

		switch msg := msg.(type) {
		case *vnc.KeyEvent:
			f.mu.Lock()
			f.keys = append(f.keys, *msg)
			f.mu.Unlock()
		case *vnc.FramebufferUpdateRequest:
			if _, err := conn.Write(testFBUpdate()); err != nil {
				return
			}
		}
	}
}

// testFBUpdate returns a FramebufferUpdate message with one 4x3 Raw rectangle
// of black pixels.
func testFBUpdate() []byte {
	b := []byte{vnc.TypeFramebufferUpdate, 0, 0, 1}
	for _, v := range []uint16{0, 0, 4, 3} {
		b = binary.BigEndian.AppendUint16(b, v)
	}
	b = binary.BigEndian.AppendUint32(b, vnc.RawEncoding)

	return append(b, make([]byte, 4*3*4)...)
}

// typed returns the keys of the key press events that the server got.
func (f *fakeRFBServer) typed() (string, int) {
	f.mu.Lock()
	defer f.mu.Unlock()

	var b strings.Builder
	for _, k := range f.keys {
		if k.DownFlag != 0 {
			b.WriteRune(rune(k.Key))
		}
	}

	return b.String(), len(f.keys)
}

// splitAddr returns the host and the port of addr.
func splitAddr(t *testing.T, addr string) (string, int) {
	t.Helper()

	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	port, err := net.LookupPort("tcp", portStr)
	if err != nil {
		t.Fatal(err)
	}

	return host, port
}

func TestVNCGetStep(t *testing.T) {
	addr := newFakeRFBServer(t).addr
	host, port := splitAddr(t, addr)

	kvm := &KvmVM{BaseVM: &BaseVM{ID: 1, Name: "vm-0", Type: KVM, Host: host}, VNCPort: port}
	ns := &Namespace{Name: "test", Player: vnc.NewPlayer(""), VMs: VMs{m: map[int]VM{1: kvm}}}

	const step = "3600000000000:KeyEvent,true,a"
	fname := filepath.Join(t.TempDir(), "steps.kb")
	if err := os.WriteFile(fname, []byte(step+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := ns.Player.Playback("vm-0", addr, fname); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ns.Player.Stop("vm-0") })

	waitFor(t, "playback step", func() bool {
		res, _ := ns.Player.GetStep("vm-0")
		return res != ""
	})

	c, err := minicli.Compile("vnc getstep vm-0")
	if err != nil {
		t.Fatal(err)
	}

	resp := &minicli.Response{}
	done := make(chan error, 1)
	go func() { done <- cliVNCPlay(ns, c, resp) }()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("vnc getstep: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for vnc getstep")
	}

	if want := []string{"name", "step"}; !reflect.DeepEqual(resp.Header, want) {
		t.Errorf("header = %q, want %q", resp.Header, want)
	}
	if want := [][]string{{"vm-0", step}}; !reflect.DeepEqual(resp.Tabular, want) {
		t.Errorf("tabular = %q, want %q", resp.Tabular, want)
	}
}

// vnc type types the characters that it can type, skips the others, and
// does not log the text.
func TestVNCType(t *testing.T) {
	var logs strings.Builder
	var logMu sync.Mutex
	log.AddLogger("test:"+t.Name(), writerFunc(func(p []byte) (int, error) {
		logMu.Lock()
		defer logMu.Unlock()
		return logs.Write(p)
	}), log.DEBUG, false)
	t.Cleanup(func() { log.DelLogger("test:" + t.Name()) })

	srv := newFakeRFBServer(t)
	host, port := splitAddr(t, srv.addr)

	kvm := &KvmVM{BaseVM: &BaseVM{ID: 1, Name: "vm-0", Type: KVM, Host: host}, VNCPort: port}
	ns := &Namespace{Name: "test", Player: vnc.NewPlayer(""), VMs: VMs{m: map[int]VM{1: kvm}}}
	t.Cleanup(ns.Player.Clear)

	c, err := minicli.Compile("vnc type vm-0 s3cr\u00e9t-pw")
	if err != nil {
		t.Fatal(err)
	}
	if err := cliVNCPlay(ns, c, &minicli.Response{}); err != nil {
		t.Fatalf("vnc type: %v", err)
	}

	// each typed character is a press and a release
	const want = "s3crt-pw"
	waitFor(t, "key events", func() bool {
		_, n := srv.typed()
		return n >= 2*len(want)
	})
	if got, n := srv.typed(); got != want || n != 2*len(want) {
		t.Errorf("server got %d key events that type %q, want %d that type %q", n, got, 2*len(want), want)
	}

	logMu.Lock()
	defer logMu.Unlock()
	if strings.Contains(logs.String(), "s3cr") {
		t.Errorf("log has the typed text:\n%s", logs.String())
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// testRunningKVM returns a running KvmVM.
func testRunningKVM(id int, name, namespace string) *KvmVM {
	base := &BaseVM{ID: id, Name: name, Namespace: namespace, Type: KVM, State: VM_RUNNING, kill: make(chan bool)}
	base.UUID = generateUUID()
	base.cond = sync.NewCond(&base.lock)
	base.instancePath = filepath.Join(*f_base, strconv.Itoa(id))

	return &KvmVM{BaseVM: base}
}

// When QEMU exits, the VNC recordings of the VM stop, so that a VM that is
// launched again with the same name can record. The paste that types stops,
// and the pastes that wait are dropped.
func TestVNCRecordingsStopOnGuestExit(t *testing.T) {
	originalBase := *f_base
	*f_base = t.TempDir()
	t.Cleanup(func() { *f_base = originalBase })

	pasteDir := t.TempDir()
	t.Setenv("TMPDIR", pasteDir)

	addr := newFakeRFBServer(t).addr
	dir := t.TempDir()

	ns := &Namespace{Name: "test", Recorder: vnc.NewRecorder(), Player: vnc.NewPlayer("")}
	ns.VMs = VMs{m: map[int]VM{}, stopVNC: ns.stopVMRecordings}
	t.Cleanup(ns.Recorder.Clear)
	t.Cleanup(ns.Player.Clear)

	vm := testRunningKVM(1, "vm-0", ns.Name)
	ns.VMs.hookExit(vm)
	ns.VMs.m[1] = vm
	if err := os.MkdirAll(vm.instancePath, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := ns.Recorder.RecordKB("vm-0", addr, filepath.Join(dir, "1.kb")); err != nil {
		t.Fatal(err)
	}
	if err := ns.Recorder.RecordFB("vm-0", addr, filepath.Join(dir, "1.fb"), 0); err != nil {
		t.Fatal(err)
	}

	// each paste takes seconds to type, so both are still there at the exit
	for i := 0; i < 2; i++ {
		if err := ns.Player.Paste("vm-0", addr, strings.Repeat("a", 500)); err != nil {
			t.Fatal(err)
		}
	}

	cmd := exec.Command("true")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	wait := make(chan bool)
	vm.waitForExit(cmd.Process, wait)

	select {
	case <-wait:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for the process exit")
	}

	if s := vm.GetState(); s != VM_QUIT {
		t.Errorf("state = %v, want %v", s, VM_QUIT)
	}
	if info := ns.Recorder.Info(); len(info) != 0 {
		t.Fatalf("recordings after the guest exit: %q", info)
	}
	if err := ns.Recorder.RecordKB("vm-0", addr, filepath.Join(dir, "2.kb")); err != nil {
		t.Fatalf("record after the guest exit: %v", err)
	}
	waitFor(t, "paste stop", func() bool {
		entries, _ := os.ReadDir(pasteDir)
		return len(entries) == 0 && len(ns.Player.Info()) == 0
	})
}

// testFlushableKVM returns a KvmVM in the given state, with an instance path
// and a namespace alias, so that a flush can remove it.
func testFlushableKVM(t *testing.T, id int, name, namespace string, state VMState) *KvmVM {
	t.Helper()

	vm := testRunningKVM(id, name, namespace)
	vm.State = state
	if err := os.MkdirAll(vm.instancePath, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := vm.createInstancePathAlias(); err != nil {
		t.Fatal(err)
	}

	return vm
}

// A flush stops the VNC recordings of a KVM VM in the ERROR state whose QEMU
// still runs. A later QEMU exit of the flushed VM does not stop the
// recordings of a new VM with the same name.
func TestVNCRecordingsStopOnFlush(t *testing.T) {
	for _, all := range []bool{false, true} {
		name := "Flush"
		if all {
			name = "FlushAll"
		}

		t.Run(name, func(t *testing.T) {
			originalBase := *f_base
			*f_base = t.TempDir()
			t.Cleanup(func() { *f_base = originalBase })

			addr := newFakeRFBServer(t).addr
			dir := t.TempDir()

			ns := &Namespace{Name: "test", Recorder: vnc.NewRecorder(), Player: vnc.NewPlayer("")}
			ns.VMs = VMs{m: map[int]VM{}, stopVNC: ns.stopVMRecordings}
			t.Cleanup(ns.Recorder.Clear)
			t.Cleanup(ns.Player.Clear)

			flushed := testFlushableKVM(t, 1, "vm-0", ns.Name, VM_ERROR)
			ns.VMs.hookExit(flushed)
			ns.VMs.m[1] = flushed

			// the QEMU process of the flushed VM
			cmd := exec.Command("sleep", "60")
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { cmd.Process.Kill() })
			wait := make(chan bool)
			flushed.waitForExit(cmd.Process, wait)

			if err := ns.Recorder.RecordKB("vm-0", addr, filepath.Join(dir, "1.kb")); err != nil {
				t.Fatal(err)
			}

			var err error
			if all {
				err = ns.VMs.FlushAll(nil)
			} else {
				err = ns.VMs.Flush("vm-0", nil)
			}
			if err != nil {
				t.Fatalf("flush: %v", err)
			}
			if len(ns.VMs.m) != 0 {
				t.Fatalf("VMs after the flush: %v", ns.VMs.m)
			}
			if info := ns.Recorder.Info(); len(info) != 0 {
				t.Fatalf("recordings after the flush: %q", info)
			}

			vm := testRunningKVM(2, "vm-0", ns.Name)
			ns.VMs.hookExit(vm)
			ns.VMs.m[2] = vm
			if err := ns.Recorder.RecordKB("vm-0", addr, filepath.Join(dir, "2.kb")); err != nil {
				t.Fatalf("record after the flush: %v", err)
			}

			if err := cmd.Process.Kill(); err != nil {
				t.Fatal(err)
			}
			select {
			case <-wait:
			case <-time.After(10 * time.Second):
				t.Fatal("timed out waiting for the process exit")
			}

			if info := ns.Recorder.Info(); len(info) != 1 {
				t.Errorf("recordings after the QEMU exit of the flushed VM: %q, want the recording of the new VM", info)
			}
		})
	}
}

// A KVM VM that Launch creates in a namespace from NewNamespace stops its
// VNC recordings when QEMU exits.
func TestVNCRecordingsStopOnLaunchedVMExit(t *testing.T) {
	originalBase, originalIOMBase := *f_base, *f_iomBase
	*f_base = t.TempDir()
	*f_iomBase = filepath.Join(*f_base, "files")
	t.Cleanup(func() { *f_base, *f_iomBase = originalBase, originalIOMBase })

	ns := NewNamespace(DefaultNamespace)
	t.Cleanup(ns.vmID.Stop)
	t.Cleanup(ns.counter.Stop)
	t.Cleanup(ns.ccServer.Destroy)
	t.Cleanup(ns.Recorder.Clear)
	t.Cleanup(ns.Player.Clear)

	// QEMU does not start, so the launch fails and adds the VM in the ERROR
	// state
	config := NewVMConfig()
	config.QemuPath = filepath.Join(t.TempDir(), "qemu")
	q := &QueuedVMs{Names: []string{"vm-l"}, VMType: KVM, VMConfig: config}

	var errs []error
	for err := range ns.VMs.Launch("", ns.Name, q) {
		errs = append(errs, err)
	}
	if len(errs) != 1 || !strings.Contains(errs[0].Error(), "unable to start qemu") {
		t.Fatalf("launch errors = %v, want one start error", errs)
	}

	ns.VMs.mu.Lock()
	var vm *KvmVM
	for _, v := range ns.VMs.m {
		vm, _ = v.(*KvmVM)
	}
	ns.VMs.mu.Unlock()
	if vm == nil {
		t.Fatal("launch added no KVM VM")
	}

	addr := newFakeRFBServer(t).addr
	if err := ns.Recorder.RecordKB("vm-l", addr, filepath.Join(t.TempDir(), "1.kb")); err != nil {
		t.Fatal(err)
	}

	// a start of the VM waits for the new QEMU process
	cmd := exec.Command("true")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	wait := make(chan bool)
	vm.waitForExit(cmd.Process, wait)

	select {
	case <-wait:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for the process exit")
	}

	if info := ns.Recorder.Info(); len(info) != 0 {
		t.Fatalf("recordings after the guest exit: %q", info)
	}
}

// A VM that -recover finds also stops its VNC recordings when QEMU exits.
func TestVNCRecordingsStopOnRecoveredVMExit(t *testing.T) {
	if runtime.GOOS != "linux" {
		testenv.Skipf(t, "recovery reads /proc")
	}

	originalBase := *f_base
	*f_base = t.TempDir()
	t.Cleanup(func() { *f_base = originalBase })

	const name, id = "vm-r", "7"
	instance := filepath.Join(*f_base, id)
	if err := os.MkdirAll(instance, 0o755); err != nil {
		t.Fatal(err)
	}
	for file, body := range map[string]string{"name": name, "config": "", "state": "QUIT"} {
		if err := os.WriteFile(filepath.Join(instance, file), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	ns := &Namespace{Name: "recovered", Recorder: vnc.NewRecorder(), Player: vnc.NewPlayer("")}
	ns.VMs = VMs{m: map[int]VM{}, stopVNC: ns.stopVMRecordings}
	t.Cleanup(ns.Recorder.Clear)

	link := filepath.Join(*f_base, "namespaces", ns.Name, generateUUID())
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(instance, link); err != nil {
		t.Fatal(err)
	}

	namespaceLock.Lock()
	namespaces[ns.Name] = ns
	namespaceLock.Unlock()
	t.Cleanup(func() {
		namespaceLock.Lock()
		delete(namespaces, ns.Name)
		namespaceLock.Unlock()
	})

	if err := recover(); err != nil {
		t.Fatalf("recover: %v", err)
	}

	vm, ok := ns.VMs.m[7].(*KvmVM)
	if !ok {
		t.Fatalf("recovered VMs = %v, want KVM VM 7", ns.VMs.m)
	}

	addr := newFakeRFBServer(t).addr
	if err := ns.Recorder.RecordKB(name, addr, filepath.Join(t.TempDir(), "1.kb")); err != nil {
		t.Fatal(err)
	}

	// a relaunch of the recovered VM waits for the new QEMU process
	cmd := exec.Command("true")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	wait := make(chan bool)
	vm.waitForExit(cmd.Process, wait)

	select {
	case <-wait:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for the process exit")
	}

	if info := ns.Recorder.Info(); len(info) != 0 {
		t.Fatalf("recordings after the guest exit: %q", info)
	}
}

// A client that disconnects with a key down releases the key in the kb
// recording, as QEMU does. A continue does not press the key again.
func TestVNCRecordKBDisconnect(t *testing.T) {
	originalBase := *f_base
	*f_base = t.TempDir()
	t.Cleanup(func() { *f_base = originalBase })

	ns := &Namespace{Name: "test", Recorder: vnc.NewRecorder(), Player: vnc.NewPlayer("")}
	t.Cleanup(ns.Recorder.Clear)

	vm := testRunningKVM(1, "vm-0", ns.Name)
	if err := os.MkdirAll(vm.instancePath, 0o755); err != nil {
		t.Fatal(err)
	}
	listenFakeRFB(t, "unix", vm.path("vnc"))

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	addr := ln.Addr().String()

	disconnected := make(chan struct{}, 8)
	go vnc.Serve(ln, func(c net.Conn) {
		vm.proxyVNC(ns, addr, c)
		disconnected <- struct{}{}
	})

	path := filepath.Join(t.TempDir(), "vm-0.kb")
	if err := ns.Recorder.RecordKB("vm-0", addr, path); err != nil {
		t.Fatal(err)
	}
	if err := ns.Player.Inject("vm-0", addr, "KeyEvent,true,Shift_L"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-disconnected:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for the client to disconnect")
	}

	for _, fn := range []func(string) error{ns.Recorder.PauseKB, ns.Recorder.ContinueKB, ns.Recorder.StopKB} {
		if err := fn("vm-0"); err != nil {
			t.Fatal(err)
		}
	}

	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		_, event, _ := strings.Cut(line, ":")
		got = append(got, event)
	}
	if want := []string{"KeyEvent,true,Shift_L", "KeyEvent,false,Shift_L"}; !slices.Equal(got, want) {
		t.Errorf("kb lines = %q, want %q", got, want)
	}
}

func TestVNCRecordOptions(t *testing.T) {
	for _, tt := range []struct {
		kind    string
		opts    []string
		want    int64
		wantErr string
	}{
		{kind: "fb"},
		{kind: "kb"},
		{kind: "fb", opts: []string{"maxsize=0"}},
		{kind: "fb", opts: []string{"maxsize=1"}, want: 1},
		{kind: "fb", opts: []string{"maxsize=10240M"}, want: 10240 << 20},
		{kind: "fb", opts: []string{"maxsize=1T"}, wantErr: "invalid size"},
		{kind: "fb", opts: []string{"maxsize=-1"}, wantErr: "invalid size"},
		{kind: "fb", opts: []string{"maxsize="}, wantErr: "needs a value"},
		{kind: "fb", opts: []string{"foo"}, wantErr: "use key=value"},
		{kind: "fb", opts: []string{"size=1"}, wantErr: "unknown option: size"},
		{kind: "fb", opts: []string{"maxsize=1", "maxsize=1"}, wantErr: "more than once"},
		{kind: "kb", opts: []string{"maxsize=1"}, wantErr: "option maxsize is not supported for kb recordings"},
	} {
		got, err := parseRecordOptions(tt.kind, tt.opts)

		if tt.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("parseRecordOptions(%q, %q) error = %v, want %q", tt.kind, tt.opts, err, tt.wantErr)
			}
			continue
		}
		if err != nil || got != tt.want {
			t.Errorf("parseRecordOptions(%q, %q) = %v, %v; want %v", tt.kind, tt.opts, got, err, tt.want)
		}
	}
}

// newVNCNamespace registers a namespace with a KVM VM for each name. The VMs
// share one fake VNC server.
func newVNCNamespace(t *testing.T, name string, vms ...string) *Namespace {
	t.Helper()

	host, port := splitAddr(t, newFakeRFBServer(t).addr)
	m := map[int]VM{}
	for i, vm := range vms {
		m[i+1] = &KvmVM{BaseVM: &BaseVM{ID: i + 1, Name: vm, Type: KVM, Host: host}, VNCPort: port}
	}
	ns := &Namespace{
		Name:     name,
		Hosts:    map[string]bool{hostname: true},
		Recorder: vnc.NewRecorder(),
		Player:   vnc.NewPlayer(""),
		VMs:      VMs{m: m},
	}
	addTestNamespace(t, ns)
	t.Cleanup(ns.Recorder.Clear)

	return ns
}

// vncRows returns the rows of the vnc command.
func vncRows(t *testing.T, ns *Namespace) [][]string {
	t.Helper()

	var res [][]string
	for _, r := range runCmdOK(t, ns, "vnc") {
		res = append(res, r.Tabular...)
	}
	return res
}

// vnc record fb with maxsize lists the recording as FULL when the file reaches
// the size, until vnc stop fb.
func TestVNCRecordMaxSizeCLI(t *testing.T) {
	ns := newVNCNamespace(t, "vnc-record-maxsize", "vm-0")
	dir := t.TempDir()
	path := filepath.Join(dir, "vm-0.fb")

	rows := func() [][]string { return vncRows(t, ns) }

	runCmdOK(t, ns, "vnc record fb vm-0 "+path+" maxsize=1")
	want := [][]string{{"vm-0", "record fb", "FULL", path}}
	waitFor(t, "the recording is FULL", func() bool { return reflect.DeepEqual(rows(), want) })

	runCmdOK(t, ns, "vnc stop fb vm-0")
	if got := rows(); len(got) != 0 {
		t.Errorf("vnc after the stop = %q, want no row", got)
	}

	for cmd, want := range map[string]string{
		"vnc record kb vm-0 " + filepath.Join(dir, "vm-0.kb") + " maxsize=1G": "not supported for kb recordings",
		"vnc record fb vm-0 maxsize=1G":                                       "give the file name before the options",
	} {
		if got := runCmdErr(t, ns, cmd); !strings.Contains(got, want) {
			t.Errorf("%q error = %q, want %q", cmd, got, want)
		}
	}
	if got := rows(); len(got) != 0 {
		t.Errorf("vnc after the refused commands = %q, want no row", got)
	}
}

// vnc pause and vnc continue with kb or fb act on the recording. With only a
// VM, they act on its playback, also for a VM with the name kb.
func TestVNCRecordPauseCLI(t *testing.T) {
	ns := newVNCNamespace(t, "vnc-record-pause", "vm-0", "kb")
	dir := t.TempDir()

	for _, kind := range []string{"kb", "fb"} {
		path := filepath.Join(dir, "vm-0."+kind)
		row := func(when string) []string {
			t.Helper()

			rows := vncRows(t, ns)
			if len(rows) != 1 || len(rows[0]) != 4 || rows[0][0] != "vm-0" || rows[0][1] != "record "+kind || rows[0][3] != path {
				t.Fatalf("vnc %v = %q, want the %v recording", when, rows, kind)
			}
			return rows[0]
		}

		runCmdOK(t, ns, "vnc record "+kind+" vm-0 "+path)
		runCmdOK(t, ns, "vnc pause "+kind+" vm-0")
		if got := row("in the pause")[2]; got != "PAUSED" {
			t.Errorf("%v time in the pause = %q, want PAUSED", kind, got)
		}
		if got, want := runCmdErr(t, ns, "vnc pause "+kind+" vm-0"), kind+" recording for vm-0 already paused"; got != want {
			t.Errorf("second vnc pause %v error = %q, want %q", kind, got, want)
		}

		runCmdOK(t, ns, "vnc continue "+kind+" vm-0")
		if got := row("after the pause")[2]; !isDuration(got) {
			t.Errorf("%v time after the pause = %q, want a duration", kind, got)
		}

		runCmdOK(t, ns, "vnc stop "+kind+" vm-0")
		if rows := vncRows(t, ns); len(rows) != 0 {
			t.Errorf("vnc after vnc stop %v = %q, want no row", kind, rows)
		}
	}

	for _, cmd := range []string{"vnc pause vm-0", "vnc continue vm-0", "vnc pause kb"} {
		if got, want := runCmdErr(t, ns, cmd), "kb playback not found"; !strings.Contains(got, want) {
			t.Errorf("%q error = %q, want %q", cmd, got, want)
		}
	}
}

func isDuration(s string) bool {
	_, err := time.ParseDuration(s)
	return err == nil
}
