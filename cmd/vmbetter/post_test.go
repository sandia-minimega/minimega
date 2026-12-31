// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/internal/vmconfig"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// Bug: a program that is not on PATH ended vmbetter before its cleanup, so
// /proc and /dev stayed mounted in the build directory.
func TestPostBuildNoChroot(t *testing.T) {
	build := t.TempDir()
	writeFile(t, filepath.Join(build, "tmp", "f"), "", 0o644)
	t.Chdir(build)
	calls := fakePrograms(t, map[string]string{"mount": "", "umount": ""})

	err := PostBuildCommands(".", vmconfig.Config{Postbuilds: []string{"true"}})
	if !errors.Is(err, exec.ErrNotFound) {
		t.Errorf("error %v, want %v", err, exec.ErrNotFound)
	}

	want := []string{
		"mount -t proc none proc",
		"mount -o bind /dev dev",
		"mount --make-private dev",
		"umount dev",
		"umount proc",
	}
	if diff := cmp.Diff(want, calls()); diff != "" {
		t.Errorf("programs (-want +got):\n%s", diff)
	}
}

// A mount that fails ends the build, and vmbetter unmounts only what it mounted.
func TestPostBuildErrors(t *testing.T) {
	tests := []struct {
		fail string
		want string // the error
		runs []string
	}{
		{"mount -t *", "mount: exit status 3: no luck", []string{"mount -t proc none proc"}},
		{"mount -o *", "mount: exit status 3: no luck", []string{
			"mount -t proc none proc", "mount -o bind /dev dev", "umount proc",
		}},
		{"mount --make-private *", "mount: exit status 3: no luck", []string{
			"mount -t proc none proc", "mount -o bind /dev dev", "mount --make-private dev", "umount dev", "umount proc",
		}},
		{"chroot *", "postbuild: exit status 3: no luck", []string{
			"mount -t proc none proc", "mount -o bind /dev dev", "mount --make-private dev", "chroot . /bin/bash /tmp/postbuild.bash", "umount dev", "umount proc",
		}},
	}

	for _, tt := range tests {
		t.Run(tt.fail, func(t *testing.T) {
			t.Chdir(t.TempDir())
			writeFile(t, "tmp/f", "", 0o644)
			t.Setenv("FAIL", tt.fail)
			const script = `case "${0##*/} $*" in $FAIL) echo "no luck" >&2; exit 3 ;; esac`
			calls := fakePrograms(t, map[string]string{"mount": script, "umount": script, "chroot": script})

			err := PostBuildCommands(".", vmconfig.Config{Postbuilds: []string{"one", "two"}})
			if err == nil || err.Error() != tt.want {
				t.Errorf("error %v, want %q", err, tt.want)
			}
			if diff := cmp.Diff(tt.runs, calls()); diff != "" {
				t.Errorf("programs (-want +got):\n%s", diff)
			}
		})
	}
}

// Each command of the configs runs in the image, in order, and leaves no script.
// The folder of -2 can have the script of a build that failed.
func TestPostBuildCommands(t *testing.T) {
	build := t.TempDir()
	writeFile(t, filepath.Join(build, "tmp", "f"), "", 0o644)
	writeFile(t, filepath.Join(build, "tmp", "postbuild.bash"), "a command of the build that failed\n", 0o755)
	fakePrograms(t, map[string]string{
		"mount": "", "umount": "",
		"chroot": `[ -x "$1$3" ] || exit 4; while read -r line; do echo "$line"; done < "$1$3"`,
	})
	logged := captureLog(t, log.INFO)

	if err := PostBuildCommands(build, vmconfig.Config{Postbuilds: []string{"a long command\n", "b\n"}}); err != nil {
		t.Fatal(err)
	}

	if diff := cmp.Diff([]string{"INFO postbuild: a long command", "INFO postbuild: b"}, logged()); diff != "" {
		t.Errorf("commands (-want +got):\n%s", diff)
	}
	if left, err := os.ReadDir(filepath.Join(build, "tmp")); len(left) != 1 || err != nil {
		t.Errorf("files in tmp: %v, %v, want 1", left, err)
	}
}
