// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/google/go-cmp/cmp"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// A build stops at the program that fails.
//
// Bug: a failed build left its build directory in /tmp.
func TestRunErrors(t *testing.T) {
	tests := []struct {
		fail    string // the start of the command line that fails
		options map[string]string
		want    string
	}{
		{"debootstrap ", nil, "debootstrap: exit status 3: no luck"},
		{"cp -rvL ", nil, "cp: exit status 3: no luck"},
		{"cp -a ", map[string]string{"1": "true"}, "cp: exit status 3: no luck"},
		{"chroot ", nil, "postbuild: exit status 3: no luck"},
		{"cp -a ", map[string]string{"rootfs": "true"}, "cp: exit status 3: no luck"},
		{"cp -a ", map[string]string{"disk": "true"}, "cp: exit status 3: no luck"},
		{"mksquashfs ", map[string]string{"iso": "true"}, "mksquashfs: exit status 3: no luck"},
		{"chroot ", map[string]string{"2": "stage1"}, "postbuild: exit status 3: no luck"},
	}

	for _, tt := range tests {
		t.Run(tt.fail, func(t *testing.T) {
			tmp := newBuildTest(t)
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
			if left, err := os.ReadDir(tmp); len(left) != 0 || err != nil {
				t.Errorf("temporary files after the build: %v, %v, want none", left, err)
			}
			if !exists("stage1/boot/vmlinuz") {
				t.Error("the folder of -2 is gone")
			}
		})
	}
}

// Bug: vmbetter copied the image with "cp -r" for -1 and -rootfs, so all files
// became owned by root, and su and passwd lost their setuid bit.
//
// Bug: the root directory of the image had mode 0644 or 0700, so a service that
// does not run as root could not open any file.
func TestRunModes(t *testing.T) {
	const setuid = 0o755 | os.ModeSetuid
	tests := []struct {
		option, folder string
		root           os.FileMode
	}{
		{"rootfs", "vm_rootfs", 0o755},
		{"disk", "disk", 0o755},
		{"1", "vm_stage1", 0o755},
	}

	for _, tt := range tests {
		t.Run(tt.option, func(t *testing.T) {
			newBuildTest(t)
			programs := maps.Clone(buildPrograms)
			// the mode of the build directory has no effect on the result
			programs["debootstrap"] = `/bin/cp -a stage1/* "$4"; /bin/chmod 711 "$4"`
			programs["umount"] = `case "$1" in *vmbetter_mount_*) /bin/cp -a "$1" disk && /usr/bin/find "$1" -mindepth 1 -delete ;; esac`
			fakePrograms(t, programs)
			setOptions(t, map[string]string{tt.option: "true"})
			uid := os.Getuid()
			if uid == 0 {
				uid = 1234
			}
			writeFile(t, "stage1/tmp/su", "", 0o755)
			if err := errors.Join(
				os.Chown("stage1/tmp/su", uid, -1),
				os.Chmod("stage1/tmp/su", setuid),
				os.Chmod("stage1/tmp", 0o777|os.ModeSticky),
			); err != nil {
				t.Fatal(err)
			}

			if err := run("small.conf"); err != nil {
				t.Fatal(err)
			}

			folder := strings.Replace(tt.folder, "vm", "small", 1)
			for path, want := range map[string]os.FileMode{"": tt.root, "tmp": 0o777 | os.ModeSticky, "tmp/su": setuid} {
				info, err := os.Stat(filepath.Join(folder, path))
				if err != nil {
					t.Fatal(err)
				}
				if got := info.Mode() &^ os.ModeDir; got != want {
					t.Errorf("mode of /%v = %v, want %v", path, got, want)
				}
				if got := info.Sys().(*syscall.Stat_t).Uid; path == "tmp/su" && int(got) != uid {
					t.Errorf("owner of /%v = %v, want %v", path, got, uid)
				}
			}
		})
	}
}

// Bug: with the umask 077, the build directory had the mode 0700, so a program in the
// chroot that does not run as root could not open any file. Its parent stays closed.
func TestRunUmask(t *testing.T) {
	newBuildTest(t)
	programs := maps.Clone(buildPrograms)
	programs["chroot"] = `[ "$(/usr/bin/stat -c %a "$1/.." "$1" | /usr/bin/tr '\n' ' ')" = "700 755 " ] || exit 9`
	fakePrograms(t, programs)
	old := syscall.Umask(0o077)
	defer syscall.Umask(old)

	if err := run("vm.conf"); err != nil {
		t.Error(err)
	}
}

// With -noclean, the build directory stays, also after a failed build.
func TestRunNoClean(t *testing.T) {
	for name, mksquashfs := range map[string]string{"complete": "", "failed": "exit 1"} {
		t.Run(name, func(t *testing.T) {
			tmp := newBuildTest(t)
			programs := maps.Clone(buildPrograms)
			programs["mksquashfs"] = mksquashfs
			fakePrograms(t, programs)
			setOptions(t, map[string]string{"noclean": "true", "iso": "true"})

			if err := run("small.conf"); (err != nil) != (name == "failed") {
				t.Errorf("error %v", err)
			}

			left, err := filepath.Glob(filepath.Join(tmp, "vmbetter_build_*", "root", "boot", "vmlinuz"))
			if len(left) != 1 || err != nil {
				t.Errorf("kernels in build directories: %v, %v, want 1", left, err)
			}
		})
	}
}

// When vmbetter does not know the mounts, the build directory stays. A complete
// build is still a success, because the image is there.
func TestRunBuildStays(t *testing.T) {
	for name, gzip := range map[string]string{"complete": "exec /bin/cat", "failed": "exit 1"} {
		t.Run(name, func(t *testing.T) {
			tmp := newBuildTest(t)
			programs := maps.Clone(buildPrograms)
			programs["gzip"] = gzip
			fakePrograms(t, programs)
			mountInfo = filepath.Join(tmp, "none")
			logged := captureLog(t, log.ERROR)

			if err := run("small.conf"); (err != nil) != (name == "failed") {
				t.Errorf("error %v", err)
			}

			if got := strings.Join(logged(), "\n"); !strings.Contains(got, "unable to look for mounts, so ") {
				t.Errorf("log = %q, want the reason", got)
			}
			if left, err := os.ReadDir(tmp); len(left) != 1 || err != nil {
				t.Errorf("temporary files: %v, %v, want the build directory", left, err)
			}
			if name == "failed" {
				return
			}
			if got := readFile(t, "small.kernel"); got != "kernel" {
				t.Errorf("kernel = %q, want %q", got, "kernel")
			}
		})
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
