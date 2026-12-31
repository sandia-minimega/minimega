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

	"github.com/google/go-cmp/cmp"
	"pgregory.net/rapid"

	"github.com/sandia-minimega/minimega/v2/internal/vmconfig"
)

// fakeMounts makes mounts the mounts of the host.
func fakeMounts(t *testing.T, mounts ...string) {
	t.Helper()

	old := mountInfo
	t.Cleanup(func() { mountInfo = old })
	mountInfo = filepath.Join(t.TempDir(), "mountinfo")

	writeFile(t, mountInfo, mountLines(mounts), 0o644)
}

// mountLines returns the text of /proc/self/mountinfo with mounts.
func mountLines(mounts []string) string {
	escape := strings.NewReplacer("\t", `\011`, "\n", `\012`, " ", `\040`, `\`, `\134`)

	var b strings.Builder
	for i, m := range mounts {
		fmt.Fprintf(&b, "%d 1 0:5 / %v rw,nosuid shared:2 - devtmpfs udev rw\n", i+20, escape.Replace(m))
	}

	return b.String()
}

// Bug: a failed unmount was only a log line, so vmbetter went on with the files
// of the host in its build directory.
func TestPostBuildBusyMounts(t *testing.T) {
	c := vmconfig.Config{Postbuilds: []string{"true"}}
	const busy = `[ "$1" = -l ]`
	once := []string{"umount B/dev", "umount B/proc"}
	twice := []string{"umount B/dev", "umount -l B/dev", "umount B/proc", "umount -l B/proc"}
	tests := []struct {
		name     string
		umount   string
		mounted  bool // after the first umount
		relative bool // the path of the build directory
		noTable  bool // vmbetter cannot read the mounts
		wantErr  string
		want     []string // the calls of umount
	}{
		{name: "free", want: once},
		{name: "unmounted by a postbuild command", umount: "exit 32", want: once},
		{name: "busy", umount: busy, mounted: true, want: twice},
		{name: "busy in a relative folder", umount: busy, mounted: true, relative: true, want: twice},
		{name: "unknown mounts", umount: busy, noTable: true, want: twice},
		{
			name: "not possible", umount: "exit 32", mounted: true, want: twice,
			wantErr: "B/dev is still mounted: umount: exit status 32\nB/proc is still mounted: umount: exit status 32",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			build := t.TempDir()
			for _, name := range []string{"tmp", "proc", "dev"} {
				writeFile(t, filepath.Join(build, name, "f"), "", 0o644)
			}
			fakeMounts(t)
			if tt.mounted {
				fakeMounts(t, build+"/proc", build+"/dev")
			}
			if tt.noTable {
				mountInfo = filepath.Join(build, "none")
			}
			if tt.relative {
				t.Chdir(filepath.Dir(build))
				build = filepath.Base(build)
			}
			calls := fakePrograms(t, map[string]string{"mount": "", "chroot": "", "umount": tt.umount})

			var got string
			if err := PostBuildCommands(build, c); err != nil {
				got = strings.ReplaceAll(err.Error(), build, "B")
			}

			if got != tt.wantErr {
				t.Errorf("error %q, want %q", got, tt.wantErr)
			}
			all := strings.Split(strings.ReplaceAll(strings.Join(calls(), "\n"), build, "B"), "\n")
			if diff := cmp.Diff(tt.want, all[4:]); diff != "" {
				t.Errorf("programs after the chroot (-want +got):\n%s", diff)
			}
		})
	}
}

// Bug: the removal of the build directory went through its mounts.
func TestRemoveBuild(t *testing.T) {
	root := t.TempDir()
	build := filepath.Join(root, "vmbetter build_1")
	device := filepath.Join(build, "dev", "null")
	link := filepath.Join(root, "link")
	writeFile(t, device, "", 0o644)
	if err := os.Symlink(build, link); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name   string
		path   string
		mounts []string
		want   string
	}{
		{"mount below it", build, []string{"/", build + "/dev"}, "has mounts: "},
		{"mount on it", build, []string{build}, "has mounts: "},
		{"link to it", link, []string{build + "/dev"}, "has mounts: "},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeMounts(t, tt.mounts...)
			if err := removeBuild(tt.path); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error %v, want %q", err, tt.want)
			}
			if _, err := os.Stat(device); err != nil {
				t.Errorf("the file of the mount: %v", err)
			}
		})
	}

	t.Run("no mount table", func(t *testing.T) {
		fakeMounts(t)
		for _, text := range []string{"none", "20 1 0:5 /\n"} {
			writeFile(t, mountInfo, text, 0o644)
			if err := removeBuild(build); err == nil {
				t.Errorf("no error for the mount table %q", text)
			}
		}
		mountInfo = filepath.Join(root, "none")
		if err := removeBuild(build); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("error %v, want %v", err, fs.ErrNotExist)
		}
		if _, err := os.Stat(device); err != nil {
			t.Errorf("the file of the mount: %v", err)
		}
	})

	t.Run("no mounts", func(t *testing.T) {
		fakeMounts(t, "/", root, build+"0/dev", filepath.Join(root, "vmbetter"))
		if err := removeBuild(build); err != nil {
			t.Error(err)
		}
		if _, err := os.Stat(build); !os.IsNotExist(err) {
			t.Errorf("the build directory after its removal: %v", err)
		}
	})
}

// mountsIn finds each mount at or below a folder, whatever its name, and no
// other one.
func TestMountsIn(t *testing.T) {
	root := t.TempDir()
	fakeMounts(t)

	rapid.Check(t, func(t *rapid.T) {
		name := rapid.StringMatching(`[a-c .\\\t\n]{0,3}[a-c]`)
		dir := filepath.Join(root, name.Draw(t, "dir"))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}

		var mounts, want []string
		for range rapid.IntRange(0, 4).Draw(t, "mounts") {
			m := rapid.SampledFrom([]string{"/", root, dir, dir + name.Draw(t, "suffix")}).Draw(t, "base")
			for _, n := range rapid.SliceOfN(name, 0, 2).Draw(t, "below") {
				m = filepath.Join(m, n)
			}
			mounts = append(mounts, m)
			if m == dir || strings.HasPrefix(m, dir+"/") {
				want = append(want, m)
			}
		}
		if err := os.WriteFile(mountInfo, []byte(mountLines(mounts)), 0o644); err != nil {
			t.Fatal(err)
		}

		got, err := mountsIn(dir)
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("mounts in %q (-want +got):\n%s", dir, diff)
		}
	})
}
