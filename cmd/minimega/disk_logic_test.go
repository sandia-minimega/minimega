// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
)

// diskTHost is a fake host for the disk commands. The programs that the
// commands run are scripts, and the guest file system of each image is the
// folder tree.
type diskTHost struct {
	dir   string // holds all the files of the fake host
	tree  string
	files string // the files folder of minimega
	ns    *Namespace
}

// diskTNew sets up a fake host with one nbd device that has one partition.
func diskTNew(t *testing.T) *diskTHost {
	t.Helper()

	dir := t.TempDir()
	h := &diskTHost{
		dir:   dir,
		tree:  filepath.Join(dir, "tree"),
		files: filepath.Join(dir, "base", "files"),
		ns:    &Namespace{Name: "diskT", Hosts: map[string]bool{hostname: true}},
	}
	addTestNamespace(t, h.ns)

	for _, d := range []string{h.tree, h.files} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	oldBase, oldIOM, oldAbs := *f_base, *f_iomBase, *f_absSnapshot
	oldModprobe, oldUnmount := modprobe, unmount
	oldConnect, oldReadOnly, oldDisconnect := connectDevice, connectDeviceReadOnly, disconnectDevice
	oldDelay, oldTimeout := diskRetryDelay, partitionTimeout
	t.Cleanup(func() {
		*f_base, *f_iomBase, *f_absSnapshot = oldBase, oldIOM, oldAbs
		modprobe, unmount = oldModprobe, oldUnmount
		connectDevice, connectDeviceReadOnly, disconnectDevice = oldConnect, oldReadOnly, oldDisconnect
		diskRetryDelay, partitionTimeout = oldDelay, oldTimeout
	})

	*f_base, *f_iomBase = filepath.Join(dir, "base"), h.files
	diskRetryDelay, partitionTimeout = time.Millisecond, 50*time.Millisecond

	nbd0 := h.write(t, "dev/nbd0", "")
	h.write(t, "dev/nbd0p1", "")

	modprobe = func() error { return nil }
	connectDevice = func(image string) (string, error) {
		h.log(t, "connect "+image)
		return nbd0, nil
	}
	connectDeviceReadOnly = func(image string) (string, error) {
		h.log(t, "connect-ro "+image)
		return nbd0, nil
	}
	disconnectDevice = func(string) error {
		h.log(t, "disconnect")
		return nil
	}
	unmount = func(mnt string, _ int) error {
		h.log(t, "unmount")
		if err := os.Remove(mnt); err != nil {
			return err
		}
		return os.Mkdir(mnt, 0o700)
	}

	// each script logs its call, and fails when its fail file exists
	script := func(fail, body string) string {
		return fmt.Sprintf(`#!/bin/sh
cd '%s' || exit 1
echo "${0##*/} $*" >> log
if [ -e "fail-%s" ]; then cat "fail-%s"; exit 1; fi
%s
`, dir, fail, fail, body)
	}
	h.write(t, "bin/qemu-img", script("$1", `if [ "$1" = info ]; then cat info.json; fi`))
	h.write(t, "bin/blockdev", script("blockdev", ""))
	h.write(t, "bin/mount", script("mount", `for mnt; do :; done
rmdir "$mnt" && ln -s "$PWD/tree" "$mnt"`))
	t.Setenv("PATH", filepath.Join(dir, "bin")+":"+os.Getenv("PATH"))

	return h
}

// write writes the file name, which is relative to the folder of the host, and
// returns its path.
func (h *diskTHost) write(t *testing.T, name, content string) string {
	t.Helper()

	path := filepath.Join(h.dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}

	return path
}

// link makes a link with the name name, which is relative to the folder of the
// host.
func (h *diskTHost) link(t *testing.T, target, name string) {
	t.Helper()

	path := filepath.Join(h.dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
}

func (h *diskTHost) log(t *testing.T, line string) {
	f, err := os.OpenFile(filepath.Join(h.dir, "log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		t.Error(err)
		return
	}
	defer f.Close()

	if _, err := fmt.Fprintln(f, line); err != nil {
		t.Error(err)
	}
}

// calls returns the calls since the last use, with DIR for the folder of the
// host and MNT for a mount point.
func (h *diskTHost) calls(t *testing.T) []string {
	t.Helper()

	log := filepath.Join(h.dir, "log")
	b, err := os.ReadFile(log)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(log); err != nil {
		t.Fatal(err)
	}

	calls := strings.Split(strings.TrimSpace(strings.ReplaceAll(string(b), h.dir, "DIR")), "\n")
	for i, c := range calls {
		if before, _, ok := strings.Cut(c, "DIR/base/dstImg"); ok {
			calls[i] = before + "MNT"
		}
	}

	return calls
}

// list returns the paths below the folder name of the host, in lexical order.
func (h *diskTHost) list(t *testing.T, name string) []string {
	t.Helper()

	var paths []string
	root := filepath.Join(h.dir, name)
	err := filepath.WalkDir(root, func(path string, _ fs.DirEntry, err error) error {
		if err != nil || path == root {
			return err
		}
		paths = append(paths, strings.TrimPrefix(path, root+"/"))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	return paths
}

// disk inject wrote to the host through a ".." or a link in the image.
func TestDiskInjectStaysInImage(t *testing.T) {
	setup := func(t *testing.T) *diskTHost {
		h := diskTNew(t)
		h.write(t, "src/f", "new")
		h.write(t, "src/d/f", "new")
		h.write(t, "host/f", "old")
		h.write(t, "tree/usr/bin/f", "old")

		// links that leave the image
		host := filepath.Join(h.dir, "host")
		h.link(t, host, "tree/out")
		h.link(t, host+"/f", "tree/outfile")
		h.link(t, host+"/f", "tree/d/f")
		h.link(t, host+"/none", "tree/dangling")

		// the copy of the folder new makes the link late resolve
		h.write(t, "src/late/new/f", "new")
		h.write(t, "src/late/late", "new")
		h.link(t, "new/../../host/f", "tree/late")

		// w/a/link/.. is w/real, not w/a
		h.write(t, "src/w/real/etc/shadow", "new")
		h.write(t, "src/w/real/child/f", "new")
		h.link(t, "../real/child", "src/w/a/link")
		h.link(t, host+"/f", "tree/etc/shadow")

		// links that stay in the image
		h.link(t, "usr/bin", "tree/bin")
		h.link(t, "usr/bin/f", "tree/infile")
		h.write(t, "src/up/f", "new")
		h.write(t, "src/up/d/x", "new")

		// cp replaces the link of the image with the link of the source
		h.link(t, filepath.Join(h.dir, "src/f"), "src/links/f")
		h.link(t, host+"/f", "tree/links/f")

		return h
	}

	for _, tc := range []struct{ name, src, dst string }{
		{"dot-dot", "f", "../../host/f"},
		{"link as parent", "f", "/out/f"},
		{"link as parent of a new folder", "f", "/out/sub/f"},
		{"link as parent and no source", "none", "/out/sub/f"},
		{"link to a file", "f", "/outfile"},
		{"link to a folder", "f", "/out"},
		{"link in a merged folder", "d", "/"},
		{"link in a folder that gets the content", "d/.", "/d"},
		{"dangling link", "f", "/dangling"},
		{"dangling link as parent", "f", "/dangling/f"},
		{"dangling link that the copy completes", "late/.", "/"},
		{"source below a link", "w/a/link/..", "/"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := setup(t)

			got := runCmd(t, h.ns, fmt.Sprintf("disk inject img files %s/src/%s:%s", h.dir, tc.src, tc.dst))[0].Error
			want := fmt.Sprintf("[image %s/img] error injecting '%s': path escapes the image: %q", h.files, tc.dst, tc.dst)
			if got != want {
				t.Errorf("error = %q, want %q", got, want)
			}
			if got := readFile(t, filepath.Join(h.dir, "host/f")); got != "old" {
				t.Errorf("host file = %q", got)
			}
			if d := cmp.Diff([]string{"f"}, h.list(t, "host")); d != "" {
				t.Errorf("host folder (-want +got):\n%s", d)
			}
		})
	}

	for _, tc := range []struct{ name, src, dst, want string }{
		{"link in the image as parent", "f", "/bin/f", "usr/bin/f"},
		{"link in the image to a file", "f", "infile", "usr/bin/f"},
		{"new nested folder", "f", "x/y/z", "x/y/z"},
		{"folder into a folder", "d", "/usr", "usr/d/f"},
		{"content of a parent folder", "up/d/..", "/", "f"},
		{"link that replaces a link", "links/f", "/outfile", "outfile"},
		{"link that replaces a link in a folder", "links", "/", "links/f"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := setup(t)
			runCmdOK(t, h.ns, fmt.Sprintf("disk inject img files %s/src/%s:%s", h.dir, tc.src, tc.dst))
			if got := readFile(t, filepath.Join(h.tree, tc.want)); got != "new" {
				t.Errorf("%s = %q, want %q", tc.want, got, "new")
			}
			if got := readFile(t, filepath.Join(h.dir, "host/f")); got != "old" {
				t.Errorf("host file = %q", got)
			}
		})
	}

	for _, tc := range []struct{ name, src, dst, want string }{
		{"missing source", "none", "/x", "cannot stat"},
		{"destination below a file", "f", "/usr/bin/f/x", "cp: "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := setup(t)
			got := runCmdErr(t, h.ns, fmt.Sprintf("disk inject img files %s/src/%s:%s", h.dir, tc.src, tc.dst))
			if !strings.Contains(got, tc.want) {
				t.Errorf("error = %q, want it to contain %q", got, tc.want)
			}
			if d := cmp.Diff([]string{"f"}, h.list(t, "host")); d != "" {
				t.Errorf("host folder (-want +got):\n%s", d)
			}
		})
	}
}

// disk inject gave the source --help to cp as an option and reported success.
func TestDiskInjectOptionSource(t *testing.T) {
	h := diskTNew(t)
	if got := runCmdErr(t, h.ns, "disk inject img files --help:/x"); !strings.Contains(got, "cannot stat '--help'") {
		t.Errorf("error = %q", got)
	}
}

// disk inject looked for " delete files " in the text of the command, so it
// missed other forms of the keyword and found it in the name of a file.
func TestDiskInjectDeleteKeyword(t *testing.T) {
	for _, tc := range []struct {
		name, cmd string
		want      []string
	}{
		{name: "full", cmd: "disk inject img delete files a"},
		{name: "prefix", cmd: "disk inject img del files a"},
		{name: "two spaces", cmd: "disk inject img delete  files a"},
		{name: "prefix of files", cmd: "disk inject img delete fil a"},
		{name: "prefix with options", cmd: `disk inject img options "-w" d files a`},
		{
			name: "pair",
			cmd:  "disk inject img del files DIR/src/f:/b",
			want: []string{"a"},
		},
		{
			name: "keyword in the name of the source",
			cmd:  `disk inject img files "DIR/a delete files b":/b`,
			want: []string{"a", "b"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := diskTNew(t)
			h.write(t, "tree/a", "")
			h.write(t, "src/f", "")
			h.write(t, "a delete files b", "")

			runCmdOK(t, h.ns, strings.ReplaceAll(tc.cmd, "DIR", h.dir))
			if d := cmp.Diff(tc.want, h.list(t, "tree")); d != "" {
				t.Errorf("tree (-want +got):\n%s", d)
			}
		})
	}
}
