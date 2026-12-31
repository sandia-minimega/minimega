// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bytes"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

func TestDiskConfigForms(t *testing.T) {
	old := *f_iomBase
	*f_iomBase = "/files"
	t.Cleanup(func() { *f_iomBase = old })

	var all DiskConfigs
	for i, iface := range []string{"", "ahci", "ide", "scsi", "sd", "mtd", "floppy", "pflash", "virtio"} {
		for j, cache := range []string{"", "none", "writeback", "unsafe", "directsync", "writethrough"} {
			spec := fmt.Sprintf("d%d-%d", i, j)
			want := DiskConfig{Path: "/files/" + spec, Interface: iface, Cache: cache}
			for _, s := range []string{iface, cache} {
				if s != "" {
					spec += "," + s
				}
			}

			got, err := ParseDiskConfig(spec, false)
			if err != nil {
				t.Errorf("%q: %v", spec, err)
				continue
			}
			if d := cmp.Diff(want, *got); d != "" {
				t.Errorf("%q (-want +got):\n%s", spec, d)
			}
			if s := got.String(); s != "/files/"+spec {
				t.Errorf("%q: String() = %q", spec, s)
			}

			all = append(all, *got)
		}
	}

	// a saved configuration keeps the list
	var saved bytes.Buffer
	if err := all.WriteConfig(&saved); err != nil {
		t.Fatal(err)
	}
	var config KVMConfig
	if err := config.ReadFieldConfig(&saved, "disks", "", nil); err != nil {
		t.Fatal(err)
	}
	if d := cmp.Diff(all, DiskConfigs(config.Disks)); d != "" {
		t.Errorf("saved disks (-want +got):\n%s", d)
	}

	t.Setenv("DISKT_EMPTY", "")
	for _, s := range []string{
		"",
		",virtio",
		",none",
		",ide,none",
		"$DISKT_EMPTY,virtio",
		"a,bad",
		"a,VIRTIO",
		"a,",
		"a,none,ide",
		"a,ide,bad",
		"a,bad,none",
		"a,,none",
		"a,ide,",
		"a,ide,none,x",
	} {
		c, err := ParseDiskConfig(s, false)
		if err == nil || err.Error() != "malformed diskspec" {
			t.Errorf("%q: got %v, %v; want malformed diskspec", s, c, err)
		}
	}
}

// TestDiskConfigPreprocessPathOnly checks that the preprocessor gets the path
// and not the options.
func TestDiskConfigPreprocessPathOnly(t *testing.T) {
	old := *f_iomBase
	*f_iomBase = t.TempDir()
	t.Cleanup(func() { *f_iomBase = old })
	useEmptyMesh(t)
	t.Setenv("DISKT", "/env/d,ide")

	for _, tc := range []struct {
		spec string
		want DiskConfig
	}{
		{"file:nope.qcow2,virtio,none", DiskConfig{Path: *f_iomBase + "/nope.qcow2", Interface: "virtio", Cache: "none"}},
		{"$DISKT,none", DiskConfig{Path: "/env/d,ide", Cache: "none"}},
	} {
		got, err := ParseDiskConfig(tc.spec, false)
		if err != nil {
			t.Errorf("%q: %v", tc.spec, err)
			continue
		}
		if d := cmp.Diff(tc.want, *got); d != "" {
			t.Errorf("%q (-want +got):\n%s", tc.spec, d)
		}
	}

	if c, err := ParseDiskConfig("http://127.0.0.1:1/x.qcow2,virtio", false); err == nil || c != nil {
		t.Errorf("failed download: got %v, %v; want an error and no configuration", c, err)
	}
}

func TestEmptyConfigsWriteNothing(t *testing.T) {
	for _, c := range []interface{ WriteConfig(io.Writer) error }{DiskConfigs{}, NetConfigs{}, BondConfigs{}} {
		var b bytes.Buffer
		if err := c.WriteConfig(&b); err != nil || b.Len() != 0 {
			t.Errorf("%T: wrote %q, %v; want nothing", c, b.String(), err)
		}
	}
}

func FuzzParseDiskConfig(f *testing.F) {
	for _, s := range []string{"a.qcow2", "/a/../b,virtio", "a,none", "a,ide,unsafe", "", ",", "a,b", "a,none,ide", " a b ,sd"} {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, s string) {
		if strings.ContainsAny(s, ":$") {
			t.Skip("the preprocessor can start a program or a download")
		}

		c, err := ParseDiskConfig(s, false)
		if err != nil {
			return
		}

		again, err := ParseDiskConfig(c.String(), false)
		if err != nil {
			t.Fatalf("%q -> %q: %v", s, c, err)
		}
		if d := cmp.Diff(c, again); d != "" {
			t.Fatalf("%q -> %q (-first +second):\n%s", s, c, d)
		}
	})
}
