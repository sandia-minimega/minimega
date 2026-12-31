// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"fmt"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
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

func TestDiskSnapshotNoDestination(t *testing.T) {
	h := diskTNew(t)
	h.write(t, "info.json", diskTInfo(h.write(t, "base/files/base", ""), "raw"))

	dst := runCmdOK(t, h.ns, "disk snapshot base")[0].Response
	if !strings.HasPrefix(dst, h.files+"/snapshot") {
		t.Errorf("destination = %q, want a file in %s", dst, h.files)
	}

	calls := h.calls(t)
	want := "qemu-img create -f qcow2 -b base -F raw " + strings.ReplaceAll(dst, h.dir, "DIR")
	if got := calls[len(calls)-1]; got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

func TestDiskCommandErrors(t *testing.T) {
	for _, tc := range []struct {
		cmd  string
		fail string // the subcommand of qemu-img that fails
		want string
	}{
		{"disk create raw a 1G", "create", ""},
		{"disk commit a", "commit", "[image FILES/a] boom: exit status 1"},
		{"disk resize a 1G", "resize", "[image FILES/a] boom: exit status 1"},
		{"disk rebase a", "rebase", "[image FILES/a] boom: exit status 1"},
		{"disk rebase a base", "rebase", "[image FILES/a] boom: exit status 1"},
		{"disk rebase a base", "info", "[image FILES/a] error getting info for backing file: [image FILES/base] boom"},
		{"disk snapshot base new", "create", "[image FILES/base] boom: exit status 1"},
		{"disk snapshot base new", "info", "[image FILES/base] error getting info: [image FILES/base] boom"},
		{"disk info base", "info", "[image FILES/base] boom: exit status 1"},
		{"disk info base recursive", "info", "[image FILES/base] boom: exit status 1"},
	} {
		t.Run(tc.cmd+" "+tc.fail, func(t *testing.T) {
			h := diskTNew(t)
			h.write(t, "info.json", diskTInfo(h.write(t, "base/files/base", ""), "raw"))
			h.write(t, "fail-"+tc.fail, "boom")

			got := strings.ReplaceAll(runCmdErr(t, h.ns, tc.cmd), h.files, "FILES")
			if !strings.Contains(got, tc.want) {
				t.Errorf("error = %q, want it to contain %q", got, tc.want)
			}
		})
	}

	// there is no relative path from an absolute folder to a relative one
	for _, cmd := range []string{"disk snapshot base DIR/new", "disk rebase DIR/a base"} {
		t.Run(cmd, func(t *testing.T) {
			h := diskTNew(t)
			h.write(t, "info.json", diskTInfo(h.write(t, "base/files/base", ""), "raw"))
			t.Chdir(*f_base)
			*f_iomBase = "files"

			got := runCmdErr(t, h.ns, strings.ReplaceAll(cmd, "DIR", h.dir))
			if want := "relative to dst"; !strings.Contains(got, "[image files/base]") || !strings.Contains(got, want) {
				t.Errorf("error = %q, want the image files/base and %q", got, want)
			}
		})
	}

	t.Run("snapshot without a files folder", func(t *testing.T) {
		h := diskTNew(t)
		*f_iomBase = h.dir + "/none"

		runCmdErr(t, h.ns, "disk snapshot base")
		if calls := h.calls(t); calls != nil {
			t.Errorf("calls = %q, want none", calls)
		}
	})
}

func TestDiskInfoRows(t *testing.T) {
	// a qemu-img that fails only for the chain
	const failChain = `#!/bin/sh
case "$*" in *--backing-chain*) printf "%%s" "%s"; exit 1;; esac
cat '%s/info.json'
`
	const gone = "Could not open '/gone'"
	top, base := diskTInfo("FILES/top", "qcow2"), diskTInfo("FILES/base", "raw")
	topRow := []string{"FILES/top", "qcow2", "1.0 MiB", "2.0 KiB", "b.qcow2", "false"}
	baseRow := []string{"FILES/base", "raw", "1.0 MiB", "2.0 KiB", "b.qcow2", "false"}

	for _, tc := range []struct {
		name, cmd string
		info      string // output of qemu-img info
		chainErr  string // the error of qemu-img for the chain
		want      [][]string
		wantErr   string
	}{
		{name: "one image", cmd: "disk info top", info: top, want: [][]string{topRow}},
		{name: "chain", cmd: "disk info top recursive", info: "[" + top + "," + base + "]", want: [][]string{topRow, baseRow}},
		{name: "backing image gone", cmd: "disk info top recursive", info: top, chainErr: gone, want: [][]string{topRow}},

		{name: "other error in a chain", cmd: "disk info top recursive", info: top, chainErr: "boom", wantErr: "FILES/top] boom: exit status 1"},
		{name: "backing image gone and bad JSON", cmd: "disk info top recursive", info: "{", chainErr: gone, wantErr: "FILES/top] unexpected end of JSON input"},
		{name: "bad JSON", cmd: "disk info top", info: "{", wantErr: "FILES/top] unexpected end of JSON input"},
		{name: "bad JSON in a chain", cmd: "disk info top recursive", info: "[", wantErr: "FILES/top] unexpected end of JSON input"},
		{name: "missing key", cmd: "disk info top", info: `{"filename":"x"}`, wantErr: "FILES/top] missing key 'format'"},
		{name: "missing key in a chain", cmd: "disk info top recursive", info: `[{"filename":"x"}]`, wantErr: "FILES/top] missing key 'format'"},
		{name: "missing file", cmd: "disk info none", info: top, wantErr: "could not check if image in use"},
		{name: "missing file in a chain", cmd: "disk info top recursive", info: "[" + diskTInfo("FILES/none", "raw") + "]", wantErr: "could not check if image in use"},
		// the error was "<nil>"
		{name: "empty chain", cmd: "disk info top recursive", info: "[]", wantErr: "FILES/top] no image in the output of qemu-img"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := diskTNew(t)
			h.write(t, "base/files/top", "")
			h.write(t, "base/files/base", "")
			h.write(t, "info.json", strings.ReplaceAll(tc.info, "FILES", h.files))
			if tc.chainErr != "" {
				h.write(t, "bin/qemu-img", fmt.Sprintf(failChain, tc.chainErr, h.dir))
			}

			if tc.wantErr != "" {
				got := strings.ReplaceAll(runCmdErr(t, h.ns, tc.cmd), h.files, "FILES")
				if !strings.Contains(got, tc.wantErr) {
					t.Errorf("error = %q, want it to contain %q", got, tc.wantErr)
				}
				return
			}

			rows := runCmdOK(t, h.ns, tc.cmd)[0].Tabular
			for _, row := range rows {
				row[0] = strings.ReplaceAll(row[0], h.files, "FILES")
			}
			if d := cmp.Diff(tc.want, rows); d != "" {
				t.Errorf("rows (-want +got):\n%s", d)
			}
		})
	}
}
