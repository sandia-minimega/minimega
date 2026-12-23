// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"fmt"
	"strings"
	"testing"
)

// diskTInfo is the output of qemu-img info for one image.
func diskTInfo(path, format string) string {
	return fmt.Sprintf(`{"filename":%q,"format":%q,"virtual-size":1048576,"actual-size":2048,"backing-filename":"b.qcow2"}`, path, format)
}

// TestDiskCommandArgs checks the qemu-img call that makes or changes an image.
func TestDiskCommandArgs(t *testing.T) {
	for _, tc := range []struct {
		name, cmd string
		abs       bool   // the value of -abssnapshot
		format    string // the format of base, raw if empty
		want      string
	}{
		{name: "create qcow2", cmd: "disk create qcow2 a.qcow2 1G", want: "create -f qcow2 -- FILES/a.qcow2 1G"},
		{name: "create raw", cmd: "disk create raw /x/../y/a 5M", want: "create -f raw -- /y/a 5M"},
		// disk create gave the size --help to qemu-img as an option and reported success
		{name: "create with an option as size", cmd: "disk create qcow2 a.qcow2 --help", want: "create -f qcow2 -- FILES/a.qcow2 --help"},

		{name: "commit", cmd: "disk commit a", want: "commit -d FILES/a"},
		{name: "resize", cmd: "disk resize a -1M", want: "resize --shrink FILES/a -1M"},

		{name: "rebase", cmd: "disk rebase s/a base", want: "rebase -b ../base -F raw FILES/s/a"},
		{name: "rebase absolute image", cmd: "disk rebase DIR/base/a base", want: "rebase -b files/base -F raw DIR/base/a"},
		{name: "rebase absolute backing", cmd: "disk rebase s/a base", abs: true, want: "rebase -b FILES/base -F raw FILES/s/a"},
		{name: "rebase outside the files folder", cmd: "disk rebase a DIR/out/base", want: "rebase -b ../../out/base -F raw FILES/a"},
		{name: "rebase on qcow2", cmd: "disk rebase a base", format: "qcow2", want: "rebase -b base -F qcow2 FILES/a"},
		{name: "rebase without base", cmd: "disk rebase a", want: "rebase -b  FILES/a"},
		{name: "set-backing", cmd: "disk set-backing a base", want: "rebase -b base -F raw -u FILES/a"},

		{name: "snapshot", cmd: "disk snapshot base s/new", want: "create -f qcow2 -b ../base -F raw FILES/s/new"},
		{name: "snapshot of qcow2", cmd: "disk snapshot base new", format: "qcow2", want: "create -f qcow2 -b base -F qcow2 FILES/new"},
		{name: "snapshot absolute destination", cmd: "disk snapshot base DIR/new", want: "create -f qcow2 -b base/files/base -F raw DIR/new"},
		{name: "snapshot absolute backing", cmd: "disk snapshot base new", abs: true, want: "create -f qcow2 -b FILES/base -F raw FILES/new"},
		{name: "snapshot outside the files folder", cmd: "disk snapshot DIR/out/base new", want: "create -f qcow2 -b ../../out/base -F raw FILES/new"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := diskTNew(t)
			*f_absSnapshot = tc.abs
			if tc.format == "" {
				tc.format = "raw"
			}
			h.write(t, "out/base", "")
			h.write(t, "info.json", diskTInfo(h.write(t, "base/files/base", ""), tc.format))

			runCmdOK(t, h.ns, strings.ReplaceAll(tc.cmd, "DIR", h.dir))

			calls := h.calls(t)
			if len(calls) == 0 {
				t.Fatal("no call of qemu-img")
			}
			got := calls[len(calls)-1]
			want := "qemu-img " + strings.ReplaceAll(tc.want, "FILES", "DIR/base/files")
			if got != want {
				t.Errorf("got  %s\nwant %s", got, want)
			}
		})
	}
}
