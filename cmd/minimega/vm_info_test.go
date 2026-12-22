// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bytes"
	"encoding/gob"
	"encoding/json"
	"io"
	"net"
	"path/filepath"
	"reflect"
	"runtime/pprof"
	"strconv"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/internal/ron"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
)

// infoVLAN is the VLAN of the first NIC of infoKVM.
const infoVLAN = 3001

// infoKVM returns a paused KVM VM with two NICs. The first NIC is on infoVLAN
// and the second NIC is disconnected.
func infoKVM(id int, name string) *KvmVM {
	return &KvmVM{
		BaseVM: &BaseVM{
			BaseConfig: BaseConfig{
				UUID:   "uuid-" + name,
				VCPUs:  2,
				Memory: 2048,
				Tags:   map[string]string{"role": "web", "zone": "a"},
				Networks: []NetConfig{
					{VLAN: infoVLAN, Bridge: "br-a", Tap: "mega_tap_a", MAC: "00:00:00:00:00:0a", IP4: "10.0.0.1", IP6: "fd00::1"},
					{VLAN: DisconnectedVLAN, Tap: "mega_tap_b", MAC: "00:00:00:00:00:0b", IP4: "10.0.0.2", IP6: "fd00::2"},
				},
			},
			ID:         id,
			Name:       name,
			Namespace:  "info",
			State:      VM_PAUSED,
			Type:       KVM,
			Pid:        4242,
			LaunchTime: time.Now().Add(-time.Minute),
		},
		KVMConfig: KVMConfig{InitrdPath: "/images/initrd"},
		VNCPort:   5901,
	}
}

// infoContainer returns a running container VM with no NICs.
func infoContainer(id int, name string) *ContainerVM {
	return &ContainerVM{
		BaseVM: &BaseVM{
			BaseConfig: BaseConfig{UUID: "uuid-" + name, Tags: map[string]string{}},
			ID:         id,
			Name:       name,
			Namespace:  "info",
			State:      VM_RUNNING,
			Type:       CONTAINER,
			Pid:        99,
			LaunchTime: time.Now(),
		},
		ContainerConfig: ContainerConfig{FilesystemPath: "/images/rootfs"},
		ConsolePort:     6001,
	}
}

func TestVMInfoColumns(t *testing.T) {
	seen := map[string]bool{}
	for _, f := range vmInfo {
		if seen[f] {
			t.Errorf("vmInfo has %q more than one time", f)
		}
		seen[f] = true
	}
	for _, f := range vmInfoLite {
		if !seen[f] {
			t.Errorf("vmInfoLite column %q is not in vmInfo", f)
		}
	}

	ns := &Namespace{Name: "info", VMs: VMs{m: map[int]VM{
		1: infoKVM(1, "kvm1"),
		2: infoContainer(2, "ct2"),
	}}}

	// the full header can have more columns than this list, in any position
	kvmAndContainer := []string{
		"id", "name", "state", "uptime", "type", "uuid", "cc_active", "pid",
		"vlan", "bridge", "tap", "mac", "ip", "ip6", "qos", "qinq", "bond",
		"memory", "vcpus", "disks", "snapshot", "initrd", "kernel", "cdrom",
		"append", "serial-ports", "virtio-ports", "vnc_port", "usb-use-xhci", "vga",
		"filesystem", "hostname", "init", "preinit", "volume", "console_port", "tags",
	}
	summary := []string{"id", "name", "state", "type", "uuid", "cc_active", "vlan"}

	tests := []struct {
		name  string
		args  map[string]bool
		check func(header []string) bool
		want  []string
	}{
		{"all", map[string]bool{}, func(header []string) bool { return hasInOrder(header, kvmAndContainer) }, kvmAndContainer},
		{"summary", map[string]bool{"summary": true}, func(header []string) bool { return reflect.DeepEqual(header, summary) }, summary},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := &minicli.Response{}
			if err := cliVMInfo(ns, &minicli.Command{BoolArgs: tt.args}, resp); err != nil {
				t.Fatal(err)
			}

			if !tt.check(resp.Header) {
				t.Errorf("header = %v, want %v", resp.Header, tt.want)
			}
			if len(resp.Tabular) != 2 {
				t.Fatalf("got %d rows, want 2", len(resp.Tabular))
			}
			for _, row := range resp.Tabular {
				if len(row) != len(resp.Header) {
					t.Errorf("row %v has %d cells, want %d", row, len(row), len(resp.Header))
				}
			}
		})
	}
}

// hasInOrder reports whether all names of want are in got, in the same
// relative order.
func hasInOrder(got, want []string) bool {
	i := 0
	for _, g := range got {
		if i < len(want) && g == want[i] {
			i++
		}
	}
	return i == len(want)
}

func TestVMInfoFields(t *testing.T) {
	kvm := infoKVM(7, "kvm7")
	ct := infoContainer(8, "ct8")

	tests := []struct {
		vm    VM
		field string
		want  string
	}{
		{kvm, "id", "7"},
		{kvm, "pid", "4242"},
		{kvm, "name", "kvm7"},
		{kvm, "state", "PAUSED"},
		{kvm, "type", "kvm"},
		{kvm, "uuid", "uuid-kvm7"},
		{kvm, "memory", "2048"},
		{kvm, "vcpus", "2"},
		{kvm, "vlan", "[" + printVLAN("info", infoVLAN) + ", disconnected]"},
		{kvm, "bridge", "[br-a, ]"},
		{kvm, "tap", "[mega_tap_a, mega_tap_b]"},
		{kvm, "mac", "[00:00:00:00:00:0a, 00:00:00:00:00:0b]"},
		{kvm, "ip", "[10.0.0.1, 10.0.0.2]"},
		{kvm, "ip6", "[fd00::1, fd00::2]"},
		{kvm, "vnc_port", "5901"},
		{kvm, "initrd", "/images/initrd"},
		{ct, "pid", "99"},
		{ct, "type", "container"},
		{ct, "state", "RUNNING"},
		{ct, "console_port", "6001"},
		{ct, "filesystem", "/images/rootfs"},
		{ct, "vlan", "[]"},
	}

	for _, tt := range tests {
		t.Run(tt.vm.GetName()+"/"+tt.field, func(t *testing.T) {
			got, err := tt.vm.Info(tt.field)
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Errorf("Info(%q) = %q, want %q", tt.field, got, tt.want)
			}
		})
	}

	t.Run("tags", func(t *testing.T) {
		got, err := kvm.Info("tags")
		if err != nil {
			t.Fatal(err)
		}

		var tags map[string]string
		if err := json.Unmarshal([]byte(got), &tags); err != nil {
			t.Fatalf("tags %q are not JSON: %v", got, err)
		}
		if want := (map[string]string{"role": "web", "zone": "a"}); !reflect.DeepEqual(tags, want) {
			t.Errorf("tags = %v, want %v", tags, want)
		}
	})

	t.Run("uptime", func(t *testing.T) {
		got, err := kvm.Info("uptime")
		if err != nil {
			t.Fatal(err)
		}

		d, err := time.ParseDuration(got)
		if err != nil {
			t.Fatalf("uptime %q is not a duration: %v", got, err)
		}
		if d < time.Minute {
			t.Errorf("uptime = %v, want at least 1m (the VM launched 1m ago)", d)
		}
	})

	t.Run("unknown", func(t *testing.T) {
		for _, vm := range []VM{kvm, ct} {
			if got, err := vm.Info("no-such-field"); err == nil {
				t.Errorf("%v: Info(no-such-field) = %q, want an error", vm.GetName(), got)
			}
		}
	})
}

// VMs.Info prints N/A for a field that the VM type does not have, and the
// value for a VM type that has the field.
func TestVMsInfoNotAvailable(t *testing.T) {
	vms := &VMs{m: map[int]VM{
		1: infoKVM(1, "kvm1"),
		2: infoContainer(2, "ct2"),
	}}

	resp := &minicli.Response{}
	vms.Info([]string{"name", "filesystem", "initrd"}, resp)

	got := map[string][]string{}
	for _, row := range resp.Tabular {
		got[row[0]] = row[1:]
	}

	want := map[string][]string{
		"kvm1": {"N/A", "/images/initrd"},
		"ct2":  {"/images/rootfs", "N/A"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("rows = %v, want %v", got, want)
	}
}

func TestVMInfoCCActive(t *testing.T) {
	for _, vm := range []VM{infoKVM(1, "kvm1"), infoContainer(2, "ct2")} {
		t.Run(vm.GetType().String(), func(t *testing.T) {
			check := func(want bool) {
				t.Helper()

				got, err := vm.Info("cc_active")
				if err != nil {
					t.Fatal(err)
				}
				if got != strconv.FormatBool(want) {
					t.Errorf("cc_active = %q, want %v", got, want)
				}
				if vm.HasCC() != want {
					t.Errorf("HasCC() = %v, want %v", vm.HasCC(), want)
				}
			}

			check(false)
			vm.SetCCActive(true)
			check(true)
			vm.SetCCActive(false)
			check(false)
		})
	}
}

// The cc_active cell of each row and the copy of the VM in resp.Data show the
// value at the time of the call, for vm info and for vm info summary.
func TestVMsInfoCCActive(t *testing.T) {
	kvm := infoKVM(1, "kvm1")
	ct := infoContainer(2, "ct2")
	ns := &Namespace{Name: "info", VMs: VMs{m: map[int]VM{1: kvm, 2: ct}}}

	check := func(want map[string]bool) {
		t.Helper()

		for _, summary := range []bool{false, true} {
			resp := &minicli.Response{}
			c := &minicli.Command{BoolArgs: map[string]bool{"summary": summary}}
			if err := cliVMInfo(ns, c, resp); err != nil {
				t.Fatal(err)
			}

			col := -1
			for i, h := range resp.Header {
				if h == "cc_active" {
					col = i
				}
			}
			if col < 0 {
				t.Fatalf("summary=%v: header %v has no cc_active column", summary, resp.Header)
			}

			data, ok := resp.Data.([]VM)
			if !ok || len(data) != len(resp.Tabular) {
				t.Fatalf("summary=%v: resp.Data = %#v, want one VM for each row", summary, resp.Data)
			}

			for i, row := range resp.Tabular {
				name := data[i].GetName()
				if row[col] != strconv.FormatBool(want[name]) {
					t.Errorf("summary=%v: %v cc_active cell = %q, want %v", summary, name, row[col], want[name])
				}
				if data[i].HasCC() != want[name] {
					t.Errorf("summary=%v: %v copy in resp.Data has HasCC() = %v, want %v", summary, name, data[i].HasCC(), want[name])
				}
			}
		}
	}

	kvm.SetCCActive(true)
	check(map[string]bool{"kvm1": true, "ct2": false})

	kvm.SetCCActive(false)
	ct.SetCCActive(true)
	check(map[string]bool{"kvm1": false, "ct2": true})
}

func TestKVMDisconnectClearsCCActive(t *testing.T) {
	cc, err := ron.NewServer(t.TempDir(), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cc.Destroy)

	for _, backchannel := range []bool{true, false} {
		t.Run("backchannel="+strconv.FormatBool(backchannel), func(t *testing.T) {
			vm := infoKVM(1, "kvm1")
			vm.Backchannel = backchannel
			vm.ActiveCC = true
			cc.RegisterVM(vm)

			if err := vm.Disconnect(cc); err != nil {
				t.Fatal(err)
			}

			want := !backchannel
			if vm.HasCC() != want {
				t.Errorf("HasCC() = %v after Disconnect, want %v", vm.HasCC(), want)
			}
			if got, _ := vm.Info("cc_active"); got != strconv.FormatBool(want) {
				t.Errorf("cc_active = %q after Disconnect, want %v", got, want)
			}
		})
	}
}

// A VM whose first launch failed was never connected to cc, so cc must dial
// its serial port when vm start launches it again. Starting the same QEMU
// again, as after vm stop, must not dial a second time.
func TestKVMConnectDialsOncePerQEMU(t *testing.T) {
	originalBase := *f_base
	*f_base = t.TempDir()
	t.Cleanup(func() { *f_base = originalBase })

	cc, err := ron.NewServer(t.TempDir(), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	// The monitor of DialSerial sleeps for its redial delay (5 s) before it
	// sees that the server is gone. This cleanup runs after cc.Destroy.
	t.Cleanup(func() {
		polltest.UntilWithin(t, "the serial monitor to end", 15*time.Second, func() bool {
			var stacks bytes.Buffer
			if err := pprof.Lookup("goroutine").WriteTo(&stacks, 1); err != nil {
				t.Fatal(err)
			}

			return !bytes.Contains(stacks.Bytes(), []byte("internal/ron.(*Server).DialSerial.func"))
		})
	})
	t.Cleanup(cc.Destroy)

	vm := testFlushableKVM(t, 1, "vm-1", "test", VM_RUNNING)
	vm.Backchannel = true

	// stands in for the serial port of QEMU
	ln, err := net.Listen("unix", vm.path("cc"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })

	dials := make(chan net.Conn, 2)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			dials <- conn
		}
	}()

	if err := vm.Connect(cc); err != nil {
		t.Fatal(err)
	}

	// Connect again only after the first dial: a second DialSerial before it
	// would replace the first monitor, and the test would see one dial anyway.
	select {
	case conn := <-dials:
		t.Cleanup(func() { conn.Close() })
	case <-time.After(5 * time.Second):
		t.Fatal("cc did not dial the serial port")
	}

	if err := vm.Connect(cc); err != nil {
		t.Fatal(err)
	}

	select {
	case conn := <-dials:
		conn.Close()
		t.Fatal("cc dialed the serial port twice")
	case <-time.After(time.Second):
	}
}

// A container that Flush disconnected but could not clean up stays, and vm
// start must listen for cc on its socket again.
func TestContainerConnectAfterDisconnect(t *testing.T) {
	cc, err := ron.NewServer(t.TempDir(), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cc.Destroy)

	vm := &ContainerVM{
		BaseVM:        &BaseVM{ID: 1, Name: "ct1", Type: CONTAINER, BaseConfig: BaseConfig{UUID: "uuid-ct1", Backchannel: true}},
		effectivePath: shortTempDir(t),
	}
	ccPath := filepath.Join(vm.effectivePath, "cc")

	for i := 0; i < 2; i++ {
		if err := vm.Connect(cc); err != nil {
			t.Fatal(err)
		}

		conn, err := net.Dial("unix", ccPath)
		if err != nil {
			t.Fatalf("connect %d: cc is not listening: %v", i+1, err)
		}
		conn.Close()

		if err := vm.Disconnect(cc); err != nil {
			t.Fatal(err)
		}
	}
}

// Bug: a guest on the cc socket of one container connected as another VM.
func TestContainerCCKeepsVM(t *testing.T) {
	const own, other = "0b8a5a3e-6f2d-4c1b-9e7a-3d5f1c2b4a69", "a5ba6920-5bcf-4022-b8cf-015425f7b05c"

	for name, tt := range map[string]struct {
		reported  string
		connected bool
	}{
		"own UUID":   {own, true},
		"no UUID":    {"", true},
		"other UUID": {other, false},
	} {
		t.Run(name, func(t *testing.T) {
			cc, err := ron.NewServer(t.TempDir(), "", nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(cc.Destroy)

			var paths []string
			for i, uuid := range []string{own, other} {
				vm := &ContainerVM{
					BaseVM:        &BaseVM{ID: i, Type: CONTAINER, BaseConfig: BaseConfig{UUID: uuid, Backchannel: true}},
					effectivePath: shortTempDir(t),
				}
				if err := vm.Connect(cc); err != nil {
					t.Fatal(err)
				}
				paths = append(paths, filepath.Join(vm.effectivePath, "cc"))
			}

			conn, err := net.Dial("unix", paths[0])
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()

			polltest.Within(t, "the handshake", func() {
				m := ron.Message{Type: ron.MESSAGE_CLIENT, Client: &ron.Client{UUID: tt.reported}, Version: "v1"}
				if _, err := io.WriteString(conn, "RON"); err != nil {
					t.Error(err)
				}
				if _, err := io.ReadFull(conn, make([]byte, 3)); err != nil {
					t.Error(err)
				}
				if err := gob.NewEncoder(conn).Encode(&m); err != nil {
					t.Error(err)
				}

				// the server answers, or it closes the connection
				_, err := conn.Read(make([]byte, 1))
				if (err == nil) != tt.connected {
					t.Errorf("read of the answer: error %v, want an answer: %v", err, tt.connected)
				}
			})
			if tt.connected {
				polltest.Until(t, "the client connects", func() bool { return cc.HasClient(own) })
			}
			if cc.HasClient(other) {
				t.Errorf("the guest of %v connected as the VM %v", own, other)
			}
		})
	}
}

// Flush and FlushAll disconnect a QUIT KVM VM with a backchannel from cc,
// which clears cc_active. They hold the VMs lock while the ron server takes
// its client lock and then the VM lock, so a lock-order problem hangs.
func TestVMsFlushClearsCCActive(t *testing.T) {
	for _, all := range []bool{false, true} {
		name := "Flush"
		if all {
			name = "FlushAll"
		}

		t.Run(name, func(t *testing.T) {
			originalBase := *f_base
			*f_base = t.TempDir()
			t.Cleanup(func() { *f_base = originalBase })

			cc, err := ron.NewServer(t.TempDir(), "", nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(cc.Destroy)

			vm := testFlushableKVM(t, 1, "vm-1", "test", VM_QUIT)
			vm.Backchannel = true
			vm.ActiveCC = true
			cc.RegisterVM(vm)

			vms := &VMs{m: map[int]VM{1: vm}}

			done := make(chan error, 1)
			go func() {
				if all {
					done <- vms.FlushAll(cc)
				} else {
					done <- vms.Flush("vm-1", cc)
				}
			}()

			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("flush: %v", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("flush did not complete in 10s")
			}

			if len(vms.m) != 0 {
				t.Errorf("VMs after the flush = %v, want none", vms.m)
			}
			if vm.HasCC() {
				t.Error("flushed VM has cc_active true, want false")
			}
		})
	}
}
