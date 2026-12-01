// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/sandia-minimega/minimega/v2/internal/qmp"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
)

// fakeQMP returns a QMP connection to a server that sends reply for each
// command after the handshake.
func fakeQMP(t *testing.T, reply string) qmp.Conn {
	t.Helper()

	path := filepath.Join(t.TempDir(), "qmp")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })

	accepted := make(chan net.Conn, 1)
	go func() {
		conn, err := l.Accept()
		if err != nil {
			close(accepted)
			return
		}
		accepted <- conn

		fmt.Fprintln(conn, `{"QMP":{}}`)
		dec := json.NewDecoder(conn)
		for {
			var req map[string]interface{}
			if err := dec.Decode(&req); err != nil {
				return
			}
			if req["execute"] == "qmp_capabilities" {
				fmt.Fprintln(conn, `{"return":{}}`)
				continue
			}
			fmt.Fprintln(conn, reply)
		}
	}()

	q, err := qmp.Dial(path)
	if err != nil {
		t.Fatal(err)
	}
	if conn := <-accepted; conn != nil {
		t.Cleanup(func() { conn.Close() })
	}

	return q
}

// TestVMSaveStatusKeepsOtherVMs checks that a VM that cannot answer a QMP
// query, such as a VM that quit, does not hide the status of the other VMs.
func TestVMSaveStatusKeepsOtherVMs(t *testing.T) {
	quit := testVM(KVM, VM_QUIT).(*KvmVM)
	quit.ID, quit.Name = 1, "quit"

	saved := testVM(KVM, VM_RUNNING).(*KvmVM)
	saved.ID, saved.Name = 2, "saved"
	saved.q = fakeQMP(t, `{"return":{"status":"completed"}}`)

	ns := &Namespace{Name: "test"}
	ns.VMs.m = map[int]VM{1: quit, 2: saved}

	resp := &minicli.Response{}
	if err := cliVMSave(ns, minicli.MustCompile("vm save"), resp); err != nil {
		t.Fatalf("vm save: %v", err)
	}

	want := [][]string{{"2", "saved", "completed", "100.00"}}
	if !reflect.DeepEqual(resp.Tabular, want) {
		t.Errorf("got rows %v, want %v", resp.Tabular, want)
	}
}

func TestParseMigrateStatus(t *testing.T) {
	ram := map[string]interface{}{"total": 200.0, "transferred": 50.0}

	tests := []struct {
		name      string
		reply     map[string]interface{}
		status    string
		completed float64
	}{
		{"no status", map[string]interface{}{}, "", 0},
		{"nil reply", nil, "", 0},
		{"non-string status", map[string]interface{}{"status": 1.0}, "", 0},
		{"none", map[string]interface{}{"status": "none"}, "", 0},
		{"setup", map[string]interface{}{"status": "setup"}, "setup", 0},
		{"cancelling", map[string]interface{}{"status": "cancelling", "ram": ram}, "cancelling", 25},
		{"cancelled", map[string]interface{}{"status": "cancelled"}, "cancelled", 0},
		{"active", map[string]interface{}{"status": "active", "ram": ram}, "active", 25},
		{"postcopy-device", map[string]interface{}{"status": "postcopy-device", "ram": ram}, "postcopy-device", 25},
		{"postcopy-active", map[string]interface{}{"status": "postcopy-active", "ram": ram}, "postcopy-active", 25},
		{"postcopy-paused", map[string]interface{}{"status": "postcopy-paused", "ram": ram}, "postcopy-paused", 25},
		{"postcopy-recover-setup", map[string]interface{}{"status": "postcopy-recover-setup", "ram": ram}, "postcopy-recover-setup", 25},
		{"postcopy-recover", map[string]interface{}{"status": "postcopy-recover", "ram": ram}, "postcopy-recover", 25},
		{"completed", map[string]interface{}{"status": "completed", "ram": ram}, "completed", 100},
		{"completed without ram", map[string]interface{}{"status": "completed"}, "completed", 100},
		{"failing", map[string]interface{}{"status": "failing", "ram": ram}, "failing", 25},
		{"failing without ram", map[string]interface{}{"status": "failing"}, "failing", 0},
		{"failed", map[string]interface{}{"status": "failed"}, "failed", 0},
		{"failed with ram", map[string]interface{}{"status": "failed", "ram": ram}, "failed", 0},
		{"colo", map[string]interface{}{"status": "colo"}, "colo", 0},
		{"pre-switchover", map[string]interface{}{"status": "pre-switchover", "ram": ram}, "pre-switchover", 25},
		{"device", map[string]interface{}{"status": "device", "ram": ram}, "device", 25},
		{"wait-unplug", map[string]interface{}{"status": "wait-unplug"}, "wait-unplug", 0},
		{"unknown status", map[string]interface{}{"status": "future-status", "ram": ram}, "future-status", 25},
		{"active without ram", map[string]interface{}{"status": "active"}, "active", 0},
		{"ram wrong type", map[string]interface{}{"status": "active", "ram": "lots"}, "active", 0},
		{"ram nil", map[string]interface{}{"status": "active", "ram": nil}, "active", 0},
		{
			"total zero",
			map[string]interface{}{"status": "active", "ram": map[string]interface{}{"total": 0.0, "transferred": 10.0}},
			"active", 0,
		},
		{
			"total negative",
			map[string]interface{}{"status": "active", "ram": map[string]interface{}{"total": -1.0, "transferred": 10.0}},
			"active", 0,
		},
		{
			"total missing",
			map[string]interface{}{"status": "active", "ram": map[string]interface{}{"transferred": 10.0}},
			"active", 0,
		},
		{
			"total wrong type",
			map[string]interface{}{"status": "active", "ram": map[string]interface{}{"total": "100", "transferred": 10.0}},
			"active", 0,
		},
		{
			"transferred missing",
			map[string]interface{}{"status": "active", "ram": map[string]interface{}{"total": 100.0}},
			"active", 0,
		},
		{
			"transferred wrong type",
			map[string]interface{}{"status": "active", "ram": map[string]interface{}{"total": 100.0, "transferred": int64(10)}},
			"active", 0,
		},
		{
			"transferred complete",
			map[string]interface{}{"status": "active", "ram": map[string]interface{}{"total": 100.0, "transferred": 100.0}},
			"active", 100,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			status, completed, err := parseMigrateStatus(tt.reply)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if status != tt.status {
				t.Errorf("status = %q, want %q", status, tt.status)
			}
			if completed != tt.completed {
				t.Errorf("completed = %v, want %v", completed, tt.completed)
			}
		})
	}
}

func TestKVMQemuArgsDefault(t *testing.T) {
	c := NewVMConfig()
	c.UUID = "11111111-2222-3333-4444-555555555555"

	args := c.qemuArgs(3, "/tmp/minimega/3")
	for _, seq := range [][]string{
		{"-name", "3"},
		{"-m", "2048"},
		{"-nographic"},
		{"-vnc", "unix:/tmp/minimega/3/vnc"},
		{"-smp", "1"},
		{"-qmp", "unix:/tmp/minimega/3/qmp,server=on"},
		{"-vga", "std"},
		{"-usb"},
		{"-device", "qemu-xhci,id=xhci"},
		{"-device", "usb-tablet,bus=usb-bus.0"},
		{"-pidfile", "/tmp/minimega/3/qemu.pid"},
		{"-cpu", "host"},
		{"-net", "none"},
		{"-S"},
		{"-drive", "media=cdrom"},
		{"-device", "pci-bridge,id=pci.1,chassis_nr=1"},
	} {
		if !hasArgSequence(args, seq...) {
			t.Errorf("missing argument sequence %q in %q", seq, args)
		}
	}

	if n := len(args); n < 2 || args[n-2] != "-uuid" || args[n-1] != c.UUID {
		t.Errorf("arguments do not end with -uuid %v: %q", c.UUID, args)
	}

	joined := strings.Join(args, " ")
	for _, forbidden := range []string{"-mem-path", "-display", "-incoming", "-M ", "-kernel"} {
		if strings.Contains(joined, forbidden) {
			t.Errorf("default arguments contain %q: %s", forbidden, joined)
		}
	}
}

// qmpRecorder serves a minimal QMP socket. handler maps each command to the reply
// object sent back; every executed command name and its arguments are
// recorded.
type qmpRecorder struct {
	mu   sync.Mutex
	cmds []map[string]interface{}
}

func (f *qmpRecorder) executed(name string) []map[string]interface{} {
	f.mu.Lock()
	defer f.mu.Unlock()

	var res []map[string]interface{}
	for _, c := range f.cmds {
		if c["execute"] == name {
			res = append(res, c)
		}
	}
	return res
}

// newTestKVM returns a KvmVM wired to a fake QMP server.
func newTestKVM(t *testing.T, handler func(cmd map[string]interface{}) interface{}) (*KvmVM, *qmpRecorder) {
	t.Helper()

	dir := t.TempDir()
	l, err := net.Listen("unix", filepath.Join(dir, "qmp"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })

	f := &qmpRecorder{}
	accepted := make(chan net.Conn, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)

		c, err := l.Accept()
		if err != nil {
			close(accepted)
			return
		}
		defer c.Close()
		accepted <- c

		enc, dec := json.NewEncoder(c), json.NewDecoder(c)
		enc.Encode(map[string]interface{}{"QMP": map[string]interface{}{}})
		for {
			var cmd map[string]interface{}
			if dec.Decode(&cmd) != nil {
				return
			}
			if cmd["execute"] == "qmp_capabilities" {
				enc.Encode(map[string]interface{}{"return": map[string]interface{}{}})
				continue
			}
			f.mu.Lock()
			f.cmds = append(f.cmds, cmd)
			f.mu.Unlock()
			enc.Encode(handler(cmd))
		}
	}()

	vm := &KvmVM{BaseVM: &BaseVM{instancePath: dir}, hotplug: map[int]vmHotplug{}}
	vm.Tags = map[string]string{}
	vm.q, err = qmp.Dial(filepath.Join(dir, "qmp"))
	if err != nil {
		t.Fatal(err)
	}
	// closing the server side ends both the server goroutine and the qmp reader
	if c := <-accepted; c != nil {
		t.Cleanup(func() {
			c.Close()
			<-done
		})
	}

	return vm, f
}

func ret(v interface{}) interface{} { return map[string]interface{}{"return": v} }

func TestSaveMultiDiskNames(t *testing.T) {
	out, src := t.TempDir(), t.TempDir()
	var job string
	vm, f := newTestKVM(t, func(cmd map[string]interface{}) interface{} {
		args, _ := cmd["arguments"].(map[string]interface{})
		switch cmd["execute"] {
		case "query-block":
			var devs []interface{}
			for i := 0; i < 4; i++ {
				devs = append(devs, map[string]interface{}{
					"device": fmt.Sprintf("drive%d", i),
					"inserted": map[string]interface{}{
						"file": fmt.Sprintf("%s/9/disk%d", *f_base, i),
						"image": map[string]interface{}{
							"format":       "qcow2",
							"virtual-size": 1048576,
							"backing-image": map[string]interface{}{
								"filename": filepath.Join(src, fmt.Sprintf("base%d.qcow2", i)),
								"format":   "qcow2",
							},
						},
					},
				})
			}
			return ret(devs)
		case "blockdev-backup":
			job, _ = args["job-id"].(string)
		case "query-jobs":
			return ret([]interface{}{map[string]interface{}{"id": job, "type": "backup", "status": "concluded"}})
		}
		return ret(map[string]interface{}{})
	})
	vm.ID = 9
	vm.Disks = DiskConfigs{{}}

	// fake qemu-img that records the arguments of each image that Save creates
	bin, createLog := t.TempDir(), filepath.Join(out, "create.log")
	script := "#!/bin/sh\necho \"$*\" >> '" + createLog + "'\n"
	if err := os.WriteFile(filepath.Join(bin, "qemu-img"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))

	if err := vm.Save(filepath.Join(out, "vm.qcow2")); err != nil {
		t.Fatal(err)
	}

	var want, wantCreate []string
	for i, s := range []string{"vm.qcow2", "vm.qcow2.1", "vm.qcow2.2", "vm.qcow2.3"} {
		target := filepath.Join(out, s)
		backing, err := filepath.Rel(out, filepath.Join(src, fmt.Sprintf("base%d.qcow2", i)))
		if err != nil {
			t.Fatal(err)
		}
		want = append(want, target)
		wantCreate = append(wantCreate, fmt.Sprintf("create -f qcow2 -b %s -F qcow2 %s 1048576", backing, target))
	}
	if b, err := os.ReadFile(createLog); err != nil {
		t.Fatal(err)
	} else if got := strings.Split(strings.TrimSpace(string(b)), "\n"); !reflect.DeepEqual(got, wantCreate) {
		t.Errorf("qemu-img calls = %q, want %q", got, wantCreate)
	}

	cmds := f.executed("blockdev-add")
	if len(cmds) != len(want) {
		t.Fatalf("got %d blockdev-add commands, want %d", len(cmds), len(want))
	}
	for i, c := range cmds {
		file, _ := c["arguments"].(map[string]interface{})["file"].(map[string]interface{})
		if got := file["filename"]; got != want[i] {
			t.Errorf("disk %d saved to %v, want %v", i, got, want[i])
		}
	}

	backups := f.executed("blockdev-backup")
	if len(backups) != len(want) {
		t.Fatalf("got %d blockdev-backup commands, want %d", len(backups), len(want))
	}
	for i, c := range backups {
		if got := c["arguments"].(map[string]interface{})["device"]; got != fmt.Sprintf("drive%d", i) {
			t.Errorf("backup %d copied device %v, want drive%d", i, got, i)
		}
	}
	if n := len(f.executed("drive-backup")); n != 0 {
		t.Errorf("sent %d drive-backup commands, want none", n)
	}
}

func TestAddNICBadBridgeLeavesNoNIC(t *testing.T) {
	// with no ovs-vsctl on PATH the bridge cannot be created, so the test
	// neither needs nor touches host networking
	t.Setenv("PATH", t.TempDir())

	vm, f := newTestKVM(t, func(map[string]interface{}) interface{} {
		return ret("")
	})

	err := vm.AddNIC(NetConfig{Bridge: "no-such-bridge", VLAN: 100, MAC: "00:11:22:33:44:55"})
	if err == nil {
		t.Fatal("AddNIC on an unusable bridge succeeded")
	}
	if len(vm.Networks) != 0 {
		t.Errorf("failed AddNIC left %d NIC(s) recorded: %+v", len(vm.Networks), vm.Networks)
	}
	if n := len(f.executed("human-monitor-command")); n != 0 {
		t.Errorf("sent %d QMP commands for a NIC that has no tap", n)
	}
}

// hmpHandler replies to human-monitor-command with out(command-line).
func hmpHandler(out func(line string) string) func(map[string]interface{}) interface{} {
	return func(cmd map[string]interface{}) interface{} {
		line, _ := cmd["arguments"].(map[string]interface{})["command-line"].(string)
		return ret(out(line))
	}
}

func hmpLines(f *qmpRecorder) []string {
	var res []string
	for _, c := range f.executed("human-monitor-command") {
		res = append(res, c["arguments"].(map[string]interface{})["command-line"].(string))
	}
	return res
}

// A netdev whose NIC device cannot be added must be deleted again, or QEMU
// keeps it and its tap open with no NIC record to clean it up.
func TestQMPAddNICDeviceAddFailsDeletesNetdev(t *testing.T) {
	vm, f := newTestKVM(t, hmpHandler(func(line string) string {
		if strings.HasPrefix(line, "device_add") {
			return "Bus 'pci.0' does not support hotplugging"
		}
		return ""
	}))

	if err := vm.qmpAddNIC(NetConfig{Tap: "mega_tap7", Driver: "e1000", MAC: "00:11:22:33:44:55"}); err == nil {
		t.Fatal("qmpAddNIC reported success when device_add failed")
	}
	lines := hmpLines(f)
	if len(lines) != 3 || !strings.HasPrefix(lines[0], "netdev_add") ||
		!strings.HasPrefix(lines[1], "device_add") || lines[2] != "netdev_del mega_tap7" {
		t.Errorf("HMP commands = %q, want netdev_add, device_add, netdev_del mega_tap7", lines)
	}
}

func TestHotplugDriveAddFails(t *testing.T) {
	vm, f := newTestKVM(t, hmpHandler(func(line string) string {
		return "Could not open '/nonexistent.img': No such file or directory"
	}))

	if err := vm.Hotplug("/nonexistent.img", "", ""); err == nil {
		t.Error("Hotplug reported success for a drive QEMU could not open")
	}
	if len(vm.hotplug) != 0 {
		t.Errorf("recorded nonexistent device: %v", vm.hotplug)
	}
	for _, l := range hmpLines(f) {
		if strings.HasPrefix(l, "device_add") {
			t.Errorf("sent %q after drive_add failed", l)
		}
	}
}

func TestHotplugDeviceAddFailsRollsBackDrive(t *testing.T) {
	vm, f := newTestKVM(t, hmpHandler(func(line string) string {
		switch {
		case strings.HasPrefix(line, "drive_add"):
			return "OK" // what QEMU prints for a successful if=none drive_add
		case strings.HasPrefix(line, "device_add"):
			return "Bus 'usb-bus.0' not found"
		}
		return ""
	}))

	if err := vm.Hotplug("/img", "", ""); err == nil {
		t.Error("Hotplug reported success when device_add failed")
	}
	if len(vm.hotplug) != 0 {
		t.Errorf("recorded nonexistent device: %v", vm.hotplug)
	}
	lines := hmpLines(f)
	if last := lines[len(lines)-1]; last != "drive_del hotplug0" {
		t.Errorf("drive leaked, last HMP command %q (all: %q)", last, lines)
	}
}

func TestHotplugSuccess(t *testing.T) {
	vm, _ := newTestKVM(t, hmpHandler(func(line string) string {
		if strings.HasPrefix(line, "drive_add") {
			return "OK"
		}
		return ""
	}))

	if err := vm.Hotplug("/img", "", ""); err != nil {
		t.Fatal(err)
	}
	if len(vm.hotplug) != 1 {
		t.Errorf("hotplug = %v, want one device", vm.hotplug)
	}
}

// Concurrent QMP users must each get their own reply back.
func TestQMPConcurrentCommandsGetOwnReplies(t *testing.T) {
	vm, _ := newTestKVM(t, func(cmd map[string]interface{}) interface{} {
		if cmd["execute"] == "query-migrate" {
			return ret(map[string]interface{}{"status": "setup"})
		}
		return ret(map[string]interface{}{"id": cmd["id"]})
	})

	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 400; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start

			if i%2 == 0 {
				status, _, err := vm.QueryMigrate()
				if err != nil || status != "setup" {
					t.Errorf("QueryMigrate got (%q, %v), want setup", status, err)
				}
				return
			}

			out, err := vm.QMPRaw(fmt.Sprintf(`{"execute":"echo","id":%d}`, i))
			if err != nil || !strings.Contains(out, fmt.Sprintf(`"id":%d}`, i)) {
				t.Errorf("QMPRaw %d got %q, %v", i, out, err)
			}
		}(i)
	}
	close(start)
	wg.Wait()
}

func TestReadQemuOverrideMalformed(t *testing.T) {
	vm := &KVMConfig{}
	err := vm.ReadFieldConfig(strings.NewReader("vm config qemu-override onlymatch\n"), "qemu-override", "", nil)
	if err == nil {
		t.Fatal("expected error for a qemu-override line with one argument")
	}
	if err := vm.ReadFieldConfig(strings.NewReader("vm config qemu-override a b\n"), "qemu-override", "", nil); err != nil {
		t.Fatal(err)
	}
	if len(vm.QemuOverride) != 1 || vm.QemuOverride[0].Match != "a" || vm.QemuOverride[0].Repl != "b" {
		t.Errorf("got %v", vm.QemuOverride)
	}
}

func TestQMPRoutineEvent(t *testing.T) {
	rtc := func(offset interface{}) map[string]interface{} {
		return map[string]interface{}{
			"event": "RTC_CHANGE",
			"data":  map[string]interface{}{"offset": offset},
		}
	}

	tests := []struct {
		name string
		msg  map[string]interface{}
		want bool
	}{
		{"rtc zero offset", rtc(float64(0)), true},
		{"rtc nonzero offset", rtc(float64(-3)), false},
		{"rtc without data", map[string]interface{}{"event": "RTC_CHANGE"}, false},
		{"other event", map[string]interface{}{"event": "VNC_CONNECTED"}, false},
	}

	for _, tt := range tests {
		if got := qmpRoutineEvent(tt.msg); got != tt.want {
			t.Errorf("%v: got %v, want %v", tt.name, got, tt.want)
		}
	}
}
