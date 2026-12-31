// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// A build stops at the program that fails.
func TestRunErrors(t *testing.T) {
	tests := []struct {
		fail    string // the start of the command line that fails
		options map[string]string
		want    string
	}{
		{"debootstrap ", nil, "debootstrap: exit status 3: no luck"},
		{"cp -rvL ", nil, "cp: exit status 3: no luck"},
		{"cp -r ", map[string]string{"1": "true"}, "cp: exit status 3: no luck"},
		{"chroot ", nil, "postbuild: exit status 3: no luck"},
		{"cp -r ", map[string]string{"rootfs": "true"}, "cp: exit status 3: no luck"},
		{"cp -a ", map[string]string{"disk": "true"}, "cp: exit status 3: no luck"},
		{"mksquashfs ", map[string]string{"iso": "true"}, "mksquashfs: exit status 3: no luck"},
	}

	for _, tt := range tests {
		t.Run(tt.fail, func(t *testing.T) {
			newBuildTest(t)
			scripts := map[string]string{}
			for name, body := range buildPrograms {
				scripts[name] = `case "${0##*/} $*" in "` + tt.fail + `"*) echo "no luck" >&2; exit 3 ;; esac` + "\n" + body
			}
			calls := fakePrograms(t, scripts)
			setOptions(t, tt.options)

			if err := run("vm.conf"); err == nil || err.Error() != tt.want {
				t.Errorf("error %v, want %q", err, tt.want)
			}
			var failed bool
			for _, line := range calls() {
				if failed && !strings.HasPrefix(line, "umount ") && !strings.HasPrefix(line, "qemu-nbd -d ") {
					t.Errorf("vmbetter ran %q after the failure", line)
				}
				failed = failed || strings.HasPrefix(line, tt.fail)
			}
			if !failed {
				t.Errorf("vmbetter did not run %v", tt.fail)
			}
		})
	}
}

// With -noclean, the build directory stays.
func TestRunNoClean(t *testing.T) {
	tmp := newBuildTest(t)
	fakePrograms(t, buildPrograms)
	setOptions(t, map[string]string{"noclean": "true"})

	if err := run("small.conf"); err != nil {
		t.Fatal(err)
	}

	left, err := filepath.Glob(filepath.Join(tmp, "vmbetter_build_*", "boot", "vmlinuz"))
	if len(left) != 1 || err != nil {
		t.Errorf("kernels in build directories: %v, %v, want 1", left, err)
	}
}

// When vmbetter does not know the mounts, the build directory stays. The build
// is a success, because the image is there.
func TestRunBuildStays(t *testing.T) {
	tmp := newBuildTest(t)
	fakePrograms(t, buildPrograms)
	mountInfo = filepath.Join(tmp, "none")
	logged := captureLog(t, log.ERROR)

	if err := run("small.conf"); err != nil {
		t.Fatal(err)
	}

	if got := strings.Join(logged(), "\n"); !strings.Contains(got, "unable to look for mounts, so ") {
		t.Errorf("log = %q, want the reason", got)
	}
	if left, err := os.ReadDir(tmp); len(left) != 1 || err != nil {
		t.Errorf("temporary files: %v, %v, want the build directory", left, err)
	}
	if got := readFile(t, "small.kernel"); got != "kernel" {
		t.Errorf("kernel = %q, want %q", got, "kernel")
	}
}

func TestMainOptions(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "vm.conf"), "packages = \"vim\"\n// +build ubuntu\npackages = \"snapd\"", 0o644)

	t.Run("no config", func(t *testing.T) {
		p := mainProcess(t, dir)
		p.end(t, 1, "stop after stage one")
		if got := p.stdout.String(); !strings.Contains(got, "usage: vmbetter [option]... [config]") {
			t.Errorf("stdout = %q, want the usage", got)
		}
	})
	t.Run("dry run", func(t *testing.T) {
		p := mainProcess(t, dir, "-dry-run", "-level", "fatal", "vm.conf")
		p.end(t, 0, "")
		if diff := cmp.Diff("{vm.conf [] [vim] [] [] [debian amd64]}", p.stdout.String()); diff != "" {
			t.Errorf("stdout (-want +got):\n%s", diff)
		}
	})
	t.Run("missing config", func(t *testing.T) {
		mainProcess(t, dir, "none.conf").end(t, 1, "open none.conf: no such file or directory")
	})
}
