// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"fmt"
	"os"
	"strings"
	"syscall"
	"testing"

	"github.com/google/go-cmp/cmp"
	"golang.org/x/sys/unix"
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

			// only a snapshot with no destination gives a path
			if got := runCmdOK(t, h.ns, strings.ReplaceAll(tc.cmd, "DIR", h.dir))[0].Response; got != "" {
				t.Errorf("response = %q, want none", got)
			}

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

// A failed snapshot gave the path of the file that it removed.
func TestDiskSnapshotNoDestinationFails(t *testing.T) {
	h := diskTNew(t)
	h.write(t, "info.json", diskTInfo(h.write(t, "base/files/base", ""), "raw"))
	h.write(t, "fail-create", "boom")

	resp := runCmd(t, h.ns, "disk snapshot base")[0]
	if !strings.Contains(resp.Error, "boom: exit status 1") || resp.Response != "" {
		t.Errorf("response = %q, error = %q; want no response and the error of qemu-img", resp.Response, resp.Error)
	}
	if d := cmp.Diff([]string{"base"}, h.list(t, "base/files")); d != "" {
		t.Errorf("files (-want +got):\n%s", d)
	}
}

// A failed snapshot does not remove a destination that the user gave.
func TestDiskSnapshotFailsKeepsDestination(t *testing.T) {
	h := diskTNew(t)
	h.write(t, "info.json", diskTInfo(h.write(t, "base/files/base", ""), "raw"))
	h.write(t, "base/files/existing", "")
	h.write(t, "fail-create", "boom")

	if got := runCmdErr(t, h.ns, "disk snapshot base existing"); !strings.Contains(got, "boom: exit status 1") {
		t.Errorf("error = %q, want the error of qemu-img", got)
	}
	if d := cmp.Diff([]string{"base", "existing"}, h.list(t, "base/files")); d != "" {
		t.Errorf("files (-want +got):\n%s", d)
	}
}

// disk set-backing with no backing file removed the reference and lost its data.
func TestDiskSetBackingNeedsBase(t *testing.T) {
	for _, cmd := range []string{"disk set-backing a", "disk set-backing a ", `disk set-backing a ""`} {
		t.Run(cmd, func(t *testing.T) {
			h := diskTNew(t)

			if got := runCmdErr(t, h.ns, cmd); !strings.Contains(got, "loses the data of its old backing file") {
				t.Errorf("error = %q, want the loss of the data", got)
			}
			if got := h.calls(t); len(got) != 0 {
				t.Errorf("calls = %q, want no call of qemu-img", got)
			}
		})
	}
}

func TestDiskCommandErrors(t *testing.T) {
	for _, tc := range []struct {
		cmd  string
		fail string // the subcommand of qemu-img that fails
		want string
	}{
		{"disk create raw a 1G", "create", "[image FILES/a] boom: exit status 1"},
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

		got := runCmdErr(t, h.ns, "disk snapshot base")
		if want := "could not create a dst image: open " + *f_iomBase + "/snapshot"; !strings.HasPrefix(got, want) || !strings.Contains(got, "no such file or directory") {
			t.Errorf("error = %q, want it to start with %q and to give the reason", got, want)
		}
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

		// the name of the base contains the name of the image
		{name: "backing image with a longer name gone", cmd: "disk info top recursive", info: top, chainErr: "Could not open 'FILES/top.base'", want: [][]string{topRow}},
		{name: "image does not open", cmd: "disk info top recursive", info: top, chainErr: "Could not open 'FILES/top'", wantErr: "Could not open 'FILES/top': exit status 1"},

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
				h.write(t, "bin/qemu-img", fmt.Sprintf(failChain, strings.ReplaceAll(tc.chainErr, "FILES", h.files), h.dir))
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

// inuse was true for a free image when any number in /proc/locks contained the
// inode of the image.
func TestDiskInfoInUseOtherLock(t *testing.T) {
	h := diskTNew(t)
	top := h.write(t, "base/files/top", "")
	h.write(t, "info.json", diskTInfo(top, "qcow2"))

	var stat syscall.Stat_t
	if err := syscall.Stat(top, &stat); err != nil {
		t.Fatal(err)
	}
	other, err := os.OpenFile(h.write(t, "other", ""), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()

	// the range of the lock starts at the inode of top
	lock := syscall.Flock_t{Type: syscall.F_WRLCK, Start: int64(stat.Ino), Len: 1}
	if err := syscall.FcntlFlock(other.Fd(), syscall.F_SETLK, &lock); err != nil {
		t.Fatal(err)
	}

	if got := runCmdOK(t, h.ns, "disk info top")[0].Tabular[0][5]; got != "false" {
		t.Errorf("inuse = %s, want false", got)
	}
}

func TestLockedInode(t *testing.T) {
	const locks = `1: POSIX  ADVISORY  WRITE 1234 08:02:5678 100 5678
2: OFDLCK ADVISORY  READ -1 103:0a:42 201 201
2: -> OFDLCK ADVISORY  WRITE -1 103:0a:42 201 201
3: FLOCK  ADVISORY  WRITE 77 00:2b:900 0 EOF
`
	for _, tc := range []struct {
		name         string
		major, minor uint32
		ino          uint64
		want         bool
	}{
		{"locked", 8, 2, 5678, true},
		{"locked, numbers in hex", 0x103, 0x0a, 42, true},
		{"other minor", 8, 3, 5678, false},
		{"other major", 9, 2, 5678, false},
		{"part of the inode", 8, 2, 567, false},
		{"range of a lock", 8, 2, 100, false},
		{"PID of a lock", 8, 2, 1234, false},
		{"major 0", 0, 0x2b, 900, true},
		// stat gives another device than the lock for a btrfs subvolume, and
		// for some files of an overlayfs
		{"major 0, other minor", 0, 0x30, 900, true},
		{"major 0 only in the lock", 8, 2, 900, true},
		{"major 0 only in stat", 0, 0x30, 5678, true},
		{"major 0, other inode", 0, 0x2b, 90, false},
	} {
		if got := lockedInode(locks, unix.Mkdev(tc.major, tc.minor), tc.ino); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}
