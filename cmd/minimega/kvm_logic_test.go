// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"strings"
	"testing"

	"github.com/sandia-minimega/minimega/v2/internal/iomeshage"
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
