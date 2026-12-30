// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"

	"github.com/sandia-minimega/minimega/v2/internal/testenv"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
)

func qemuImgReply() map[string]interface{} {
	return map[string]interface{}{
		"filename":     "/images/base.qcow2",
		"format":       "qcow2",
		"virtual-size": 10737418240.0,
		"actual-size":  1048576.0,
	}
}

func TestParseQemuImg(t *testing.T) {
	t.Run("without backing file", func(t *testing.T) {
		got, err := parseQemuImg(qemuImgReply())
		if err != nil {
			t.Fatal(err)
		}

		want := DiskInfo{
			Name:        "/images/base.qcow2",
			Format:      "qcow2",
			VirtualSize: 10737418240,
			DiskSize:    1048576,
		}
		if got != want {
			t.Errorf("got %+v, want %+v", got, want)
		}
	})

	t.Run("with backing file", func(t *testing.T) {
		j := qemuImgReply()
		j["backing-filename"] = "base.qcow2"

		got, err := parseQemuImg(j)
		if err != nil {
			t.Fatal(err)
		}
		if got.BackingFile != "base.qcow2" {
			t.Errorf("backing file = %q, want %q", got.BackingFile, "base.qcow2")
		}
	})

	t.Run("unknown keys", func(t *testing.T) {
		j := qemuImgReply()
		j["dirty-flag"] = false
		j["cluster-size"] = 65536.0
		j["format-specific"] = map[string]interface{}{"type": "qcow2"}

		got, err := parseQemuImg(j)
		if err != nil {
			t.Fatal(err)
		}

		want, _ := parseQemuImg(qemuImgReply())
		if got != want {
			t.Errorf("got %+v, want %+v", got, want)
		}
	})

	for _, key := range []string{"filename", "format", "virtual-size", "actual-size"} {
		t.Run("missing "+key, func(t *testing.T) {
			j := qemuImgReply()
			delete(j, key)

			if _, err := parseQemuImg(j); err == nil || !strings.Contains(err.Error(), key) {
				t.Errorf("expected missing %v error, got %v", key, err)
			}
		})
	}
}

func TestParseInjectPairs(t *testing.T) {
	cases := []struct {
		name    string
		in      []string
		want    map[string]string
		wantErr bool
	}{
		{
			name: "single pair",
			in:   []string{"src:dst"},
			want: map[string]string{"dst": "src"},
		},
		{
			name: "multiple pairs",
			in:   []string{"src1:dst1", "src2:dst2"},
			want: map[string]string{"dst1": "src1", "dst2": "src2"},
		},
		{
			name:    "malformed - no colon",
			in:      []string{"srcdst"},
			wantErr: true,
		},
		{
			name:    "malformed - too many colons",
			in:      []string{"src:dst:extra"},
			wantErr: true,
		},
		{
			name:    "duplicate destination",
			in:      []string{"src1:dst", "src2:dst"},
			wantErr: true,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := parseInjectPairs(c.in)

			if c.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil")
				}
				return
			}

			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("pairs = %v, want %v", got, c.want)
			}
		})
	}
}

func TestParseFiles(t *testing.T) {
	cases := []struct {
		name      string
		files     interface{}
		delete    bool
		wantPairs map[string]string
		wantPaths []string
		wantErr   bool
	}{
		{
			name:      "inject list arg",
			files:     []string{"src1:dst1", "src2:dst2"},
			wantPairs: map[string]string{"dst1": "src1", "dst2": "src2"},
		},
		{
			name:      "inject string arg (options case)",
			files:     "src:dst",
			wantPairs: map[string]string{"dst": "src"},
		},
		{
			name:      "delete single path from list arg",
			delete:    true,
			files:     []string{"foo.txt"},
			wantPaths: []string{"foo.txt"},
		},
		{
			name:      "delete comma-separated paths from list arg",
			delete:    true,
			files:     []string{"foo.txt,bar/baz.txt"},
			wantPaths: []string{"foo.txt", "bar/baz.txt"},
		},
		{
			name:      "delete single path from string arg",
			delete:    true,
			files:     "foo.txt",
			wantPaths: []string{"foo.txt"},
		},
		{
			name:      "delete comma-separated paths from string arg",
			delete:    true,
			files:     "foo.txt,bar/baz.txt",
			wantPaths: []string{"foo.txt", "bar/baz.txt"},
		},
		{
			name:    "malformed inject pair",
			files:   []string{"nodest"},
			wantErr: true,
		},
		{
			name:    "unknown type",
			files:   42,
			wantErr: true,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			pairs, paths, err := parseFiles(c.files, c.delete)

			if c.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil")
				}
				return
			}

			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if c.wantPairs != nil && !reflect.DeepEqual(pairs, c.wantPairs) {
				t.Errorf("pairs = %v, want %v", pairs, c.wantPairs)
			}
			if c.wantPaths != nil && !reflect.DeepEqual(paths, c.wantPaths) {
				t.Errorf("paths = %v, want %v", paths, c.wantPaths)
			}
		})
	}
}

func TestWritableMountOptions(t *testing.T) {
	cases := []struct {
		name    string
		options []string
		want    [][]string
	}{
		{
			name: "no options",
			want: [][]string{
				{"-w"},
				{"-t", "ntfs-3g"},
			},
		},
		{
			name:    "type and offset",
			options: []string{"-t", "fat", "-o", "offset=100"},
			want: [][]string{
				{"-t", "fat", "-o", "offset=100"},
				{"-t", "ntfs-3g"},
			},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := writableMountOptions(c.options); !reflect.DeepEqual(got, c.want) {
				t.Errorf("candidates = %v, want %v", got, c.want)
			}
		})
	}
}

func TestReadOnlyMountOptions(t *testing.T) {
	cases := []struct {
		name    string
		options []string
		want    [][]string
	}{
		{
			name: "no options",
			want: [][]string{
				{"-r"},
				{"-o", "noload", "-r"},
				{"-o", "norecovery", "-r"},
				{"-t", "ntfs-3g", "-o", "force", "-r"},
			},
		},
		{
			name:    "type and offset",
			options: []string{"-t", "fat", "-o", "offset=100"},
			want: [][]string{
				{"-t", "fat", "-o", "offset=100", "-r"},
				{"-t", "fat", "-o", "offset=100", "-o", "noload", "-r"},
				{"-t", "fat", "-o", "offset=100", "-o", "norecovery", "-r"},
			},
		},
		{
			name:    "user requests read-write",
			options: []string{"-w", "-o", "rw"},
			want: [][]string{
				{"-w", "-o", "rw", "-r"},
				{"-w", "-o", "rw", "-o", "noload", "-r"},
				{"-w", "-o", "rw", "-o", "norecovery", "-r"},
				{"-w", "-o", "rw", "-t", "ntfs-3g", "-o", "force", "-r"},
			},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			candidates := readOnlyMountOptions(c.options)

			if !reflect.DeepEqual(candidates, c.want) {
				t.Errorf("candidates = %v, want %v", candidates, c.want)
			}

			// -r must be last to override user read-write options
			for _, opts := range candidates {
				if opts[len(opts)-1] != "-r" {
					t.Errorf("candidate %v does not end with -r", opts)
				}
			}
		})
	}
}

func TestHasMountType(t *testing.T) {
	cases := []struct {
		options []string
		want    bool
	}{
		{nil, false},
		{[]string{"-o", "offset=100"}, false},
		{[]string{"-t", "xfs"}, true},
		{[]string{"-text4"}, true},
		{[]string{"--types", "xfs"}, true},
		{[]string{"--types=xfs"}, true},
		{[]string{"-vt", "ntfs3"}, true},
		{[]string{"-vtntfs3"}, true},
		{[]string{"-ostuff,t"}, false},
		{[]string{"-Ltest"}, false},
		{[]string{"-Mt", "ext4"}, true},
		{[]string{"-p3t"}, false},
	}

	for _, c := range cases {
		if got := hasMountType(c.options); got != c.want {
			t.Errorf("hasMountType(%v) = %v, want %v", c.options, got, c.want)
		}
	}
}

func TestSelectPartition(t *testing.T) {
	cases := []struct {
		name      string
		files     []string
		partition string
		want      string
		wantErr   string
	}{
		{name: "none", files: []string{"nbd0p1"}, partition: "none", want: "nbd0"},
		{name: "default", files: []string{"nbd0p1", "nbd1p2", "nbd0p1x"}, want: "nbd0p1"},
		{name: "default with gap", files: []string{"nbd0p1", "nbd0p3"}, wantErr: "multiple found"},
		{name: "only partition 2", files: []string{"nbd0p2"}, partition: "2", want: "nbd0p2"},
		{name: "default only partition 2", files: []string{"nbd0p2"}, want: "nbd0p2"},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()

			// regular files stand in for device files; the rescan ioctl fails on them
			for _, name := range append(c.files, "nbd0") {
				if err := os.WriteFile(filepath.Join(dir, name), nil, 0o644); err != nil {
					t.Fatal(err)
				}
			}

			got, err := selectPartition(filepath.Join(dir, "nbd0"), c.partition)
			if c.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("selectPartition error = %v, want it to contain %q", err, c.wantErr)
				}
				return
			}

			if err != nil {
				t.Fatalf("selectPartition: %v", err)
			}
			if want := filepath.Join(dir, c.want); got != want {
				t.Errorf("selectPartition = %q, want %q", got, want)
			}
		})
	}
}

func TestResolveInRoot(t *testing.T) {
	root := t.TempDir()

	mustMkdir := func(p string) {
		if err := os.MkdirAll(filepath.Join(root, p), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	mustSymlink := func(target, p string) {
		if err := os.Symlink(target, filepath.Join(root, p)); err != nil {
			t.Fatal(err)
		}
	}

	mustMkdir("etc")
	mustMkdir("var")
	mustMkdir("run")
	mustSymlink("/run", "var/run")
	mustSymlink("../../../../..", "var/up")
	mustSymlink("/etc/passwd", "var/abs-file")
	mustSymlink("/does/not/exist", "var/dangling")
	mustSymlink("loop2", "var/loop1")
	mustSymlink("loop1", "var/loop2")
	if err := os.WriteFile(filepath.Join(root, "etc/passwd"), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name    string
		path    string
		want    string
		wantErr bool
	}{
		{name: "plain", path: "/etc/passwd", want: "/etc/passwd"},
		{name: "relative", path: "etc/passwd", want: "/etc/passwd"},
		{name: "root", path: "/", want: "/"},
		{name: "parent traversal", path: "/../../etc/passwd", want: "/etc/passwd"},
		{name: "parent in middle", path: "/var/../../etc", want: "/etc"},
		{name: "absolute dir symlink", path: "/var/run/foo", want: "/run/foo"},
		{name: "relative escape symlink", path: "/var/up/etc", want: "/etc"},
		{name: "final symlink not followed", path: "/var/abs-file", want: "/var/abs-file"},
		{name: "dangling final symlink", path: "/var/dangling", want: "/var/dangling"},
		{name: "trailing slash follows final symlink", path: "/var/run/", want: "/run"},
		{name: "trailing slash on dir", path: "/etc/", want: "/etc"},
		{name: "dot after file", path: "/etc/passwd/.", wantErr: true},
		{name: "dot-dot after file", path: "/etc/passwd/..", wantErr: true},
		{name: "trailing slash on dangling symlink", path: "/var/dangling/", wantErr: true},
		{name: "symlink loop", path: "/var/loop1/x", wantErr: true},
		{name: "missing parent", path: "/nope/x", wantErr: true},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := resolveInRoot(root, c.path)
			if c.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %v", got)
				}
				return
			}

			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if want := filepath.Join(root, c.want); got != want {
				t.Errorf("resolveInRoot(%q) = %q, want %q", c.path, got, want)
			}
		})
	}
}

func TestCheckExtractable(t *testing.T) {
	root := t.TempDir()

	if err := os.MkdirAll(filepath.Join(root, "ok/sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "ok/sub/file"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/dev/null", filepath.Join(root, "ok/link")); err != nil {
		t.Fatal(err)
	}

	if err := checkExtractable(root, filepath.Join(root, "ok")); err != nil {
		t.Errorf("unexpected error: %v", err)
	}

	if err := os.MkdirAll(filepath.Join(root, "bad/sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(root, "bad/sub/fifo"), 0o644); err != nil {
		t.Fatal(err)
	}

	err := checkExtractable(root, filepath.Join(root, "bad"))
	if err == nil || !strings.Contains(err.Error(), "'/bad/sub/fifo'") {
		t.Errorf("expected special file error for /bad/sub/fifo, got %v", err)
	}
}

// makeGuestTree creates files, symlinks, and a FIFO under root.
func makeGuestTree(t *testing.T, root string) {
	t.Helper()

	for _, dir := range []string{"etc", "data/sub", "var", "special"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	files := map[string]string{
		"etc/hostname":   "guest\n",
		"data/a.txt":     "a\n",
		"data/sub/b.txt": "b\n",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.Symlink("/etc/hostname", filepath.Join(root, "abs-link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../../../..", filepath.Join(root, "var/up")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(root, "special/fifo"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()

	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	return string(b)
}

func TestExtractFiles(t *testing.T) {
	root := t.TempDir()
	makeGuestTree(t, root)

	// extract must not write through this host symlink
	host := t.TempDir()
	sentinel := filepath.Join(host, "sentinel")
	if err := os.WriteFile(sentinel, []byte("host\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(sentinel, filepath.Join(host, "existing-link")); err != nil {
		t.Fatal(err)
	}

	out := filepath.Join(host, "out")
	pairs := map[string]string{
		filepath.Join(out, "hostname"):          "/etc/hostname",
		filepath.Join(out, "data"):              "/data",
		filepath.Join(out, "abs-link"):          "/abs-link",
		filepath.Join(out, "climb"):             "/var/up/etc/hostname",
		filepath.Join(host, "existing-link"):    "data/a.txt",
		filepath.Join(out, "nested/dir/copied"): "/../data/sub/b.txt",
	}

	if err := extractFiles(root, pairs); err != nil {
		t.Fatalf("extractFiles: %v", err)
	}

	if got := readFile(t, filepath.Join(out, "hostname")); got != "guest\n" {
		t.Errorf("hostname = %q, want %q", got, "guest\n")
	}
	if got := readFile(t, filepath.Join(out, "data/sub/b.txt")); got != "b\n" {
		t.Errorf("data/sub/b.txt = %q, want %q", got, "b\n")
	}
	if got := readFile(t, filepath.Join(out, "climb")); got != "guest\n" {
		t.Errorf("symlink above root was not resolved inside the image: got %q", got)
	}
	if got := readFile(t, filepath.Join(out, "nested/dir/copied")); got != "b\n" {
		t.Errorf("nested/dir/copied = %q, want %q", got, "b\n")
	}

	if target, err := os.Readlink(filepath.Join(out, "abs-link")); err != nil || target != "/etc/hostname" {
		t.Errorf("abs-link = %q, %v; want a symlink to /etc/hostname", target, err)
	}

	if got := readFile(t, sentinel); got != "host\n" {
		t.Errorf("sentinel was overwritten through a symlink: %q", got)
	}
	if info, err := os.Lstat(filepath.Join(host, "existing-link")); err != nil || !info.Mode().IsRegular() {
		t.Errorf("existing-link should now be a regular file: %v, %v", info, err)
	}
}

func TestExtractFilesDashDestination(t *testing.T) {
	root := t.TempDir()
	makeGuestTree(t, root)

	t.Chdir(t.TempDir())

	if err := extractFiles(root, map[string]string{"--help": "/etc/hostname"}); err != nil {
		t.Fatalf("extractFiles: %v", err)
	}

	if got := readFile(t, "--help"); got != "guest\n" {
		t.Errorf("--help = %q, want %q", got, "guest\n")
	}
}

func TestExtractFilesErrors(t *testing.T) {
	root := t.TempDir()
	makeGuestTree(t, root)

	cases := []struct {
		name   string
		source string
		want   string
	}{
		{name: "missing source", source: "/nope", want: "error accessing '/nope'"},
		{name: "empty source", source: "", want: "empty source path"},
		{name: "fifo", source: "/special/fifo", want: "'/special/fifo' is a special file"},
		{name: "directory with fifo", source: "/special", want: "'/special/fifo' is a special file"},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out := t.TempDir()

			// "a" is valid, so nothing copied also shows sources are checked first
			pairs := map[string]string{
				filepath.Join(out, "a"): "/etc/hostname",
				filepath.Join(out, "b"): c.source,
			}

			err := extractFiles(root, pairs)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("extractFiles error = %v, want it to contain %q", err, c.want)
			}

			if entries, _ := os.ReadDir(out); len(entries) != 0 {
				t.Errorf("files were copied despite the error: %v", entries)
			}
		})
	}
}

func TestMountedImageClose(t *testing.T) {
	cases := []struct {
		name       string
		busy       int // unmount calls that return EBUSY
		wantErr    string
		disconnect bool
	}{
		{name: "busy once", busy: 1, disconnect: true},
		{name: "always busy", busy: 100, wantErr: "stays connected"},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			oldUnmount, oldDisconnect := unmount, disconnectDevice
			t.Cleanup(func() { unmount, disconnectDevice = oldUnmount, oldDisconnect })

			calls := 0
			unmount = func(string, int) error {
				calls++
				if calls <= c.busy {
					return syscall.EBUSY
				}
				return nil
			}

			disconnected := false
			disconnectDevice = func(string) error {
				disconnected = true
				return nil
			}

			mi := &mountedImage{nbdPath: "/dev/nbd0", mntDir: t.TempDir(), mounted: true}
			err := mi.Close()

			if c.wantErr == "" && err != nil {
				t.Fatalf("Close: %v", err)
			}
			if c.wantErr != "" && (err == nil || !strings.Contains(err.Error(), c.wantErr)) {
				t.Fatalf("Close error = %v, want it to contain %q", err, c.wantErr)
			}
			if disconnected != c.disconnect {
				t.Errorf("disconnected = %v, want %v", disconnected, c.disconnect)
			}
			_, statErr := os.Stat(mi.mntDir)
			if exists := statErr == nil; exists == c.disconnect {
				t.Errorf("mount point exists = %v, want %v", exists, !c.disconnect)
			}
		})
	}
}

func TestParseFilesDeleteList(t *testing.T) {
	tests := []struct {
		in   interface{}
		want []string
	}{
		{[]string{"foo.txt", "bar.txt"}, []string{"foo.txt", "bar.txt"}},
		{[]string{"a", "b,c"}, []string{"a", "b", "c"}},
		{[]string{"a,b"}, []string{"a", "b"}},
		{[]string{"a"}, []string{"a"}},
		{"a,b", []string{"a", "b"}},
	}
	for _, tt := range tests {
		_, got, err := parseFiles(tt.in, true)
		if err != nil || !reflect.DeepEqual(got, tt.want) {
			t.Errorf("parseFiles(%v) = %v, %v; want %v", tt.in, got, err, tt.want)
		}
	}
}

// Entries that resolve to the mount directory would delete the whole image,
// and entries with ".." could delete outside it.
func TestParseFilesDeleteRejectsImageRoot(t *testing.T) {
	for _, in := range []interface{}{
		"foo.txt,",
		"a,,b",
		",",
		"",
		"/",
		"a,.",
		"a,../..",
		[]string{"a", ""},
		[]string{"a,"},
		[]string{"a", "/"},
		// ".." would leave the mount directory once joined to it
		"../victim",
		"a/../../victim",
		[]string{"a", "../victim"},
	} {
		if _, got, err := parseFiles(in, true); err == nil {
			t.Errorf("parseFiles(%q) = %q, want error", in, got)
		}
	}
}

func TestCLIDiskSnapshotNoDstDoesNotLeak(t *testing.T) {
	old := *f_iomBase
	*f_iomBase = t.TempDir()
	defer func() { *f_iomBase = old }()

	// count only descriptors open on files in the snapshot directory, so
	// unrelated descriptors opened or closed elsewhere do not matter
	nfds := func() int {
		ents, err := os.ReadDir("/proc/self/fd")
		if err != nil {
			testenv.Skipf(t, "needs /proc: %v", err)
		}
		n := 0
		for _, e := range ents {
			target, err := os.Readlink(filepath.Join("/proc/self/fd", e.Name()))
			if err == nil && strings.HasPrefix(target, *f_iomBase+"/") {
				n++
			}
		}
		return n
	}

	c := &minicli.Command{StringArgs: map[string]string{"image": "missing.qcow2"}}
	for i := 0; i < 5; i++ {
		// the source image does not exist so the snapshot fails
		if err := cliDiskSnapshot(nil, c, &minicli.Response{}); err == nil {
			t.Fatal("expected error")
		}
	}
	if n := nfds(); n != 0 {
		t.Errorf("leaked %d file descriptors", n)
	}
	if ents, _ := os.ReadDir(*f_iomBase); len(ents) != 0 {
		t.Errorf("failed snapshot left %d temp files behind", len(ents))
	}
}

// fake qemu-img printing a two-image backing chain.
func TestCLIDiskInfoRecursiveInUsePerImage(t *testing.T) {
	dir := t.TempDir()
	top, base := filepath.Join(dir, "top.qcow2"), filepath.Join(dir, "base.qcow2")
	for _, p := range []string{top, base} {
		if err := os.WriteFile(p, nil, 0644); err != nil {
			t.Fatal(err)
		}
	}

	// only the backing image is locked
	f, err := os.Open(base)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH); err != nil {
		t.Fatal(err)
	}

	chain := fmt.Sprintf(`[{"filename":%q,"format":"qcow2","virtual-size":1,"actual-size":1,"backing-filename":"base.qcow2"},`+
		`{"filename":%q,"format":"qcow2","virtual-size":1,"actual-size":1}]`, top, base)
	bin := t.TempDir()
	script := "#!/bin/sh\ncat <<'EOF'\n" + chain + "\nEOF\n"
	if err := os.WriteFile(filepath.Join(bin, "qemu-img"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))

	c := &minicli.Command{
		StringArgs: map[string]string{"image": top},
		BoolArgs:   map[string]bool{"recursive": true},
	}
	resp := &minicli.Response{}
	if err := cliDiskInfo(nil, c, resp); err != nil {
		t.Fatal(err)
	}

	got := map[string]string{}
	for _, row := range resp.Tabular {
		got[row[0]] = row[5]
	}
	if got[top] != "false" || got[base] != "true" {
		t.Errorf("inuse by image = %v; want top false, base true", got)
	}
}

func TestRemoveInMount(t *testing.T) {
	outside := t.TempDir()
	victim := filepath.Join(outside, "victim")
	if err := os.WriteFile(victim, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	mnt := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(mnt, "etc")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(mnt, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mnt, "keep"), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	// a symlinked parent that leaves the mount is refused
	if err := removeInMount(mnt, "etc/victim"); err == nil || errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected escape error, got %v", err)
	}
	if _, err := os.Stat(victim); err != nil {
		t.Fatalf("file outside the mount was removed: %v", err)
	}

	// a path under a regular file is not-exist, not a hard error
	if err := removeInMount(mnt, "keep/x"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected not-exist for keep/x, got %v", err)
	}

	// a final symlink is removed as a link, not followed
	if err := removeInMount(mnt, "link"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(mnt, "link")); !os.IsNotExist(err) {
		t.Errorf("link not removed: %v", err)
	}
	if _, err := os.Stat(victim); err != nil {
		t.Fatalf("link target was removed: %v", err)
	}

	// a final symlink to a directory outside is removed as a link too
	if err := removeInMount(mnt, "etc"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(victim); err != nil {
		t.Fatalf("link target was removed: %v", err)
	}

	// a missing path reports not-exist; a normal file is removed
	if err := removeInMount(mnt, "nope"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("got %v, want not-exist", err)
	}
	if err := removeInMount(mnt, "keep"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(mnt, "keep")); !os.IsNotExist(err) {
		t.Errorf("file not removed: %v", err)
	}
}

func TestBackingName(t *testing.T) {
	cases := []struct {
		image, backing string
		abs            bool
		want           string
	}{
		{"/b/files/saved/a.hdd", "/b/files/x.qcow2", false, "../x.qcow2"},
		{"/b/files/saved/a.hdd", "/b/files/saved/x.qcow2", false, "x.qcow2"},
		{"/b/1/disk-0.qcow2", "/b/files/live/x.qcow2", false, "../files/live/x.qcow2"},
		{"/b/files/saved/a.hdd", "/b/files/x.qcow2", true, "/b/files/x.qcow2"},
		{"/b/files/a.hdd", "/b/files/ubuntu:22.04.qcow2", false, "./ubuntu:22.04.qcow2"},
	}

	for _, c := range cases {
		got, err := backingName(c.image, c.backing, c.abs)
		if err != nil {
			t.Errorf("backingName(%q, %q, %v): %v", c.image, c.backing, c.abs, err)
			continue
		}
		if got != c.want {
			t.Errorf("backingName(%q, %q, %v) = %q, want %q", c.image, c.backing, c.abs, got, c.want)
		}
	}
}

// TestSavedDiskBacking uses a directory tree in which "/b" is a temporary
// directory. The files need not be images.
func TestSavedDiskBacking(t *testing.T) {
	base, err := filepath.EvalSymlinks(absTempDir(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"13", "files/saved", "files/a:b", "other/deep", "store/live", "elsewhere/saved", "elsewhere/deep"} {
		if err := os.MkdirAll(filepath.Join(base, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for link, target := range map[string]string{
		"link":           "other/deep",
		"files/live":     "../store/live",
		"files/slink":    "../elsewhere/saved",
		"files/dlink":    "../elsewhere/deep",
		"files/saved/up": "..",
	} {
		if err := os.Symlink(target, filepath.Join(base, link)); err != nil {
			t.Fatal(err)
		}
	}
	b := func(s string) string { return strings.ReplaceAll(s, "/b/", base+"/") }

	const image = "/b/files/saved/a.hdd"

	cases := []struct {
		name   string
		image  string
		stored string
		abs    bool
		// the clean paths of the saved disk and its backing file, from which
		// the expected name is relative; empty when the name does not change
		wantImage   string
		wantBacking string
	}{
		{"no backing file", image, "", false, "", ""},
		{"no backing file, absolute", image, "", true, "", ""},
		{"absolute, clean", image, "/b/files/x.qcow2", true, image, "/b/files/x.qcow2"},
		{"absolute, through instance dir", image, "/b/13/../files/x.qcow2", true, image, "/b/files/x.qcow2"},
		{"absolute, stored relative", image, "../x.qcow2", true, image, "/b/files/x.qcow2"},
		{"relative, through instance dir", image, "/b/13/../files/x.qcow2", false, image, "/b/files/x.qcow2"},
		{"relative, clean", image, "../x.qcow2", false, image, "/b/files/x.qcow2"},
		{"relative, unclean", image, "../saved/../x.qcow2", false, image, "/b/files/x.qcow2"},
		{"relative, stored absolute", image, "/b/files/x.qcow2", false, image, "/b/files/x.qcow2"},
		{"protocol name", image, "nbd://host/x", false, "", ""},
		{"protocol name, absolute", image, "nbd://host/x", true, "", ""},
		{"protocol name, no slashes", image, "nbd:localhost:10809", false, "", ""},
		{"protocol name, socket", image, "nbd:unix:/b/13/../sock", true, "", ""},
		{"relative path with a colon in a directory", image, "../a:b/x.qcow2", false, image, "/b/files/a:b/x.qcow2"},
		{"relative, colon in a name in the same directory", image, "/b/13/../files/saved/ubuntu:22.04.qcow2", false, image, "/b/files/saved/ubuntu:22.04.qcow2"},
		{"relative, clean colon in a name in the same directory", image, "./ubuntu:22.04.qcow2", false, image, "/b/files/saved/ubuntu:22.04.qcow2"},
		{"json name", image, `json:{"driver":"qcow2","file":{"filename":"/b/13/../files/x.qcow2"}}`, false, "", ""},

		// the symlink, not the clean path, decides the parent of a ".."
		{"absolute, symlink before ..", image, "/b/link/../x.qcow2", true, image, "/b/other/x.qcow2"},
		{"relative, symlink before ..", image, "/b/link/../x.qcow2", false, image, "/b/other/x.qcow2"},
		{"relative, stored relative, symlink before ..", image, "up/../x.qcow2", false, image, "/b/x.qcow2"},
		{"absolute, clean path through a symlink", image, "/b/files/live/x.qcow2", true, image, "/b/files/live/x.qcow2"},
		{"relative, clean path through a symlink", image, "../live/x.qcow2", false, image, "/b/files/live/x.qcow2"},
		{"relative, saved in a symlinked directory", "/b/files/slink/a.hdd", "/b/13/../files/x.qcow2", false, "/b/elsewhere/saved/a.hdd", "/b/files/x.qcow2"},
		{"absolute, saved in a symlinked directory", "/b/files/slink/a.hdd", "/b/13/../files/x.qcow2", true, "/b/files/slink/a.hdd", "/b/files/x.qcow2"},
		{"relative, saved through a symlink before ..", "/b/files/dlink/../saved/a.hdd", "../x.qcow2", false, "/b/elsewhere/saved/a.hdd", "/b/elsewhere/x.qcow2"},
		{"absolute, saved through a symlink before ..", "/b/files/dlink/../saved/a.hdd", "/b/13/../files/x.qcow2", true, "/b/elsewhere/saved/a.hdd", "/b/files/x.qcow2"},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			image, stored := b(c.image), b(c.stored)
			// QEMU reports a relative name joined to the directory of the image
			if i := strings.IndexAny(stored, ":/"); stored != "" && !filepath.IsAbs(stored) && (i < 0 || stored[i] == '/') {
				stored = image[:strings.LastIndexByte(image, '/')+1] + stored
			}

			want := stored
			if c.wantImage != "" {
				var err error
				if want, err = backingName(b(c.wantImage), b(c.wantBacking), c.abs); err != nil {
					t.Fatal(err)
				}
			}

			got, err := savedDiskBacking(image, stored, c.abs)
			if err != nil {
				t.Fatal(err)
			}
			if got != want {
				t.Errorf("savedDiskBacking(%q, %q, %v) = %q, want %q", image, stored, c.abs, got, want)
			}
		})
	}
}

// TestCreateSaveTarget makes the image chain that "vm save" makes, then removes
// the VM instance directory as "vm flush" does.
func TestCreateSaveTarget(t *testing.T) {
	if _, err := exec.LookPath("qemu-img"); err != nil {
		t.Skip("qemu-img not found")
	}

	for _, abs := range []bool{false, true} {
		name := "relative"
		if abs {
			name = "absolute"
		}

		t.Run(name, func(t *testing.T) {
			setDiskFlags(t, abs)

			base := absTempDir(t)
			files := filepath.Join(base, "files")
			*f_iomBase = files
			data := filepath.Join(files, "live", "data.qcow2")
			instance := filepath.Join(base, "13")
			overlay := filepath.Join(instance, "disk-0.qcow2")
			saved := filepath.Join(files, "saved", "c2.hdd")
			for _, d := range []string{filepath.Dir(data), instance, filepath.Dir(saved)} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}

			qemuImg(t, "create", "-f", "qcow2", data, "1M")
			qemuImg(t, "create", "-f", "qcow2", "-b", "../files/live/data.qcow2", "-F", "qcow2", overlay)
			// the backing file name that QEMU reports for the overlay
			dev := saveDevice{
				Device:        "ide0-hd1",
				Format:        "qcow2",
				VirtualSize:   1 << 20,
				Backing:       instance + "/../files/live/data.qcow2",
				BackingFormat: "qcow2",
			}

			if err := createSaveTarget(dev, saved); err != nil {
				t.Fatal(err)
			}

			if err := os.RemoveAll(instance); err != nil {
				t.Fatal(err)
			}

			if out, err := exec.Command("qemu-img", "info", "--backing-chain", saved).CombinedOutput(); err != nil {
				t.Fatalf("saved disk is not usable without the instance directory: %v\n%s", err, out)
			}

			want := "../live/data.qcow2"
			if abs {
				want = data
			}
			info, err := diskInfo(saved)
			if err != nil {
				t.Fatal(err)
			}
			if info.BackingFile != want || info.Format != "qcow2" || info.VirtualSize != 1<<20 {
				t.Errorf("saved disk = %q, %v, %v, want %q, qcow2, %v", info.BackingFile, info.Format, info.VirtualSize, want, 1<<20)
			}
		})
	}

	t.Run("relative, colon in the backing name", func(t *testing.T) {
		setDiskFlags(t, false)

		base := absTempDir(t)
		saved := filepath.Join(base, "files", "saved", "c2.hdd")
		*f_iomBase = filepath.Join(base, "files")
		data := filepath.Join(filepath.Dir(saved), "ubuntu:22.04.qcow2")
		instance := filepath.Join(base, "13")
		for _, d := range []string{filepath.Dir(saved), instance} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}

		qemuImg(t, "create", "-f", "qcow2", data, "1M")
		dev := saveDevice{
			Format:        "qcow2",
			VirtualSize:   1 << 20,
			Backing:       instance + "/../files/saved/ubuntu:22.04.qcow2",
			BackingFormat: "qcow2",
		}

		if err := createSaveTarget(dev, saved); err != nil {
			t.Fatal(err)
		}

		if err := os.RemoveAll(instance); err != nil {
			t.Fatal(err)
		}

		if out, err := exec.Command("qemu-img", "info", "--backing-chain", saved).CombinedOutput(); err != nil {
			t.Fatalf("saved disk is not usable: %v\n%s", err, out)
		}

		info, err := diskInfo(saved)
		if err != nil {
			t.Fatal(err)
		}
		if want := "./ubuntu:22.04.qcow2"; info.BackingFile != want {
			t.Errorf("backing file = %q, want %q", info.BackingFile, want)
		}
	})

	t.Run("no backing file", func(t *testing.T) {
		setDiskFlags(t, false)

		saved := filepath.Join(t.TempDir(), "c2.hdd")
		if err := createSaveTarget(saveDevice{Format: "qcow2", VirtualSize: 2 << 20}, saved); err != nil {
			t.Fatal(err)
		}

		info, err := diskInfo(saved)
		if err != nil {
			t.Fatal(err)
		}
		if info.BackingFile != "" || info.Format != "qcow2" || info.VirtualSize != 2<<20 {
			t.Errorf("saved disk = %q, %v, %v, want no backing file, qcow2, %v", info.BackingFile, info.Format, info.VirtualSize, 2<<20)
		}
	})
}

// TestCreateSaveTargetRelativeName gives createSaveTarget a backing file name
// that is relative to the current directory, as QEMU reports it when minimega
// uses a relative base path.
func TestCreateSaveTargetRelativeName(t *testing.T) {
	if _, err := exec.LookPath("qemu-img"); err != nil {
		t.Skip("qemu-img not found")
	}

	setDiskFlags(t, false)

	base := absTempDir(t)
	*f_iomBase = filepath.Join(base, "files")
	data := filepath.Join(base, "files", "live", "data.qcow2")
	instance := filepath.Join(base, "13")
	saved := filepath.Join(base, "files", "saved", "c2.hdd")
	for _, d := range []string{filepath.Dir(data), instance, filepath.Dir(saved)} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	qemuImg(t, "create", "-f", "qcow2", data, "1M")

	t.Chdir(base)

	dev := saveDevice{
		Format:        "qcow2",
		VirtualSize:   1 << 20,
		Backing:       "13/../files/live/data.qcow2",
		BackingFormat: "qcow2",
	}
	if err := createSaveTarget(dev, saved); err != nil {
		t.Fatal(err)
	}

	info, err := diskInfo(saved)
	if err != nil {
		t.Fatal(err)
	}
	if want := "../live/data.qcow2"; info.BackingFile != want {
		t.Errorf("backing file = %q, want %q", info.BackingFile, want)
	}
}

// TestCreateSaveTargetSymlinks puts a symlink where a clean path names another
// image than QEMU opens. Each wrong image is 2M and the backing file of the
// saved disk is 1M.
func TestCreateSaveTargetSymlinks(t *testing.T) {
	if _, err := exec.LookPath("qemu-img"); err != nil {
		t.Skip("qemu-img not found")
	}

	cases := []struct {
		name  string
		abs   bool
		dirs  []string
		links map[string]string
		// paths relative to the base; stored starts at the instance directory
		data, wrong, stored, saved string
	}{
		{
			name:   "symlink before .. in the backing name",
			dirs:   []string{"other/deep", "files/saved"},
			links:  map[string]string{"files/link": "../other/deep"},
			data:   "other/data.qcow2",
			wrong:  "files/data.qcow2",
			stored: "$i/../files/link/../data.qcow2",
			saved:  "files/saved/c2.hdd",
		},
		{
			name:   "symlinked save directory",
			dirs:   []string{"files/live", "elsewhere/saved", "elsewhere/live"},
			links:  map[string]string{"files/saved": "../elsewhere/saved"},
			data:   "files/live/data.qcow2",
			wrong:  "elsewhere/live/data.qcow2",
			stored: "$i/../files/live/data.qcow2",
			saved:  "files/saved/c2.hdd",
		},
		{
			name:   "symlink before .. in the saved disk path",
			dirs:   []string{"files/live", "files/saved", "elsewhere/deep", "elsewhere/saved"},
			links:  map[string]string{"files/dlink": "../elsewhere/deep"},
			data:   "files/live/data.qcow2",
			wrong:  "files/saved/c2.hdd",
			stored: "$i/../files/live/data.qcow2",
			saved:  "files/dlink/../saved/c2.hdd",
		},
	}

	for _, c := range cases {
		for _, abs := range []bool{false, true} {
			name := c.name + ", relative"
			if abs {
				name = c.name + ", absolute"
			}

			t.Run(name, func(t *testing.T) {
				setDiskFlags(t, abs)

				base := absTempDir(t)
				*f_iomBase = filepath.Join(base, "files")
				instance := filepath.Join(base, "13")
				for _, d := range append([]string{"13"}, c.dirs...) {
					if err := os.MkdirAll(filepath.Join(base, d), 0o755); err != nil {
						t.Fatal(err)
					}
				}
				for link, target := range c.links {
					if err := os.Symlink(target, filepath.Join(base, link)); err != nil {
						t.Fatal(err)
					}
				}

				qemuImg(t, "create", "-f", "qcow2", filepath.Join(base, c.data), "1M")
				qemuImg(t, "create", "-f", "qcow2", filepath.Join(base, c.wrong), "2M")
				saved := base + "/" + c.saved
				dev := saveDevice{
					Format:        "qcow2",
					VirtualSize:   1 << 20,
					Backing:       strings.ReplaceAll(c.stored, "$i", instance),
					BackingFormat: "qcow2",
				}

				if err := createSaveTarget(dev, saved); err != nil {
					t.Fatal(err)
				}
				if err := os.RemoveAll(instance); err != nil {
					t.Fatal(err)
				}

				if got := backingSize(t, saved); got != 1<<20 {
					t.Errorf("backing file of the saved disk has size %d, want %d", got, 1<<20)
				}
			})
		}
	}
}

// backingSize returns the virtual size of the backing file that QEMU opens for
// image.
func backingSize(t *testing.T, image string) int64 {
	t.Helper()

	out, err := exec.Command("qemu-img", "info", "--backing-chain", "--output=json", image).Output()
	if err != nil {
		t.Fatalf("saved disk is not usable: %v", err)
	}

	var chain []struct {
		Size int64 `json:"virtual-size"`
	}
	if err := json.Unmarshal(out, &chain); err != nil {
		t.Fatal(err)
	}
	if len(chain) < 2 {
		t.Fatalf("saved disk has no backing file: %s", out)
	}

	return chain[1].Size
}

// absTempDir returns t.TempDir() as an absolute path. A relative TMPDIR gives
// a relative path, which does not stay valid after a change of directory or as
// a backing file name, which QEMU reads relative to the image.
func absTempDir(t *testing.T) string {
	t.Helper()

	dir, err := filepath.Abs(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	return dir
}

func setDiskFlags(t *testing.T, abs bool) {
	t.Helper()

	oldAbs, oldBase := *f_absSnapshot, *f_iomBase
	t.Cleanup(func() {
		*f_absSnapshot, *f_iomBase = oldAbs, oldBase
	})

	*f_absSnapshot = abs
}

func qemuImg(t *testing.T, args ...string) {
	t.Helper()

	if out, err := exec.Command("qemu-img", args...).CombinedOutput(); err != nil {
		t.Fatalf("qemu-img %v: %v\n%s", args, err, out)
	}
}
