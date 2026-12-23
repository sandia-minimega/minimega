// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/sandia-minimega/minimega/v2/internal/iomeshage"
	"github.com/sandia-minimega/minimega/v2/internal/qmp"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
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
						"device": "ide0-hd0", "inserted": map[string]interface{}{"file": *f_base + "/9/disk-0.qcow2"}}})
				}
				return ret(map[string]interface{}{})
			})
			vm.ID, vm.Disks = 9, DiskConfigs{{}}

			if err := vm.Save("/out/vm.qcow2"); err == nil {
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
			disks: []string{"/a", "/b", "/a"}, log: "disk /a is in the configuration more than one time", logs: 1},
		{name: "same disk three times", field: "disks", config: "vm config disks /a /a /a\n",
			disks: []string{"/a", "/a", "/a"}, log: "disk /a is in the configuration more than one time", logs: 2},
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
			if err := vm.qmpAddNIC(NetConfig{Tap: "t0", Driver: "e1000"}); err == nil || !strings.HasPrefix(err.Error(), "no ") {
				t.Errorf("error %v, want the reply to the add", err)
			}
			if d := cmp.Diff(tt.want, kvmTVerbs(rec)); d != "" {
				t.Errorf("commands (-want +got):\n%s", d)
			}
		})
	}

	if err := (&KvmVM{}).qmpAddNIC(NetConfig{}); !errors.Is(err, qmp.ERR_READY) {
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
