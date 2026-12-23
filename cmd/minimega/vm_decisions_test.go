// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

// cfTSnapshots gives vm the folder of its ID, and disks with a snapshot there.
func cfTSnapshots(t *testing.T, vm *KvmVM, disks ...DiskConfig) {
	t.Helper()

	vm.instancePath = filepath.Join(*f_base, strconv.Itoa(vm.ID))
	if err := os.MkdirAll(vm.instancePath, 0o700); err != nil {
		t.Fatal(err)
	}
	vm.Snapshot, vm.Disks = true, slices.Clone(disks)
	for i := range vm.Disks {
		vm.Disks[i].SnapshotPath = vm.diskSnapshotPath(i)
	}
}

// Bug: "vm save" of a VM with "snapshot false" copied no disk and succeeded, and
// the folder of the VM 10 counted as the folder of the VM 1.
func TestSaveDisks(t *testing.T) {
	// {base} is the base folder
	for _, tc := range []struct {
		name     string
		snapshot bool
		disks    DiskConfigs
		devices  []string // files, from query-block
		err      string
		copies   []string // devices
	}{
		{"snapshot false", false, DiskConfigs{{Path: "/x/a.qcow2"}}, []string{"/x/a.qcow2"},
			"disk /x/a.qcow2 of VM vm1 is not a snapshot, so vm save cannot copy it", nil},
		{"snapshot false after a launch with a snapshot", false, DiskConfigs{{Path: "/x/a.qcow2", SnapshotPath: "{base}/1/disk-0.qcow2"}},
			[]string{"/x/a.qcow2"}, "disk /x/a.qcow2 of VM vm1 is not a snapshot, so vm save cannot copy it", nil},
		{"no snapshot file", true, DiskConfigs{{Path: "/x/a.qcow2"}}, []string{"/x/a.qcow2"},
			"disk /x/a.qcow2 of VM vm1 is not a snapshot, so vm save cannot copy it", nil},
		{"folder of VM 10", false, DiskConfigs{{Path: "{base}/10/a.qcow2"}}, []string{"{base}/10/a.qcow2"},
			"disk {base}/10/a.qcow2 of VM vm1 is not a snapshot, so vm save cannot copy it", nil},
		{"path that leaves the folder", false, DiskConfigs{{Path: "{base}/1/../2/a.qcow2"}}, []string{"{base}/1/../2/a.qcow2"},
			"disk {base}/1/../2/a.qcow2 of VM vm1 is not a snapshot, so vm save cannot copy it", nil},
		{"one disk outside", true, DiskConfigs{{Path: "/x/a.qcow2", SnapshotPath: "{base}/1/disk-0.qcow2"}, {Path: "/x/b.qcow2"}},
			[]string{"{base}/1/disk-0.qcow2", "/x/b.qcow2"}, "disk /x/b.qcow2 of VM vm1 is not a snapshot, so vm save cannot copy it", nil},
		{"no device", true, DiskConfigs{{Path: "/x/a.qcow2", SnapshotPath: "{base}/1/disk-0.qcow2"}, {Path: "/x/b.qcow2", SnapshotPath: "{base}/1/disk-1.qcow2"}},
			[]string{"{base}/1/disk-0.qcow2", ""}, "disk {base}/1/disk-1.qcow2 of VM vm1 is not a device of QEMU, so vm save cannot copy it", nil},
		// the first and the last device are a CD-ROM and a hotplugged drive
		{"snapshots", true, DiskConfigs{{Path: "/x/a.qcow2", SnapshotPath: "{base}/1/disk-0.qcow2"}, {Path: "/x/b.qcow2", SnapshotPath: "{base}/1/disk-1.qcow2"}},
			[]string{"/x/cd.iso", "{base}/1/disk-0.qcow2", "{base}//1/disk-1.qcow2", "{base}/1/hot.qcow2"}, "", []string{"drive1", "drive2"}},
		{"disk in the folder", false, DiskConfigs{{Path: "{base}//1/a.qcow2"}}, []string{"{base}/1/a.qcow2"}, "", []string{"drive0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ns := nsTNew(t, "disks")
			path := func(s string) string { return strings.Replace(s, "{base}", *f_base, 1) }

			vm, rec := nsTKVM(t, ns, 1, "vm1", VM_RUNNING, func(cmd map[string]interface{}) interface{} {
				switch cmd["execute"] {
				case "query-block":
					var devs []interface{}
					for i, file := range tc.devices {
						dev := map[string]interface{}{"device": "drive" + strconv.Itoa(i)}
						if file != "" {
							dev["inserted"] = map[string]interface{}{"file": path(file)}
						}
						devs = append(devs, dev)
					}
					return ret(devs)
				case "query-block-jobs":
					return ret([]interface{}{})
				}
				return ret(map[string]interface{}{})
			})
			cfTSnapshots(t, vm, tc.disks...)
			vm.Snapshot = tc.snapshot
			for i, d := range tc.disks {
				vm.Disks[i].Path, vm.Disks[i].SnapshotPath = path(d.Path), path(d.SnapshotPath)
			}

			if got := runCmd(t, ns, "vm save vm1")[0].Error; got != path(tc.err) {
				t.Errorf("error %q, want %q", got, path(tc.err))
			}

			var copies []string
			for i, c := range rec.executed("drive-backup") {
				args := c["arguments"].(map[string]interface{})
				copies = append(copies, args["device"].(string))
				want := filepath.Join(*f_iomBase, "saved", "vm1.hdd")
				if i > 0 {
					want += "." + strconv.Itoa(i)
				}
				if args["target"] != want {
					t.Errorf("copy %d goes to %v, want %v", i, args["target"], want)
				}
			}
			if d := cmp.Diff(tc.copies, copies); d != "" {
				t.Errorf("copied devices (-want +got):\n%s", d)
			}
			if saved := len(rec.executed("migrate")) == 1; saved != (tc.err == "") {
				t.Errorf("saved the state: %v, want %v", saved, tc.err == "")
			}
		})
	}
}
