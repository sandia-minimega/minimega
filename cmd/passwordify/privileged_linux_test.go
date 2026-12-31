// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/sandia-minimega/minimega/v2/internal/testenv"
)

// Bug: passwordify could not replace a destination that is a mount point, as
// with "docker run -v $PWD/out.gz:/out.gz".
func TestMainMountedDestination(t *testing.T) {
	testenv.RequirePrivileged(t, "bash", "cpio", "find", "gzip", "mount", "sh", "zcat")
	fakeChroot(t)

	for name, script := range map[string]string{
		"mounted file":                       `mount --bind real folder/out`,
		"mounted file in a read-only folder": `mount -t tmpfs none folder && : > folder/out && mount --bind real folder/out && mount -o remount,ro folder`,
	} {
		t.Run(name, func(t *testing.T) {
			tmp, dir := tempFolder(t), t.TempDir()
			for path, text := range map[string]string{"real": strings.Repeat("old", 10_000), "folder/out": ""} {
				path = filepath.Join(dir, path)
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(text), 0o640); err != nil {
					t.Fatal(err)
				}
			}

			cmd := mainProcess(0, "-passwordless=false", writeArchive(t, cpioEntry("etc", "", 0o40755)), "folder/out")
			cmd.Args = append([]string{"sh", "-c", "{ " + script + `; } || exit 99; exec "$@"`, "sh"}, cmd.Args...)
			cmd.Path = "/bin/sh"
			cmd.Dir = dir
			cmd.Stdin = strings.NewReader("s3cret\n")
			cmd.SysProcAttr = &syscall.SysProcAttr{Unshareflags: syscall.CLONE_NEWNS}
			if output, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%v: %s", err, output)
			}

			real := filepath.Join(dir, "real")
			if err := unpack(real, t.TempDir()); err != nil {
				t.Error(err)
			}
			if info, err := os.Stat(real); err != nil || info.Mode() != 0o640 {
				t.Errorf("the image: %v, %v, want the mode 0640", info, err)
			}
			if files, err := os.ReadDir(filepath.Join(dir, "folder")); err != nil || len(files) != 1 {
				t.Errorf("files in the folder: %v, %v, want 1", files, err)
			}
			wantEmpty(t, tmp)
		})
	}
}

// Bug: on a full disk, a destination that is a link, or that has a second hard link, kept
// only a part of the new image, and nothing of the old one.
func TestReplaceFileFullDisk(t *testing.T) {
	testenv.RequirePrivileged(t)

	for _, name := range []string{"file", "link", "hard link"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if err := syscall.Mount("tmpfs", dir, "tmpfs", 0, "size=64k"); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := syscall.Unmount(dir, syscall.MNT_DETACH); err != nil {
					t.Error(err)
				}
			})

			old := strings.Repeat("old", 2_000)
			target, out := filepath.Join(dir, "target"), filepath.Join(dir, "out")
			var err error
			switch name {
			case "file":
				out = target
			case "link":
				err = os.Symlink("target", out)
			}
			if err := errors.Join(err, os.WriteFile(target, []byte(old), 0o600)); err != nil {
				t.Fatal(err)
			}
			if name == "hard link" {
				if err := os.Link(target, out); err != nil {
					t.Fatal(err)
				}
			}

			err = replaceFile(out, func(f *os.File) error {
				_, err := f.WriteString(strings.Repeat("image", 20_000))
				return err
			})
			if !errors.Is(err, syscall.ENOSPC) {
				t.Errorf("replaceFile = %v, want %v", err, syscall.ENOSPC)
			}
			if got, err := os.ReadFile(target); err != nil || string(got) != old {
				t.Errorf("the destination has %d bytes, %v, want the %d old ones", len(got), err, len(old))
			}
		})
	}
}
