// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/internal/testenv"
	"github.com/sandia-minimega/minimega/v2/internal/vmconfig"
)

// initrdPrograms are the programs that pack an initrd.
var initrdPrograms = []string{"bash", "cp", "cat", "cpio", "find", "gzip"}

// cpio returns the output of cpio with args for an initrd.
func cpio(t *testing.T, initrd string, args ...string) string {
	t.Helper()

	args = append([]string{"-c", `set -o pipefail; gzip -dc "$0" | cpio --quiet "$@"`, initrd}, args...)
	out, err := exec.Command("bash", args...).Output()
	if err != nil {
		t.Fatalf("%v is not an initrd: %v", initrd, err)
	}

	return string(out)
}

// packed returns the names in an initrd, in order.
func packed(t *testing.T, initrd string) []string {
	t.Helper()

	names := strings.Fields(cpio(t, initrd, "-t"))
	slices.Sort(names)

	return names
}

// Bug: the shell read the paths as part of its script, so a space or a
// semicolon in one of them broke the build or ran a command.
//
// Bug: / of the image had the mode 0700 of the build directory.
func TestBuildTargets(t *testing.T) {
	testenv.RequireCommands(t, initrdPrograms...)

	const odd = "a b;$(touch ran)'\""
	build, dir := filepath.Join(t.TempDir(), "-"+odd), filepath.Join(t.TempDir(), odd)
	writeFile(t, filepath.Join(build, "boot", "vmlinuz-6.1"), "kernel", 0o644)
	const binary = "\xff\x00070701\n070701\n\xc3"
	writeFile(t, filepath.Join(build, "etc", "f"), binary, 0o640)
	tmp := t.TempDir()
	if err := errors.Join(os.Mkdir(dir, 0o755), os.Chmod(build, 0o700)); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	t.Setenv("TMPDIR", tmp)

	tests := []struct {
		name, target, want string
	}{
		{"name of the config", "", "vm"},
		{"-O", odd, odd},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setFlag(t, f_target, tt.target)
			if err := BuildTargets(build, vmconfig.Config{Path: "configs/vm.conf"}); err != nil {
				t.Fatal(err)
			}

			if got := readFile(t, tt.want+".kernel"); got != "kernel" {
				t.Errorf("kernel = %q, want %q", got, "kernel")
			}
			want := []string{".", "boot", "boot/vmlinuz-6.1", "etc", "etc/f"}
			if diff := cmp.Diff(want, packed(t, tt.want+".initrd")); diff != "" {
				t.Errorf("initrd (-want +got):\n%s", diff)
			}

			if got := cpio(t, tt.want+".initrd", "-i", "--to-stdout", "etc/f"); got != binary {
				t.Errorf("file of the image = %q, want %q", got, binary)
			}
			for name, want := range map[string]string{".": "drwxr-xr-x ", "etc/f": "-rw-r----- "} {
				if got := cpio(t, tt.want+".initrd", "-tv", name); !strings.HasPrefix(got, want) {
					t.Errorf("mode of %v: %q, want %q", name, got, want)
				}
			}
		})
	}

	// one kernel and one initrd for each test
	if got, err := os.ReadDir(dir); len(got) != 4 || err != nil {
		t.Errorf("files after the builds: %v, %v, want 4", got, err)
	}
	if got, err := os.ReadDir(tmp); len(got) != 0 || err != nil {
		t.Errorf("temporary files after the builds: %v, %v, want none", got, err)
	}
}

// Bug: vmbetter only checked the result of the last command, so a build with
// no initrd, or a partial one, succeeded. With -2 and a directory that does
// not exist, it took the kernel of the current directory.
func TestBuildTargetsErrors(t *testing.T) {
	testenv.RequireCommands(t, initrdPrograms...)

	path := os.Getenv("PATH")
	for _, name := range []string{"cd", "find", "cpio", "cat", "gzip", "cp"} {
		t.Run(name, func(t *testing.T) {
			build, dir := t.TempDir(), t.TempDir()
			writeFile(t, filepath.Join(build, "boot", "vmlinuz"), "kernel", 0o644)
			writeFile(t, filepath.Join(dir, "boot", "vmlinuz"), "kernel of the host", 0o644)
			t.Chdir(dir)
			if name == "cd" {
				build = filepath.Join(dir, "none")
			} else {
				fakePrograms(t, map[string]string{name: `echo "no luck" >&2; exit 1`})
				t.Setenv("PATH", os.Getenv("PATH")+":"+path)
			}

			err := BuildTargets(build, vmconfig.Config{Path: "vm.conf"})
			if err == nil || !strings.HasPrefix(err.Error(), "cpio: exit status ") {
				t.Errorf("error %v, want an exit status", err)
			}
			if _, err := os.Stat("vm.kernel"); err == nil && name != "cp" {
				t.Error("there is a kernel, but no initrd")
			}
		})
	}
}

// Bug: a build with more than one kernel failed at its end. Ubuntu has links to
// its kernels in /boot, so it always has more than one.
func TestBuildTargetsKernels(t *testing.T) {
	testenv.RequireCommands(t, initrdPrograms...)

	tests := []struct {
		name  string
		files []string
		links map[string]string
		want  string
	}{
		{"links of Ubuntu", []string{"vmlinuz-6.8", "vmlinuz-6.9"},
			map[string]string{"vmlinuz": "vmlinuz-6.9", "vmlinuz.old": "vmlinuz-6.8"}, "vmlinuz-6.9"},
		{"two kernels", []string{"vmlinuz-6.8", "vmlinuz-6.9"}, nil, "vmlinuz-6.8"},
		{"no kernel", []string{"config-6.8"}, nil, ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			build := t.TempDir()
			for _, name := range tt.files {
				writeFile(t, filepath.Join(build, "boot", name), name, 0o644)
			}
			for name, target := range tt.links {
				linkFile(t, target, filepath.Join(build, "boot", name))
			}
			t.Chdir(t.TempDir())

			err := BuildTargets(build, vmconfig.Config{Path: "vm.conf"})
			if tt.want == "" {
				if err == nil {
					t.Error("no error for a build with no kernel")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := readFile(t, "vm.kernel"); got != tt.want {
				t.Errorf("kernel %q, want %q", got, tt.want)
			}
		})
	}
}

// newISOTest returns a build directory for BuildISO, whose programs are fakes.
// fail is a shell pattern for the command lines that fail.
func newISOTest(t *testing.T, fail string) (build string, calls func() []string) {
	t.Helper()

	build = t.TempDir()
	for _, name := range []string{"vmlinuz-6.1", "vmlinuz-6.2", "initrd.img-6.1", "initrd.img-6.2"} {
		writeFile(t, filepath.Join(build, "boot", name), name, 0o644)
	}
	isolinux := t.TempDir()
	for _, name := range []string{"isolinux.bin", "isolinux.cfg"} {
		writeFile(t, filepath.Join(isolinux, name), name, 0o644)
	}
	setFlag(t, f_isolinux, isolinux)
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("TMPDIR", dir)
	t.Setenv("FAIL", fail)

	const failing = `case "${0##*/} $*" in $FAIL) echo "no luck" >&2; exit 3 ;; esac` + "\n"
	return build, fakePrograms(t, map[string]string{
		"cp":         failing + `/bin/cp "$@"`,
		"mksquashfs": failing + `folder=$1 out=$2; shift 2; echo "$folder $*" > "$out"`,
		"genisoimage": failing + `while [ "$1" != -output ]; do shift; done
			/bin/cp -r "$3" "$2"`,
	})
}

// Bug: -O with an absolute path, and -iso with a folder in -O, always failed.
func TestTargetPaths(t *testing.T) {
	out := t.TempDir()
	c := vmconfig.Config{Path: "vm.conf"}
	built := func(t *testing.T, err error, names ...string) {
		t.Helper()
		if err != nil {
			t.Error(err)
		}
		for _, name := range names {
			if _, err := os.Stat(filepath.Join(out, name)); err != nil {
				t.Error(err)
			}
		}
	}

	t.Run("initrd", func(t *testing.T) {
		testenv.RequireCommands(t, initrdPrograms...)
		build := t.TempDir()
		writeFile(t, filepath.Join(build, "boot", "vmlinuz"), "", 0o644)
		setFlag(t, f_target, filepath.Join(out, "vm"))
		built(t, BuildTargets(build, c), "vm.initrd", "vm.kernel")
	})
	t.Run("disk", func(t *testing.T) {
		d := newDiskTest(t, "")
		setFlag(t, f_target, filepath.Join(out, "vm"))
		built(t, BuildDisk(d.build, c), "vm.qcow2")
	})
	t.Run("iso", func(t *testing.T) {
		build, _ := newISOTest(t, "")
		setFlag(t, f_target, filepath.Join(out, "vm"))
		built(t, BuildISO(build, c), "vm.iso")
	})
}

// Bug: a failed build of an ISO left its temporary folder, which has the whole
// filesystem of the image.
func TestBuildISOCleanup(t *testing.T) {
	tests := []struct {
		fail, want string
	}{
		{"cp */vmlinuz", "cp: exit status 3: no luck"},
		{"cp */initrd", "cp: exit status 3: no luck"},
		{"cp */isolinux.cfg *", "cp: exit status 3: no luck"},
		{"mksquashfs *", "mksquashfs: exit status 3: no luck"},
		{"genisoimage *", "genisoimage: exit status 3: no luck"},
		{"no kernel", "couldn't find kernel: no boot/vmlinu* in the image"},
		{"no initrd", "couldn't find initrd: no boot/initrd* in the image"},
	}

	for _, tt := range tests {
		t.Run(tt.fail, func(t *testing.T) {
			build, _ := newISOTest(t, tt.fail)
			if name, ok := strings.CutPrefix(tt.fail, "no "); ok {
				files, err := filepath.Glob(filepath.Join(build, "boot", map[string]string{"kernel": "vmlinuz*", "initrd": "initrd*"}[name]))
				if err != nil {
					t.Fatal(err)
				}
				for _, f := range files {
					if err := os.Remove(f); err != nil {
						t.Fatal(err)
					}
				}
			}

			if err := BuildISO(build, vmconfig.Config{Path: "vm.conf"}); err == nil || err.Error() != tt.want {
				t.Errorf("error %v, want %q", err, tt.want)
			}
			if got, err := os.ReadDir("."); len(got) != 0 || err != nil {
				t.Errorf("files after the build: %v, %v, want none", got, err)
			}
		})
	}
}

// Bug: the volume ID of an ISO had double quotes in it.
func TestBuildISO(t *testing.T) {
	build, calls := newISOTest(t, "")

	if err := BuildISO(build, vmconfig.Config{Path: "configs/vm.conf"}); err != nil {
		t.Fatal(err)
	}

	got := calls()
	const options = "genisoimage -rational-rock -volid Minimega -cache-inodes -joliet -full-iso9660-filenames " +
		"-b isolinux/isolinux.bin -c isolinux/boot.cat -no-emul-boot -boot-load-size 4 -boot-info-table -output vm.iso "
	if last := got[len(got)-1]; !strings.HasPrefix(last, options) {
		t.Errorf("last program %q, want %q", last, options)
	}
	for name, want := range map[string]string{
		"live/vmlinuz":             "vmlinuz-6.1",
		"live/initrd":              "initrd.img-6.1",
		"live/filesystem.squashfs": build + " -root-mode 0755 -e boot\n",
		"isolinux/isolinux.bin":    "isolinux.bin",
		"isolinux/isolinux.cfg":    "isolinux.cfg",
	} {
		if got := readFile(t, filepath.Join("vm.iso", name)); got != want {
			t.Errorf("%v of the ISO = %q, want %q", name, got, want)
		}
	}
	if files, err := os.ReadDir("."); len(files) != 1 || err != nil {
		t.Errorf("files after the build: %v, %v, want the ISO", files, err)
	}
}
