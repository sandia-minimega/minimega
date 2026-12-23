// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"pgregory.net/rapid"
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

// disk inject wrote to the host when a link of the source replaced a file that
// a link of the image names.
func TestDiskInjectLinkOfSource(t *testing.T) {
	setup := func(t *testing.T) *diskTHost {
		h := diskTNew(t)
		h.write(t, "host/f", "old")
		h.write(t, "host/d/f", "old")
		h.write(t, "tree/etc/localtime", "old")
		h.write(t, "tree/etc/f", "old")
		h.write(t, "tree/f", "old")
		h.link(t, "localtime", "tree/etc/hostname")
		h.link(t, "etc", "tree/conf")
		h.write(t, "tree/usr/zone/UTC", "old")

		// a relative -base gives a relative mount point
		t.Chdir(h.dir)
		*f_base = "base"

		return h
	}

	for _, tc := range []struct{ name, imageLink, to, srcLink, srcTo, srcFile, dst, place string }{
		{"one link", "", "", "etc/localtime", "host/f", "etc/hostname", "/", "/etc/localtime"},
		{"last of two links", "etc/a", "hostname", "etc/localtime", "host/f", "etc/a", "/", "/etc/localtime"},
		{"first of two links", "etc/a", "hostname", "etc/hostname", "host/f", "etc/a", "/", "/etc/hostname"},
		{"link to a folder", "motd", "conf/f", "conf", "host", "motd", "/", "/conf"},
		{"dot-dot after a link to a folder", "usr/a", "../conf/../f", "conf", "host/d", "usr/a", "/", "/conf"},
		{"destination below a link", "", "", "localtime", "host/f", "hostname", "/conf", "/etc/localtime"},
		{"link in the destination", "etc/self", ".", "self", "host", "f", "/etc/self", "/etc/self"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := setup(t)
			if tc.imageLink != "" {
				h.link(t, tc.to, "tree/"+tc.imageLink)
			}
			h.link(t, filepath.Join(h.dir, tc.srcTo), "src/"+tc.srcLink)
			h.write(t, "src/"+tc.srcFile, "new")

			got := runCmd(t, h.ns, fmt.Sprintf("disk inject img files %s/src/.:%s", h.dir, tc.dst))[0].Error
			want := fmt.Sprintf("[image %s/img] error injecting '%s': a link of the source can redirect %q: the copy puts a link at %q", h.files, tc.dst, tc.dst, tc.place)
			if got != want {
				t.Errorf("error = %q, want %q", got, want)
			}
			if got := readFile(t, filepath.Join(h.dir, "host/f")); got != "old" {
				t.Errorf("host file = %q", got)
			}
			if d := cmp.Diff([]string{"d", "d/f", "f"}, h.list(t, "host")); d != "" {
				t.Errorf("host folder (-want +got):\n%s", d)
			}
		})
	}

	// a link of the source on no path that the copy uses
	for _, tc := range []struct{ name, srcLink, srcFile, want string }{
		{"link in a wants folder", "etc/systemd/multi-user.target.wants/a", "etc/zone", "usr/zone/UTC"},
		{"same name in another folder", "usr/localtime", "etc/hostname", "etc/localtime"},
		{"link onto the link of the image", "etc/hostname", "etc/localtime", "etc/localtime"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := setup(t)
			h.link(t, "../usr/zone/UTC", "tree/etc/zone")
			h.link(t, filepath.Join(h.dir, "host/f"), "src/"+tc.srcLink)
			h.write(t, "src/"+tc.srcFile, "new")

			runCmdOK(t, h.ns, fmt.Sprintf("disk inject img files %s/src/.:/", h.dir))
			if got := readFile(t, filepath.Join(h.tree, tc.want)); got != "new" {
				t.Errorf("%s = %q, want %q", tc.want, got, "new")
			}
			if got, err := os.Readlink(filepath.Join(h.tree, "etc/zone")); err != nil || got != "../usr/zone/UTC" {
				t.Errorf("link of the image = %q, %v", got, err)
			}
			if got, err := os.Readlink(filepath.Join(h.tree, tc.srcLink)); err != nil || got != filepath.Join(h.dir, "host/f") {
				t.Errorf("link of the source = %q, %v", got, err)
			}
			if got := readFile(t, filepath.Join(h.dir, "host/f")); got != "old" {
				t.Errorf("host file = %q", got)
			}
		})
	}
}

// TestDiskInjectSameLink checks that a source with a link that the image has
// already, such as lib in /, can put a file on a path through that link.
func TestDiskInjectSameLink(t *testing.T) {
	h := diskTNew(t)
	h.write(t, "tree/usr/lib/os", "old")
	h.link(t, "usr/lib", "tree/lib")
	h.link(t, "../lib/os", "tree/etc/os")
	h.link(t, "usr/lib", "src/lib")
	h.write(t, "src/etc/os", "new")

	runCmdOK(t, h.ns, fmt.Sprintf("disk inject img files %s/src/.:/", h.dir))
	if got := readFile(t, filepath.Join(h.tree, "usr/lib/os")); got != "new" {
		t.Errorf("usr/lib/os = %q, want %q", got, "new")
	}
}

// TestDiskInjectChecksEachPair checks that the check of a pair sees the links
// that the pairs before it copied. The order of the pairs is random.
func TestDiskInjectChecksEachPair(t *testing.T) {
	const escape = `path escapes the image: "/etc/hostname"`

	h := diskTNew(t)
	h.write(t, "host/f", "old")
	h.write(t, "src/hostname", "new")
	h.link(t, filepath.Join(h.dir, "host/f"), "src/localtime")

	refused := 0
	for range 30 {
		if err := os.RemoveAll(filepath.Join(h.tree, "etc")); err != nil {
			t.Fatal(err)
		}
		h.write(t, "tree/etc/localtime", "old")
		h.link(t, "localtime", "tree/etc/hostname")

		got := runCmd(t, h.ns, fmt.Sprintf("disk inject img files %[1]s/src/localtime:/etc/localtime %[1]s/src/hostname:/etc/hostname", h.dir))[0].Error
		if strings.Contains(got, escape) {
			refused++
		} else if got != "" {
			t.Fatalf("error = %q", got)
		}
		if got := readFile(t, filepath.Join(h.dir, "host/f")); got != "old" {
			t.Fatalf("host file = %q", got)
		}
	}
	if refused == 0 {
		t.Error("no inject copied the link first")
	}
}

// TestCheckInjectRandom checks that a copy that checkInject accepts does not
// change the host, for random links in the image and in the source.
func TestCheckInjectRandom(t *testing.T) {
	base := t.TempDir()
	names := []string{"a", "b", "c", "d/a", "d/b"}
	run := 0

	check := func(t *rapid.T) {
		run++
		dir := filepath.Join(base, fmt.Sprint(run))
		mnt, src, host := filepath.Join(dir, "mnt"), filepath.Join(dir, "src"), filepath.Join(dir, "host")
		defer os.RemoveAll(dir)

		must := func(err error) {
			if err != nil {
				t.Fatal(err)
			}
		}
		for _, d := range []string{filepath.Join(mnt, "d"), filepath.Join(src, "d"), host} {
			must(os.MkdirAll(d, 0o755))
		}
		write := func(path, data string) { must(os.WriteFile(path, []byte(data), 0o644)) }
		write(filepath.Join(host, "a"), "host")
		write(filepath.Join(host, "b"), "host")

		// the image: l is a link to the folder d, and many names are links to
		// the names before them, so that few links dangle
		must(os.Symlink(rapid.SampledFrom([]string{"d", "d/../d", "../mnt/d"}).Draw(t, "l"), filepath.Join(mnt, "l")))
		var made []string
		for _, name := range rapid.Permutation(names).Draw(t, "image") {
			path := filepath.Join(mnt, name)
			switch kind := rapid.IntRange(0, 19).Draw(t, "image "+name); {
			case kind == 0:
				far := []string{filepath.Join(host, "a"), filepath.Join(mnt, "a"), "../host/a", "none"}
				must(os.Symlink(rapid.SampledFrom(far).Draw(t, "far"), path))
			case kind < 8 || len(made) == 0:
				write(path, "image")
			default:
				near, err := filepath.Rel(filepath.Dir(name), rapid.SampledFrom(made).Draw(t, "near"))
				must(err)
				must(os.Symlink(near, path))
			}

			made = append(made, name)
			if in, ok := strings.CutPrefix(name, "d/"); ok {
				made = append(made, "l/"+in)
			}
		}

		// the source: cp can read a folder in the order that filled it
		for _, name := range rapid.Permutation(append(names, "l")).Draw(t, "source") {
			path := filepath.Join(src, name)
			switch kind := rapid.IntRange(0, 9).Draw(t, "source "+name); {
			case kind < 4:
				to := rapid.SampledFrom([]string{"a", "b", "a", "b", ".", "new"}).Draw(t, "to")
				must(os.Symlink(filepath.Join(host, to), path))
			case kind < 9 && name != "l":
				write(path, "source")
			}
		}

		pairs := [][2]string{{"/.", "/"}, {"/.", "/"}, {"/.", "/"}, {"/d", "/"}, {"/d/.", "/l"}, {"/a", "/l"}, {"/a", "/b"}, {"/.", "/new/x"}}
		pair := rapid.SampledFrom(pairs).Draw(t, "pair")
		source, target := src+pair[0], filepath.Join(mnt, pair[1])
		if checkInject(mnt, source, pair[1]) != nil {
			return
		}

		// cp can fail, for example when it puts a folder onto a link
		must(os.MkdirAll(filepath.Dir(target), 0o775))
		out, _ := exec.Command("cp", "-fr", "--", source, target).CombinedOutput()

		got := map[string]string{}
		entries, err := os.ReadDir(host)
		must(err)
		for _, e := range entries {
			b, err := os.ReadFile(filepath.Join(host, e.Name()))
			must(err)
			got[e.Name()] = string(b)
		}
		if d := cmp.Diff(map[string]string{"a": "host", "b": "host"}, got); d != "" {
			t.Fatalf("host folder after cp %s %s (-want +got):\n%s\n%s", pair[0], pair[1], d, out)
		}
	}

	// without the check of the links of the source, one tree in 20 fails
	for range 5 {
		rapid.Check(t, check)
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

// Two spellings of one destination both passed, and a random one won.
func TestDiskInjectSameDestination(t *testing.T) {
	for _, tc := range []struct{ first, second, want string }{
		{"/a", "/./a", "destination appears twice: `/./a` and `/a`"},
		{"/a", "a", "destination appears twice: `/a` and `a`"},
		{"/d/", "/d", "destination appears twice: `/d` and `/d/`"},
		{"/d//a", "/d/x/../a", "destination appears twice: `/d//a` and `/d/x/../a`"},
	} {
		h := diskTNew(t)
		cmd := fmt.Sprintf("disk inject img files %[1]s:%[2]s %[1]s:%[3]s", h.write(t, "src/f", ""), tc.first, tc.second)
		if got := runCmdErr(t, h.ns, cmd); got != tc.want {
			t.Errorf("%s: error = %q, want %q", cmd, got, tc.want)
		}
		if calls := h.calls(t); calls != nil {
			t.Errorf("%s: calls = %q, want none", cmd, calls)
		}
	}
}

// The destinations of disk extract are host paths, so a relative path and the
// same text after a "/" are two files.
func TestDiskExtractRelativeDestination(t *testing.T) {
	h := diskTNew(t)
	h.write(t, "tree/a", "first")
	h.write(t, "tree/b", "second")
	t.Chdir(h.dir)

	abs := filepath.Join(h.dir, "out", "a")
	rel := strings.TrimPrefix(abs, "/")
	runCmdOK(t, h.ns, fmt.Sprintf("disk extract img files a:%s b:%s", abs, rel))

	for path, want := range map[string]string{abs: "first", rel: "second"} {
		if got, err := os.ReadFile(path); err != nil || string(got) != want {
			t.Errorf("%s: content = %q, error %v, want %q", path, got, err, want)
		}
	}
}

func TestDiskInjectExtractCommands(t *testing.T) {
	const (
		connect   = "connect DIR/base/files/img"
		mount     = "mount -w DIR/dev/nbd0p1 MNT"
		flush     = "blockdev --flushbufs DIR/dev/nbd0p1"
		connectRO = "connect-ro DIR/base/files/img"
		mountRO   = "mount -r DIR/dev/nbd0p1 MNT"
	)

	busy := func(string, int) error { return syscall.EBUSY }

	for _, tc := range []struct {
		name, cmd string
		setup     func(t *testing.T, h *diskTHost)
		wantErr   string
		calls     []string
		tree      []string
		files     map[string]string // content of files of the host
		mounted   bool              // the mount point stays
	}{
		{
			name:  "inject",
			cmd:   "disk inject img files DIR/src/f:/a/b DIR/src:c",
			calls: []string{connect, mount, flush, "unmount", "disconnect"},
			tree:  []string{"a", "a/b", "c", "c/f", "old"},
			files: map[string]string{"tree/a/b": "new", "tree/c/f": "new"},
		},
		{
			name:  "inject with options and no partition",
			cmd:   `disk inject img:none options "-t fat -o offset=1" files DIR/src/f:b`,
			calls: []string{connect, "mount -t fat -o offset=1 DIR/dev/nbd0 MNT", "blockdev --flushbufs DIR/dev/nbd0", "unmount", "disconnect"},
			tree:  []string{"b", "old"},
		},
		{
			name: "inject below a link loop",
			cmd:  "disk inject img files DIR/src/f:/loop/x",
			setup: func(t *testing.T, h *diskTHost) {
				h.link(t, "loop", "tree/loop")
			},
			wantErr: "too many links",
			calls:   []string{connect, mount, "unmount", "disconnect"},
			tree:    []string{"loop", "old"},
		},
		{
			name:  "delete",
			cmd:   "disk inject img delete files old,none",
			calls: []string{connect, mount, flush, "unmount", "disconnect"},
		},
		{
			name: "delete through a link",
			cmd:  "disk inject img delete files out/f",
			setup: func(t *testing.T, h *diskTHost) {
				h.link(t, h.dir+"/src", "tree/out")
			},
			wantErr: "error deleting 'out/f': path escapes the image",
			calls:   []string{connect, mount, "unmount", "disconnect"},
			tree:    []string{"old", "out"},
			files:   map[string]string{"src/f": "new"},
		},
		{
			name:  "extract",
			cmd:   "disk extract img:1 files old:DIR/out/new",
			calls: []string{connectRO, mountRO, "unmount", "disconnect"},
			tree:  []string{"old"},
			files: map[string]string{"out/new": "guest"},
		},
		{
			name:    "extract below a file",
			cmd:     "disk extract img files old:DIR/src/f/x",
			wantErr: "error creating destination directory",
			calls:   []string{connectRO, mountRO, "unmount", "disconnect"},
			tree:    []string{"old"},
		},
		{
			name: "extract a folder to a file",
			cmd:  "disk extract img files d:DIR/src/f",
			setup: func(t *testing.T, h *diskTHost) {
				h.write(t, "tree/d/x", "")
			},
			wantErr: "cannot overwrite non-directory",
			calls:   []string{connectRO, mountRO, "unmount", "disconnect"},
			tree:    []string{"d", "d/x", "old"},
			files:   map[string]string{"src/f": "new"},
		},
		{
			name:    "extract from a missing folder",
			cmd:     "disk extract img files none/x:DIR/x",
			wantErr: "error accessing 'none/x' in image",
			calls:   []string{connectRO, mountRO, "unmount", "disconnect"},
			tree:    []string{"old"},
		},
		{name: "inject bad pair", cmd: "disk inject img files a", wantErr: "expected src:dst pairs", tree: []string{"old"}},
		{name: "extract bad pair", cmd: "disk extract img files a", wantErr: "expected src:dst pairs", tree: []string{"old"}},
		{name: "inject too many colons", cmd: "disk inject img:1:2 files a:b", wantErr: "too many ':'s", tree: []string{"old"}},
		{name: "extract too many colons", cmd: "disk extract img:1:2 files a:b", wantErr: "too many ':'s", tree: []string{"old"}},
		{
			name: "no nbd module",
			cmd:  "disk inject img files a:b",
			setup: func(*testing.T, *diskTHost) {
				modprobe = func() error { return errors.New("no nbd") }
			},
			wantErr: "no nbd",
			tree:    []string{"old"},
		},
		{
			name: "no base folder",
			cmd:  "disk inject img files a:b",
			setup: func(_ *testing.T, h *diskTHost) {
				*f_base = h.dir + "/none"
			},
			wantErr: "no such file or directory",
			tree:    []string{"old"},
		},
		{
			name: "no connection",
			cmd:  "disk extract img files a:b",
			setup: func(*testing.T, *diskTHost) {
				connectDeviceReadOnly = func(string) (string, error) { return "", errors.New("no device") }
			},
			wantErr: "no device",
			tree:    []string{"old"},
		},
		{
			name: "wrong partition and failed disconnect",
			cmd:  "disk extract img:2 files a:b",
			setup: func(*testing.T, *diskTHost) {
				disconnectDevice = func(string) error { return errors.New("no disconnect") }
			},
			wantErr: "desired partition 2 not found",
			calls:   []string{connectRO},
			tree:    []string{"old"},
		},
		{
			name: "no partitions",
			cmd:  "disk extract img files a:b",
			setup: func(t *testing.T, h *diskTHost) {
				if err := os.Remove(h.dir + "/dev/nbd0p1"); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: "no partitions found on image",
			calls:   []string{connectRO, "disconnect"},
			tree:    []string{"old"},
		},
		{
			name: "no device file",
			cmd:  "disk extract img files a:b",
			setup: func(t *testing.T, h *diskTHost) {
				if err := os.Remove(h.dir + "/dev/nbd0"); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: "nbd0: no such file or directory",
			calls:   []string{connectRO, "disconnect"},
			tree:    []string{"old"},
		},
		{
			name: "failed flush",
			cmd:  "disk inject img delete files old",
			setup: func(t *testing.T, h *diskTHost) {
				h.write(t, "fail-blockdev", "boom")
			},
			wantErr: "unable to flush: boom",
			calls:   []string{connect, mount, flush, "unmount", "disconnect"},
		},
		{
			name:    "failed unmount",
			cmd:     "disk inject img delete files old",
			setup:   func(*testing.T, *diskTHost) { unmount = busy },
			wantErr: "the image changed, but cleanup failed: unable to unmount",
			calls:   []string{connect, mount, flush},
			mounted: true,
		},
		{
			name:    "missing source and failed unmount",
			cmd:     "disk extract img files none:DIR/x",
			setup:   func(*testing.T, *diskTHost) { unmount = busy },
			wantErr: "error accessing 'none' in image",
			calls:   []string{connectRO, mountRO},
			tree:    []string{"old"},
			mounted: true,
		},
		{
			name:    "extract and failed unmount",
			cmd:     "disk extract img files old:DIR/out/new",
			setup:   func(*testing.T, *diskTHost) { unmount = busy },
			wantErr: "the files were copied, but cleanup failed: unable to unmount",
			calls:   []string{connectRO, mountRO},
			tree:    []string{"old"},
			files:   map[string]string{"out/new": "guest"},
			mounted: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := diskTNew(t)
			h.write(t, "src/f", "new")
			h.write(t, "tree/old", "guest")
			if tc.setup != nil {
				tc.setup(t, h)
			}

			cmd := strings.ReplaceAll(tc.cmd, "DIR", h.dir)
			if tc.wantErr == "" {
				runCmdOK(t, h.ns, cmd)
			} else if got := runCmdErr(t, h.ns, cmd); !strings.Contains(got, tc.wantErr) {
				t.Errorf("error = %q, want it to contain %q", got, tc.wantErr)
			}

			if d := cmp.Diff(tc.calls, h.calls(t)); d != "" {
				t.Errorf("calls (-want +got):\n%s", d)
			}
			if d := cmp.Diff(tc.tree, h.list(t, "tree")); d != "" {
				t.Errorf("tree (-want +got):\n%s", d)
			}
			for name, want := range tc.files {
				if got := readFile(t, filepath.Join(h.dir, name)); got != want {
					t.Errorf("%s = %q, want %q", name, got, want)
				}
			}

			mnts, err := filepath.Glob(h.dir + "/base/dstImg*")
			if err != nil {
				t.Fatal(err)
			}
			if mounted := len(mnts) != 0; mounted != tc.mounted {
				t.Errorf("mount points = %q, want one: %v", mnts, tc.mounted)
			}
		})
	}

	t.Run("failed mount", func(t *testing.T) {
		h := diskTNew(t)
		h.write(t, "fail-mount", "boom")

		got := runCmdErr(t, h.ns, "disk inject img files a:b")
		for _, want := range []string{"[mount -w ", "[mount -t ntfs-3g "} {
			if !strings.Contains(got, want) {
				t.Errorf("error = %q, want it to contain %q", got, want)
			}
		}
		if n := strings.Count(got, "boom: exit status 1"); n != 2 {
			t.Errorf("error = %q, want the output of mount two times", got)
		}

		want := slices.Concat(
			[]string{connect},
			slices.Repeat([]string{mount}, 5),
			slices.Repeat([]string{"mount -t ntfs-3g DIR/dev/nbd0p1 MNT"}, 5),
			[]string{"disconnect"},
		)
		if d := cmp.Diff(want, h.calls(t)); d != "" {
			t.Errorf("calls (-want +got):\n%s", d)
		}
	})
}

func TestMountedImageCloseErrors(t *testing.T) {
	h := diskTNew(t)
	h.write(t, "mnt/f", "")
	disconnectDevice = func(string) error { return errors.New("no disconnect") }

	err := (&mountedImage{nbdPath: h.dir + "/dev/nbd0", mntDir: h.dir + "/mnt"}).Close()
	wantErr(t, err, "no disconnect")
	wantErr(t, err, "unable to remove mount point")
}
