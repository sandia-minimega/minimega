// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sandia-minimega/minimega/v2/internal/testenv"
	"github.com/sandia-minimega/minimega/v2/internal/vmconfig"
)

// linkFile makes a link at path that leads to target.
func linkFile(t *testing.T, target, path string) {
	t.Helper()

	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
}

// Bug: cp wrote the file of an overlay through a link of the image, such as
// /etc/localtime, and so changed a file of the host.
func TestOverlayLinks(t *testing.T) {
	testenv.RequireCommands(t, "cp")

	tests := []struct {
		name   string
		link   string // the target of etc/f in the image. {host} is a folder of the host
		linked string // the file in the image that must get the new text
	}{
		{"to a file of the host", "{host}/f", "etc/f"},
		{"to a file of the host, with dots", "../../host/f", "etc/f"},
		{"to a link that leads to the host", "../usr/f", "etc/f"},
		{"to no file", "{host}/none", "etc/f"},
		{"to no file of the image", "../usr/none", "etc/f"},
		{"to a file of the image", "../usr/g", "usr/g"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			host, build, overlay := filepath.Join(root, "host"), filepath.Join(root, "build"), filepath.Join(root, "overlay")
			writeFile(t, filepath.Join(host, "f"), "host", 0o644)
			writeFile(t, filepath.Join(build, "usr", "g"), "image", 0o644)
			linkFile(t, filepath.Join(host, "f"), filepath.Join(build, "usr", "f"))
			linkFile(t, strings.Replace(tt.link, "{host}", host, 1), filepath.Join(build, "etc", "f"))
			// cp follows the links of an overlay
			writeFile(t, filepath.Join(root, "files", "f"), "overlay", 0o644)
			linkFile(t, filepath.Join(root, "files"), filepath.Join(overlay, "etc"))
			writeFile(t, filepath.Join(overlay, "new", "f"), "overlay", 0o644)
			// the build directory can be below a link, such as /tmp
			linkFile(t, build, filepath.Join(root, "link"))

			err := Overlays(filepath.Join(root, "link"), vmconfig.Config{Overlays: []string{overlay}})
			if err != nil {
				t.Fatal(err)
			}

			if got := readFile(t, filepath.Join(host, "f")); got != "host" {
				t.Errorf("the file of the host = %q, want %q", got, "host")
			}
			for _, name := range []string{tt.linked, "new/f"} {
				path := filepath.Join(build, name)
				if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() {
					t.Errorf("%v of the image: %v, %v, want a file", name, info, err)
				}
				if got := readFile(t, path); got != "overlay" {
					t.Errorf("%v of the image = %q, want %q", name, got, "overlay")
				}
			}
		})
	}
}

// Bug: vmbetter wrote the postbuild script through a link of the image, and
// ignored an error.
func TestPostBuildScriptLinks(t *testing.T) {
	tests := []struct {
		name string
		make func(t *testing.T, host, build string)
		want string
	}{
		{"tmp", func(t *testing.T, host, build string) {
			linkFile(t, host, filepath.Join(build, "tmp"))
		}, "path escapes from parent"},
		{"script", func(t *testing.T, host, build string) {
			linkFile(t, filepath.Join(host, "f"), filepath.Join(build, "tmp", "postbuild.bash"))
		}, "path escapes from parent"},
		{"no tmp", func(*testing.T, string, string) {}, "no such file or directory"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			host, build := t.TempDir(), t.TempDir()
			tt.make(t, host, build)
			calls := fakePrograms(t, map[string]string{"mount": "", "umount": "", "chroot": ""})

			err := PostBuildCommands(build, vmconfig.Config{Postbuilds: []string{"true"}})
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error %v, want %q", err, tt.want)
			}
			if got, err := os.ReadDir(host); len(got) != 0 || err != nil {
				t.Errorf("files of the host: %v, %v, want none", got, err)
			}
			if got := strings.Join(calls(), "\n"); strings.Contains(got, "chroot") {
				t.Errorf("vmbetter ran the postbuild:\n%v", got)
			}
		})
	}
}
