// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/sandia-minimega/minimega/v2/internal/iomeshage"
	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/internal/qmp"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
	"pgregory.net/rapid"
)

// Bug: a launch did not wait for the files of a glob.
func TestIOMWaitGlob(t *testing.T) {
	useEmptyMesh(t)
	old := iomStatus
	t.Cleanup(func() { iomStatus = old })

	for _, tt := range []struct {
		file, transfer string
		waits          bool
	}{
		{"disks/*.qcow2", "disks/a.qcow2", true},
		{"disks/a?.img", "disks/a1.img", true},
		{"disks/[ab].img", "disks/b.img", true},
		{"vm*", "vm1/disk.img", true}, // the glob matches a directory
		{"disks/a.qcow2", "disks/a.qcow2", true},
		{"disks", "disks/sub/a.qcow2", true},
		{"a.qcow2", "disks/a.qcow2", true}, // the name is a part of the transfer
		{"disks/*.qcow2", "other/a.qcow2", false},
		{"disks/*.qcow2", "disks/a.img", false},
		{"[", "a", false}, // not a valid pattern
	} {
		t.Run(strings.ReplaceAll(tt.file+" "+tt.transfer, "/", ":"), func(t *testing.T) {
			// the transfer is in flight for one poll
			polls := 0
			iomStatus = func() []*iomeshage.Transfer {
				polls++
				if polls > 1 {
					return nil
				}
				return []*iomeshage.Transfer{{Filename: tt.transfer, NumParts: 1}}
			}

			w := iom.AddWaiter(tt.file)
			defer w.Release()
			if err := iomWait(tt.file, "", w); err != nil {
				t.Fatal(err)
			}
			if waited := polls == 2; waited != tt.waits {
				t.Errorf("%v polls, waited %v, want %v", polls, waited, tt.waits)
			}
		})
	}
}

// Bug: vm save reported success when QEMU could not say if the copy of a disk
// had ended.
func TestSaveJobQueryError(t *testing.T) {
	for _, tt := range []struct {
		refuse string
		copies int
	}{
		{"query-block", 0},
		{"query-block-jobs", 1},
	} {
		t.Run(tt.refuse, func(t *testing.T) {
			vm, rec := newTestKVM(t, func(cmd map[string]interface{}) interface{} {
				switch cmd["execute"] {
				case tt.refuse:
					return map[string]interface{}{"error": map[string]interface{}{"desc": "gone"}}
				case "query-block":
					return ret([]interface{}{map[string]interface{}{
						"device": "ide0-hd0", "inserted": map[string]interface{}{"file": "/base/9/disk-0.qcow2"}}})
				}
				return ret(map[string]interface{}{})
			})
			vm.instancePath, vm.Disks = "/base/9", DiskConfigs{{Path: "/base/9/disk-0.qcow2"}}

			if err := vm.Save("/out/vm.qcow2", func(string) {}); err == nil {
				t.Error("save with no answer of QEMU succeeded")
			}
			if n := len(rec.executed("drive-backup")); n != tt.copies {
				t.Errorf("%v drive-backup commands, want %v", n, tt.copies)
			}
		})
	}
}

// kvmTVerbs returns the names of the HMP commands, and each delete in full.
func kvmTVerbs(rec *qmpRecorder) []string {
	var res []string
	for _, line := range hmpLines(rec) {
		verb, _, _ := strings.Cut(line, " ")
		if strings.HasSuffix(verb, "_del") {
			verb = line
		}
		res = append(res, verb)
	}

	return res
}

// Bug: when the removal of a drive failed after a failed hotplug, the log had
// no word about it.
func TestHotplugRollbackError(t *testing.T) {
	logs := vmcTLog(t, log.ERROR)
	vm, rec := newTestHotplugKVM(t, map[string]string{
		"device_add ": "Error: Bus 'usb-bus.0' not found\r\n",
		"drive_del ":  "Error: Device 'hotplug0' is in use\r\n",
	})

	if err := vm.Hotplug("/img", "", ""); err == nil || err.Error() != "device_add: Error: Bus 'usb-bus.0' not found" {
		t.Errorf("error %v, want the one of device_add", err)
	}
	if len(vm.hotplug) != 0 {
		t.Errorf("records %v, want none", vm.hotplug)
	}
	if d := cmp.Diff([]string{"drive_add", "device_add", "drive_del hotplug0"}, kvmTVerbs(rec)); d != "" {
		t.Errorf("commands (-want +got):\n%s", d)
	}
	want := "unable to remove drive hotplug0: Error: Device 'hotplug0' is in use"
	if got := strings.Join(logs.Dump(), ""); !strings.Contains(got, want) {
		t.Errorf("log %q, want %q", got, want)
	}
}

func TestKVMReadFieldConfig(t *testing.T) {
	long := "vm config disks " + strings.Repeat("a", configLineMax+1)

	for _, tt := range []struct {
		name, field, config string
		disks, overrides    []string
		err, log            string
		logs                int // lines with log
	}{
		// Bug: the log had "<nil>" in place of the disk.
		{name: "same disk", field: "disks", config: "vm config disks /a /b\nvm config disks /a\n",
			disks: []string{"/a", "/b", "/a"}, log: "disk /a appears more than once in the config", logs: 1},
		{name: "same disk three times", field: "disks", config: "vm config disks /a /a /a\n",
			disks: []string{"/a", "/a", "/a"}, log: "disk /a appears more than once in the config", logs: 2},
		{name: "other lines", field: "disks", config: "# vm config disks x\nvm config disks /a /b,virtio\nvm config memory 1\n",
			disks: []string{"/a", "/b,virtio"}},
		{name: "bad spec", field: "disks", config: "vm config disks /a,ide,none,bad /b\n",
			disks: []string{"/b"}, log: "malformed diskspec", logs: 1},
		{name: "long disk line", field: "disks", config: long, err: "token too long"},
		{name: "long override line", field: "qemu-override", config: long, err: "token too long"},
		{name: "field of another config", field: "networks", config: "vm config networks 1\n"},
		{name: "overrides", field: "qemu-override", config: "vm config disks /a\nvm config qemu-override a b\nvm config qemu-override \"c d\" \"\"\n",
			overrides: []string{"a>b", "c d>"}},
		{name: "malformed override", field: "qemu-override", config: "vm config qemu-override onlymatch\n", err: "malformed qemu-override line"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			logs := vmcTLog(t, log.WARN)

			var vm KVMConfig
			err := vm.ReadFieldConfig(strings.NewReader(tt.config), tt.field, "", nil)
			if (tt.err == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), tt.err) {
				t.Errorf("error %v, want %q", err, tt.err)
			}

			var disks, overrides []string
			for _, d := range vm.Disks {
				disks = append(disks, d.String())
			}
			for _, o := range vm.QemuOverride {
				overrides = append(overrides, o.Match+">"+o.Repl)
			}
			if d := cmp.Diff(tt.disks, disks); d != "" {
				t.Errorf("disks (-want +got):\n%s", d)
			}
			if d := cmp.Diff(tt.overrides, overrides); d != "" {
				t.Errorf("overrides (-want +got):\n%s", d)
			}

			var got []string
			for _, line := range logs.Dump() {
				if !strings.Contains(line, "file does not exist") {
					got = append(got, line)
				}
			}
			if len(got) != tt.logs {
				t.Errorf("log %q, want %v lines", got, tt.logs)
			}
			for _, line := range got {
				if !strings.Contains(line, tt.log) {
					t.Errorf("log line %q, want %q", line, tt.log)
				}
			}
		})
	}
}

func TestHotplugAdd(t *testing.T) {
	type devs = map[int]vmHotplug

	for _, tt := range []struct {
		name, version string
		xhci          bool
		have          devs
		driveAdd      string // the reply of QEMU, or "" for "OK"
		err, bus      string
		id            int
	}{
		{name: "default", bus: "usb-bus.0"},
		{name: "1.1", version: "1.1", xhci: true, bus: "usb-bus.0"},
		{name: "2.0 ehci", version: "2.0", bus: "ehci.0"},
		{name: "2.0 xhci", version: "2.0", xhci: true, bus: "xhci.0"},
		{name: "3.0", version: "3.0", xhci: true, bus: "xhci.0"},
		{name: "next ID", have: devs{0: {}, 4: {}}, bus: "usb-bus.0", id: 5},
		{name: "3.0 ehci", version: "3.0", err: "invalid version: `3.0`. VM configured for EHCI instead of XHCI"},
		{name: "bad version", version: "4", err: "invalid version: `4`"},
		{name: "drive refused", driveAdd: "Could not open '/img'", err: "drive_add: Could not open '/img'"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			reply := tt.driveAdd
			if reply == "" {
				reply = "OK\r\n"
			}
			vm, rec := newTestHotplugKVM(t, map[string]string{"drive_add ": reply})
			vm.UsbUseXHCI = tt.xhci
			for id, d := range tt.have {
				vm.hotplug[id] = d
			}

			err := vm.Hotplug("/img", tt.version, "sn1")

			if tt.err != "" {
				if err == nil || err.Error() != tt.err {
					t.Errorf("error %v, want %q", err, tt.err)
				}
				if len(vm.hotplug) != 0 {
					t.Errorf("records %v, want none", vm.hotplug)
				}
				for _, verb := range kvmTVerbs(rec) {
					if verb != "drive_add" {
						t.Errorf("sent %q after the error", verb)
					}
				}
				return
			}

			if err != nil {
				t.Fatal(err)
			}
			hid := fmt.Sprintf("hotplug%v", tt.id)
			want := []string{
				"drive_add 0 id=" + hid + ",if=none,file=/img",
				"device_add usb-storage,id=" + hid + ",drive=" + hid + ",bus=" + tt.bus + ",serial=sn1",
			}
			if d := cmp.Diff(want, hmpLines(rec)); d != "" {
				t.Errorf("commands (-want +got):\n%s", d)
			}
			version := tt.version
			if version == "" {
				version = "1.1"
			}
			if got := vm.HotplugInfo()[tt.id]; got != (vmHotplug{"/img", version}) {
				t.Errorf("record %v, want /img with the version %v", got, version)
			}
		})
	}
}

func TestHotplugRemoveNoDevice(t *testing.T) {
	vm, rec := newTestHotplugKVM(t, nil)

	if err := vm.HotplugRemoveAll(); err == nil || err.Error() != "no hotplug devices to remove" {
		t.Errorf("remove all: error %v", err)
	}
	vm.hotplug[0] = vmHotplug{"/img", "1.1"}
	if err := vm.HotplugRemove(3); err == nil || err.Error() != "no such hotplug device" {
		t.Errorf("remove an unknown device: error %v", err)
	}
	if lines := hmpLines(rec); len(lines) != 0 {
		t.Errorf("sent %q, want nothing", lines)
	}
}

func TestQMPAddNICRefused(t *testing.T) {
	for _, tt := range []struct {
		name string
		fail map[string]string
		want []string
	}{
		{"netdev", map[string]string{"netdev_add": "no tap"}, []string{"netdev_add"}},
		{"device", map[string]string{"device_add": "no slot"}, []string{"netdev_add", "device_add", "netdev_del t0"}},
		{"device and delete", map[string]string{"device_add": "no slot", "netdev_del": "busy"}, []string{"netdev_add", "device_add", "netdev_del t0"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			vm, rec := newTestHotplugKVM(t, tt.fail)
			// the error is the first one of QEMU, not the one of the delete
			if _, err := vm.qmpAddNIC(NetConfig{Tap: "t0", Driver: "e1000"}); err == nil || !strings.HasPrefix(err.Error(), "no ") {
				t.Errorf("error %v, want the reply to the add", err)
			}
			if d := cmp.Diff(tt.want, kvmTVerbs(rec)); d != "" {
				t.Errorf("commands (-want +got):\n%s", d)
			}
		})
	}

	if _, err := (&KvmVM{}).qmpAddNIC(NetConfig{}); !errors.Is(err, qmp.ERR_READY) {
		t.Errorf("VM with no QEMU: error %v, want %v", err, qmp.ERR_READY)
	}
}

func TestBaremetalRefusals(t *testing.T) {
	for _, tt := range []struct {
		name, want string
		change     func(c *VMConfig)
	}{
		{"valid", "", func(c *VMConfig) {}},
		{"kernel", "firmware image", func(c *VMConfig) { c.KernelPath = "" }},
		{"backchannel", "MiniCCC backchannel", func(c *VMConfig) { c.Backchannel = true }},
		{"copy and paste", "bidirectional copy and paste", func(c *VMConfig) { c.BidirectionalCopyPaste = true }},
		{"ports", "virtio serial ports", func(c *VMConfig) { c.VirtioPorts = "1" }},
		{"cdrom", "disks, CD-ROMs, or migrated VM state", func(c *VMConfig) { c.CdromPath = "/a" }},
		{"disk", "disks, CD-ROMs, or migrated VM state", func(c *VMConfig) { c.Disks = DiskConfigs{{Path: "/a"}} }},
		{"migrate", "disks, CD-ROMs, or migrated VM state", func(c *VMConfig) { c.MigratePath = "/a" }},
		{"tpm", "TPM devices", func(c *VMConfig) { c.TpmSocketPath = "/a" }},
		{"nic", "bare-metal NIC driver", func(c *VMConfig) { c.Networks = NetConfigs{{Driver: "lan9118"}} }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := NewVMConfig()
			c.Baremetal, c.Backchannel, c.KernelPath = true, false, "/firmware/RTOSDemo.out"
			tt.change(&c)

			_, err := NewKVM("rtos", "test", c)
			if (tt.want == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error %v, want %q", err, tt.want)
			}
		})
	}
}

func TestKVMConflicts(t *testing.T) {
	disks := func(paths []string) (res DiskConfigs) {
		for _, p := range paths {
			res = append(res, DiskConfig{Path: p})
		}
		return res
	}
	base := func(name string, snapshot bool) *BaseVM {
		vm := &BaseVM{Name: name}
		vm.UUID, vm.Snapshot = name, snapshot
		return vm
	}
	kvm := func(name string, snapshot bool, paths ...string) *KvmVM {
		return &KvmVM{BaseVM: base(name, snapshot), KVMConfig: KVMConfig{Disks: disks(paths)}}
	}
	android := func(name string, snapshot bool, paths ...string) *AndroidVM {
		vm := &AndroidVM{BaseVM: base(name, snapshot)}
		vm.Disks = disks(paths)
		return vm
	}

	for _, tt := range []struct {
		name string
		a    *KvmVM
		b    VM
		want string
	}{
		{"kvm, no common disk", kvm("a", false, "/1"), kvm("b", false, "/2"), ""},
		{"kvm, both snapshot", kvm("a", true, "/1"), kvm("b", true, "/1"), ""},
		{"kvm, one writes", kvm("a", true, "/0", "/1"), kvm("b", false, "/1"), "disk conflict with vm a: /1"},
		{"kvm, the other writes", kvm("a", false, "/1"), kvm("b", true, "/1"), "disk conflict with vm a: /1"},
		{"kvm, name", kvm("a", true), kvm("a", true), "duplicate VM name: a"},
		{"android, no common disk", kvm("a", false, "/1"), android("b", false, "/2"), ""},
		{"android, both snapshot", kvm("a", true, "/1"), android("b", true, "/1"), ""},
		{"android, one writes", kvm("a", false, "/1"), android("b", true, "/2", "/1"), "disk conflict with android vm b: /1"},
		{"android, the other writes", kvm("a", true, "/1"), android("b", false, "/1"), "disk conflict with android vm b: /1"},
		{"android, name", kvm("a", true), android("a", true), "duplicate VM name: a"},
		{"container", kvm("a", true), &ContainerVM{BaseVM: base("b", true)}, ""},
		{"container, name", kvm("a", true), &ContainerVM{BaseVM: base("a", true)}, "duplicate VM name: a"},
		{"no VM", kvm("a", true), nil, "unknown VM type"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := ""
			if err := tt.a.Conflicts(tt.b); err != nil {
				got = err.Error()
			}
			if got != tt.want {
				t.Errorf("error %q, want %q", got, tt.want)
			}
		})
	}
}

func TestKVMCdrom(t *testing.T) {
	refuse := "" // the command that QEMU refuses
	vm, rec := newTestKVM(t, func(cmd map[string]interface{}) interface{} {
		if cmd["execute"] == refuse {
			return map[string]interface{}{"error": map[string]interface{}{"desc": "locked"}}
		}
		return ret(map[string]interface{}{})
	})

	if err := vm.EjectCD(false); err == nil || err.Error() != "no cdrom inserted" {
		t.Errorf("eject of nothing: error %v", err)
	}

	// CdromPath is what saved configurations and vm info show
	for _, step := range []struct {
		name, refuse, change string // no change is an eject
		force, fails         bool
		path                 string
		ejects, changes      int
	}{
		{name: "insert", change: "/a.iso", path: "/a.iso", changes: 1},
		{name: "change with a locked tray", refuse: "eject", change: "/b.iso", fails: true, path: "/a.iso", ejects: 1, changes: 1},
		{name: "change to a bad image", refuse: "blockdev-change-medium", change: "/b.iso", force: true, fails: true, ejects: 2, changes: 2},
		{name: "insert again", change: "/b.iso", path: "/b.iso", ejects: 2, changes: 3},
		{name: "change", change: "/c.iso", force: true, path: "/c.iso", ejects: 3, changes: 4},
		{name: "eject", force: true, ejects: 4, changes: 4},
	} {
		refuse = step.refuse
		var err error
		if step.change != "" {
			err = vm.ChangeCD(step.change, step.force)
		} else {
			err = vm.EjectCD(step.force)
		}
		if (err != nil) != step.fails || vm.CdromPath != step.path {
			t.Errorf("%v: error %v, path %q, want %q", step.name, err, vm.CdromPath, step.path)
		}
		ejects, changes := rec.executed("eject"), rec.executed("blockdev-change-medium")
		if len(ejects) != step.ejects || len(changes) != step.changes {
			t.Fatalf("%v: %v ejects and %v changes, want %v and %v", step.name, len(ejects), len(changes), step.ejects, step.changes)
		}
	}

	var force []interface{}
	for _, c := range rec.executed("eject") {
		force = append(force, c["arguments"].(map[string]interface{})["force"])
	}
	if d := cmp.Diff([]interface{}{false, true, true, true}, force); d != "" {
		t.Errorf("force of the ejects (-want +got):\n%s", d)
	}
}

// A relative name is a file in the files folder. The save waits for the end of
// the copy job.
func TestKVMRelativeNames(t *testing.T) {
	jobs := []interface{}{map[string]interface{}{"device": "ide0-hd0"}}
	disk := filepath.Join(t.TempDir(), "disk-0.qcow2")
	vm, rec := newTestKVM(t, func(cmd map[string]interface{}) interface{} {
		switch cmd["execute"] {
		case "query-block":
			return ret([]interface{}{map[string]interface{}{
				"device": "ide0-hd0", "inserted": map[string]interface{}{"file": disk}}})
		case "query-block-jobs":
			r := ret(jobs)
			jobs = []interface{}{} // the job ends after the first query
			return r
		}
		return ret(map[string]interface{}{})
	})
	vm.instancePath, vm.Disks = filepath.Dir(disk), DiskConfigs{{Path: disk}}

	if err := vm.Save("saved/a.hdd", func(string) {}); err != nil {
		t.Fatal(err)
	}
	if n := len(rec.executed("query-block-jobs")); n != 2 {
		t.Errorf("%v queries of the copy job, want 2", n)
	}
	if err := vm.Migrate("saved/a.state"); err != nil {
		t.Fatal(err)
	}

	for cmd, name := range map[string]string{"drive-backup": "saved/a.hdd", "migrate": "saved/a.state"} {
		b, err := json.Marshal(rec.executed(cmd))
		if err != nil {
			t.Fatal(err)
		}
		if want := filepath.Join(*f_iomBase, name); !strings.Contains(string(b), want) {
			t.Errorf("%v commands %s, want the path %v", cmd, b, want)
		}
	}
}

func TestKVMScreenshotErrors(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())

	ok := ret(map[string]interface{}{})
	for _, tt := range []struct {
		name  string
		reply interface{}
		file  string // what QEMU writes, or "" for no file
		want  string
	}{
		{"good file", ok, "P6\n2 1\n255\n\xff\x00\x00\x00\xff\x00", ""},
		{"refused", map[string]interface{}{"error": map[string]interface{}{}}, "", "screendump"},
		{"no file", ok, "", "no such file"},
		{"bad file", ok, "P6 x", "could not read image width"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var dir string
			vm, _ := newTestKVM(t, func(cmd map[string]interface{}) interface{} {
				name := cmd["arguments"].(map[string]interface{})["filename"].(string)
				dir = filepath.Dir(name)
				if tt.file != "" {
					if err := os.WriteFile(name, []byte(tt.file), 0o600); err != nil {
						t.Error(err)
					}
				}
				return tt.reply
			})
			if _, err := vm.Screenshot(0); err == nil || err.Error() != vmNotRunning("0").Error() {
				t.Errorf("VM that does not run: error %v", err)
			}

			vm.State = VM_RUNNING
			img, err := vm.Screenshot(0)
			if (tt.want == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error %v, want %q", err, tt.want)
			}
			if err == nil {
				if p, err := png.Decode(bytes.NewReader(img)); err != nil || p.Bounds().Dx() != 2 || p.Bounds().Dy() != 1 {
					t.Errorf("image %v, error %v, want a size of 2x1", p, err)
				}
			}
			// after a timeout, QEMU writes the file late, and the flush of the VM removes it
			if dir != vm.instancePath {
				t.Errorf("folder of the file = %q, want %q", dir, vm.instancePath)
			}
			if files, _ := filepath.Glob(vm.path("screenshot_*")); len(files) != 0 {
				t.Errorf("files left: %v", files)
			}
		})
	}
}

func TestKVMStop(t *testing.T) {
	refuse := true
	vm, _ := newTestKVM(t, func(map[string]interface{}) interface{} {
		if refuse {
			return map[string]interface{}{"error": map[string]interface{}{"class": "GenericError", "desc": "no luck"}}
		}
		return ret(map[string]interface{}{})
	})
	vm.ID = 3

	if err := vm.Stop(); err == nil || err.Error() != vmNotRunning("3").Error() {
		t.Errorf("VM that does not run: error %v", err)
	}

	vm.State = VM_RUNNING
	if err := vm.Stop(); err == nil || err.Error() != "unstoppable: 3: could not stop VM: no luck" || vm.State != VM_RUNNING {
		t.Errorf("QEMU refuses the stop: error %v, state %v", err, vm.State)
	}

	refuse, vm.State = false, VM_RUNNING
	if err := vm.Stop(); err != nil || vm.State != VM_PAUSED {
		t.Errorf("stop: error %v, state %v", err, vm.State)
	}

	refuse = true
	if err := vm.Start(); err == nil || !strings.HasPrefix(err.Error(), "unable to start: ") || vm.State != VM_PAUSED {
		t.Errorf("QEMU refuses the start: error %v, state %v", err, vm.State)
	}
}

func TestSuggestNoQEMU(t *testing.T) {
	ns := vmcTNamespace(t)
	ns.vmConfig.QemuPath = filepath.Join(t.TempDir(), "none")

	if got := append(suggestCPU(ns, "", ""), suggestMachine(ns, "", "")...); got != nil {
		t.Errorf("suggestions %q, want none", got)
	}
}

func TestNewKVMNoMAC(t *testing.T) {
	old := validMACPrefix
	validMACPrefix = nil
	t.Cleanup(func() { validMACPrefix = old })

	const want = "no usable MAC prefixes"

	c := NewVMConfig()
	c.Networks = NetConfigs{{}}
	if _, err := NewKVM("a", "test", c); err == nil || err.Error() != want {
		t.Errorf("new VM: error %v, want %q", err, want)
	}

	vm := &KvmVM{BaseVM: &BaseVM{}}
	if err := vm.AddNIC(NetConfig{}); err == nil || err.Error() != want || len(vm.Networks) != 0 {
		t.Errorf("new NIC: error %v, NICs %v, want %q and none", err, vm.Networks, want)
	}
}

type kvmTBadWriter struct{}

func (kvmTBadWriter) Write([]byte) (int, error) { return 0, errors.New("disk full") }

func TestKVMWriteConfigError(t *testing.T) {
	c := NewVMConfig()
	c.Networks = NetConfigs{{Alias: "1"}}
	vm := &KvmVM{BaseVM: &BaseVM{BaseConfig: c.BaseConfig}, KVMConfig: c.KVMConfig}

	if err := vm.WriteConfig(kvmTBadWriter{}); err == nil || err.Error() != "disk full" {
		t.Errorf("error %v, want the one of the writer", err)
	}
}

func TestProxyVNCNoSocket(t *testing.T) {
	vm := &KvmVM{BaseVM: &BaseVM{Name: "vm0", instancePath: t.TempDir()}}
	client, remote := net.Pipe()
	defer client.Close()

	polltest.Within(t, "the proxy to end", func() { vm.proxyVNC(&Namespace{}, "", remote) })
	client.SetReadDeadline(time.Now().Add(time.Second)) // an error for a closed pipe
	if _, err := client.Read(make([]byte, 1)); err != io.EOF {
		t.Errorf("client: %v, want a closed connection", err)
	}
}

func TestKVMQemuArgsOptions(t *testing.T) {
	for _, tt := range []struct {
		name   string
		change func(c *VMConfig)
		want   []string // sequences of arguments, joined with spaces
		not    string
	}{
		{"topology", func(c *VMConfig) { c.VCPUs, c.Cores, c.Threads, c.Sockets = 8, 2, 2, 2 },
			[]string{"-smp 8,cores=2,threads=2,sockets=2"}, ""},
		{"vga", func(c *VMConfig) { c.Vga = "qxl" }, []string{"-vga qxl"}, "-vga std"},
		{"no vga", func(c *VMConfig) { c.Vga = "" }, []string{"-vga std"}, ""},
		{"ehci", func(c *VMConfig) { c.UsbUseXHCI = false }, []string{"-device usb-ehci,id=ehci"}, "xhci"},
		{"tpm", func(c *VMConfig) { c.TpmSocketPath = "/run/tpm" },
			[]string{"-chardev socket,id=chrtpm,path=/run/tpm -tpmdev emulator,id=tpm0,chardev=chrtpm -device tpm-tis,tpmdev=tpm0"}, ""},
		{"cdrom", func(c *VMConfig) { c.CdromPath = "/a.iso" }, []string{"-drive file=/a.iso,media=cdrom -boot once=d"}, "-drive media=cdrom"},
		{"disk with no snapshot", func(c *VMConfig) { c.Snapshot, c.Disks = false, DiskConfigs{{Path: "/a", SnapshotPath: "/s"}} },
			[]string{"-drive file=/a,media=disk,if=ide,cache=writeback"}, "file=/s"},
		{"disk with a snapshot", func(c *VMConfig) { c.Snapshot, c.Disks = true, DiskConfigs{{Path: "/a", SnapshotPath: "/s"}} },
			[]string{"-drive file=/s,media=disk,if=ide,cache=unsafe"}, "file=/a"},
		{"ahci disks between other disks", func(c *VMConfig) {
			c.Disks = DiskConfigs{{Path: "/a", Interface: "ide"}, {Path: "/b", Interface: "ahci"}, {Path: "/c", Interface: "virtio"}, {Path: "/d", Interface: "ahci", Cache: "none"}}
		}, []string{"-drive file=/a,media=disk,if=ide,cache=unsafe " +
			"-device ahci,id=ahci -device ide-hd,drive=ahci-drive-0,bus=ahci.0 -drive id=ahci-drive-0,file=/b,media=disk,if=none,cache=unsafe " +
			"-drive file=/c,media=disk,if=virtio,cache=unsafe " +
			"-device ide-hd,drive=ahci-drive-1,bus=ahci.1 -drive id=ahci-drive-1,file=/d,media=disk,if=none,cache=none"}, ""},
		{"kernel arguments with spaces and quotes", func(c *VMConfig) { c.Append = []string{"root=/dev/sda ro", `x="1 2"`, "y"} },
			[]string{`-append root=/dev/sda ro x="1 2" y -device`}, ""},
		{"nics", func(c *VMConfig) {
			c.Networks = NetConfigs{{Tap: "t0", Driver: "e1000", MAC: "00:00:00:00:00:0a"}, {Tap: "t1", Driver: "virtio-net-pci", MAC: "00:00:00:00:00:0b"}}
		}, []string{"-netdev tap,id=t0,script=no,ifname=t0 -device driver=e1000,netdev=t0,mac=00:00:00:00:00:0a,bus=pci.1,addr=0x1 " +
			"-netdev tap,id=t1,script=no,ifname=t1 -device driver=virtio-net-pci,netdev=t1,mac=00:00:00:00:00:0b,bus=pci.1,addr=0x2"}, ""},
		{"copy and paste", func(c *VMConfig) { c.Backchannel, c.BidirectionalCopyPaste = false, true },
			[]string{"-device virtio-serial-pci,id=virtio-serial0,bus=pci.1,addr=0x1 -chardev qemu-vdagent,id=vdagent,clipboard=on -device virtserialport,bus=virtio-serial0.0,chardev=vdagent,name=com.redhat.spice.0"}, ""},
		{"named ports", func(c *VMConfig) { c.VirtioPorts = "cc,b" },
			[]string{"virtserialport,bus=virtio-serial1.0,chardev=charvserial0,id=charvserial0,name=cc",
				"socket,id=charvserial1,path=/vm/3/virtio-serial1,server=on,wait=off -device virtserialport,bus=virtio-serial1.0,chardev=charvserial1,id=charvserial1,name=b"}, ""},
		{"number of ports", func(c *VMConfig) { c.VirtioPorts = "2" },
			[]string{"virtserialport,bus=virtio-serial1.0,chardev=charvserial0,id=charvserial0,name=virtio-serial0",
				"virtserialport,bus=virtio-serial1.0,chardev=charvserial1,id=charvserial1,name=virtio-serial1"}, "name=virtio-serial2"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := NewVMConfig()
			tt.change(&c)

			args := " " + strings.Join(c.qemuArgs(3, "/vm/3"), " ") + " "
			for _, want := range tt.want {
				if !strings.Contains(args, " "+want+" ") {
					t.Errorf("no %q in %q", want, args)
				}
			}
			if tt.not != "" && strings.Contains(args, tt.not) {
				t.Errorf("%q in %q", tt.not, args)
			}
		})
	}
}

// Bug: each launch joined and split the arguments of QEMU, also with no override,
// so an argument lost its double quotes and repeated spaces, or the rest was lost.
func TestApplyQemuOverrides(t *testing.T) {
	in := []string{"-vnc", "unix:/vm/3/vnc", "-append", `x="1  2" y`, "-device", `{"driver":"a"}`, "", "-fw", `one"`}

	for _, tt := range []struct {
		name      string
		overrides QemuOverrides
		args      []string
		want      []string
	}{
		{"none", nil, in, in},
		{"no match", QemuOverrides{{"-foo", "-bar"}}, in, in},
		{"phenix", QemuOverrides{{"-vnc unix:", "-vnc lossy=on,vnc=unix:"}}, in, append([]string{"-vnc", "lossy=on,vnc=unix:/vm/3/vnc"}, in[2:]...)},
		{"in an argument with quotes", QemuOverrides{{" y", "  z y"}}, in[2:4], []string{"-append", `x="1  2"  z y`}},
		{"match of a quote in an argument", QemuOverrides{{`"driver":"a"`, "b"}}, in[2:6], []string{"-append", `x="1  2" y`, "-device", "{b}"}},
		{"match of the quotes around an argument", QemuOverrides{{`-append "a b"`, "-append c"}}, []string{"-append", "a b"}, []string{"-append", "c"}},
		{"more arguments", QemuOverrides{{"-S", `-S  -append "a  b" id="c d",e ""`}}, []string{"-S", "x"}, []string{"-S", "-append", "a  b", "id=c d,e", "", "x"}},
		{"fewer arguments", QemuOverrides{{"-net none ", ""}}, []string{"-net", "none", "-S"}, []string{"-S"}},
		{"override of a replacement", QemuOverrides{{"a", "b b"}, {"b b", "c"}}, []string{"a"}, []string{"c"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := VMConfig{KVMConfig: KVMConfig{QemuOverride: tt.overrides}}.applyQemuOverrides(tt.args)
			if err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(tt.want, got); diff != "" {
				t.Errorf("arguments (-want +got):\n%s", diff)
			}
		})
	}

	t.Run("other arguments", func(t *testing.T) {
		rapid.Check(t, func(t *rapid.T) {
			words := rapid.SliceOfN(rapid.StringMatching(`[a" \t]*`), 0, 3)
			first, last := words.Draw(t, "first"), words.Draw(t, "last")

			vm := VMConfig{KVMConfig: KVMConfig{QemuOverride: QemuOverrides{{"-x", `-y "z  z"`}}}}
			got, err := vm.applyQemuOverrides(slices.Concat(first, []string{"-x"}, last))
			if err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(slices.Concat(first, []string{"-y", "z  z"}, last), got); diff != "" {
				t.Fatalf("arguments (-want +got):\n%s", diff)
			}
		})
	})
}

// Each PCI device has a slot of its own on a bridge that comes before it, and
// each virtio port is on a device that comes before it and has at most 30 ports.
func TestKVMQemuArgsSlots(t *testing.T) {
	slot := regexp.MustCompile(`bus=(pci\.\d+),addr=0x([0-9a-f]+)$`)

	rapid.Check(t, func(r *rapid.T) {
		c := NewVMConfig()
		nics := rapid.IntRange(0, 70).Draw(r, "nics")
		ports := rapid.IntRange(0, 70).Draw(r, "ports")
		c.Backchannel = rapid.Bool().Draw(r, "backchannel")
		c.BidirectionalCopyPaste = rapid.Bool().Draw(r, "paste")
		c.VirtioPorts = strconv.Itoa(ports)
		for i := range nics {
			c.Networks = append(c.Networks, NetConfig{Tap: fmt.Sprintf("t%v", i), Driver: "e1000"})
		}

		var (
			bridges = map[string]bool{}
			slots   = map[string]bool{}
			serials = map[string]int{} // the ports of each virtio-serial device
			names   = map[string]bool{}

			gotNICs, gotPorts int
		)
		for _, arg := range c.qemuArgs(1, "/vm/1") {
			if m := slot.FindStringSubmatch(arg); m != nil {
				addr, err := strconv.ParseInt(m[2], 16, 64)
				if err != nil || addr < 1 || addr > 31 || !bridges[m[1]] || slots[m[0]] {
					r.Fatalf("bad slot in %q", arg)
				}
				slots[m[0]] = true
			}

			driver, rest, _ := strings.Cut(arg, ",")
			first, _, _ := strings.Cut(rest, ",")
			switch driver {
			case "pci-bridge":
				bridges[strings.TrimPrefix(first, "id=")] = true
			case "driver=e1000":
				gotNICs++
			case "virtio-serial-pci":
				serials[strings.TrimPrefix(first, "id=")] = 0
			case "virtserialport":
				bus := strings.TrimSuffix(strings.TrimPrefix(first, "bus="), ".0")
				if n, ok := serials[bus]; !ok || n == 30 {
					r.Fatalf("%v ports on its device (known: %v) before %q", n, ok, arg)
				}
				if names[rest] {
					r.Fatalf("two times %q", arg)
				}
				serials[bus]++
				names[rest] = true
				gotPorts++
			}
		}

		for _, on := range []bool{c.Backchannel, c.BidirectionalCopyPaste} {
			if on {
				ports++
			}
		}
		if gotNICs != nics || gotPorts != ports {
			r.Fatalf("%v NICs and %v ports, want %v and %v", gotNICs, gotPorts, nics, ports)
		}
	})
}
