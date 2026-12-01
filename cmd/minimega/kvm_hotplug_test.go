// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"reflect"
	"strings"
	"testing"
)

// newTestHotplugKVM returns a KvmVM whose HMP commands give the reply in fail
// for the first matching command prefix, and an empty reply otherwise.
func newTestHotplugKVM(t *testing.T, fail map[string]string) (*KvmVM, *qmpRecorder) {
	t.Helper()

	return newTestKVM(t, hmpHandler(func(line string) string {
		for prefix, out := range fail {
			if strings.HasPrefix(line, prefix) {
				return out
			}
		}
		return ""
	}))
}

func TestKvmHotplugRemove(t *testing.T) {
	tests := []struct {
		name    string
		fail    map[string]string
		err     string
		cmds    []string
		hotplug map[int]vmHotplug
	}{
		{
			name: "drive removed with device",
			fail: map[string]string{"drive_del ": "Device 'hotplug0' not found\r\n"},
			cmds: []string{"device_del hotplug0", "drive_del hotplug0"},
		},
		{
			name: "drive removed with device 11.1",
			fail: map[string]string{"drive_del ": "Error: Device 'hotplug0' not found\r\n"},
			cmds: []string{"device_del hotplug0", "drive_del hotplug0"},
		},
		{
			name: "drive_del ok",
			cmds: []string{"device_del hotplug0", "drive_del hotplug0"},
		},
		{
			name: "device removed before",
			fail: map[string]string{"device_del ": "Error: Device 'hotplug0' not found\r\n"},
			cmds: []string{"device_del hotplug0", "drive_del hotplug0"},
		},
		{
			name: "device and drive removed before",
			fail: map[string]string{
				"device_del ": "Error: Device 'hotplug0' not found\r\n",
				"drive_del ":  "Device 'hotplug0' not found\r\n",
			},
			cmds: []string{"device_del hotplug0", "drive_del hotplug0"},
		},
		{
			name:    "device_del fails",
			fail:    map[string]string{"device_del ": "Error: Bus 'usb-bus.0' does not support hotplugging\r\n"},
			err:     "hotplug0: device_del: Error: Bus 'usb-bus.0' does not support hotplugging",
			cmds:    []string{"device_del hotplug0"},
			hotplug: map[int]vmHotplug{0: {"/tmp/a.img", "1.1"}},
		},
		{
			name:    "drive_del fails",
			fail:    map[string]string{"drive_del ": "Node 'hotplug0' is busy: block device is in use by block job: mirror\r\n"},
			err:     "hotplug0: drive_del: Node 'hotplug0' is busy: block device is in use by block job: mirror",
			cmds:    []string{"device_del hotplug0", "drive_del hotplug0"},
			hotplug: map[int]vmHotplug{0: {"/tmp/a.img", "1.1"}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			vm, f := newTestHotplugKVM(t, tt.fail)
			vm.hotplug[0] = vmHotplug{"/tmp/a.img", "1.1"}

			err := vm.HotplugRemove(0)

			got := ""
			if err != nil {
				got = err.Error()
			}
			if got != tt.err {
				t.Errorf("got error %q, want %q", got, tt.err)
			}

			if cmds := hmpLines(f); !reflect.DeepEqual(cmds, tt.cmds) {
				t.Errorf("got commands %q, want %q", cmds, tt.cmds)
			}

			want := tt.hotplug
			if want == nil {
				want = map[int]vmHotplug{}
			}
			if !reflect.DeepEqual(vm.HotplugInfo(), want) {
				t.Errorf("got hotplug %v, want %v", vm.HotplugInfo(), want)
			}
		})
	}
}

// After a failed drive_del, a second remove must try drive_del again.
func TestKvmHotplugRemoveRetriesDriveDel(t *testing.T) {
	var deviceDels, driveDels int
	vm, f := newTestKVM(t, hmpHandler(func(line string) string {
		switch {
		case strings.HasPrefix(line, "device_del "):
			deviceDels++
			if deviceDels > 1 {
				return "Error: Device 'hotplug0' not found\r\n"
			}
		case strings.HasPrefix(line, "drive_del "):
			driveDels++
			if driveDels == 1 {
				return "Node 'hotplug0' is busy: block device is in use by block job: mirror\r\n"
			}
		}
		return ""
	}))
	vm.hotplug[0] = vmHotplug{"/tmp/a.img", "1.1"}

	if err := vm.HotplugRemove(0); err == nil {
		t.Fatal("first HotplugRemove reported success when drive_del failed")
	}
	if err := vm.HotplugRemove(0); err != nil {
		t.Fatalf("second HotplugRemove: %v", err)
	}

	want := []string{"device_del hotplug0", "drive_del hotplug0", "device_del hotplug0", "drive_del hotplug0"}
	if cmds := hmpLines(f); !reflect.DeepEqual(cmds, want) {
		t.Errorf("got commands %q, want %q", cmds, want)
	}
	if got := vm.HotplugInfo(); len(got) != 0 {
		t.Errorf("got hotplug %v, want none", got)
	}
}

// A failed entry must not stop the removal of the other entries.
func TestKvmHotplugRemoveAllTriesEach(t *testing.T) {
	vm, f := newTestHotplugKVM(t, map[string]string{
		"device_del hotplug0": "Error: Bus 'usb-bus.0' does not support hotplugging\r\n",
		"device_del hotplug1": "Error: Bus 'usb-bus.1' does not support hotplugging\r\n",
	})
	for i := 0; i < 3; i++ {
		vm.hotplug[i] = vmHotplug{"/tmp/a.img", "1.1"}
	}

	err := vm.HotplugRemoveAll()
	if err == nil {
		t.Fatal("HotplugRemoveAll reported success when device_del failed")
	}
	wantErr := "hotplug0: device_del: Error: Bus 'usb-bus.0' does not support hotplugging\n" +
		"hotplug1: device_del: Error: Bus 'usb-bus.1' does not support hotplugging"
	if err.Error() != wantErr {
		t.Errorf("got error %q, want %q", err, wantErr)
	}

	cmds := hmpLines(f)
	want := []string{"device_del hotplug0", "device_del hotplug1", "device_del hotplug2", "drive_del hotplug2"}
	if !reflect.DeepEqual(cmds, want) {
		t.Errorf("got commands %q, want %q", cmds, want)
	}

	wantHotplug := map[int]vmHotplug{0: {"/tmp/a.img", "1.1"}, 1: {"/tmp/a.img", "1.1"}}
	if got := vm.HotplugInfo(); !reflect.DeepEqual(got, wantHotplug) {
		t.Errorf("got hotplug %v, want %v", got, wantHotplug)
	}
}
