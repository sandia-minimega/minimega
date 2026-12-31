// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bytes"
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// mainEnv makes TestMainHelper run main in place of the tests.
const mainEnv = "MM_TEST_MAIN"

// mainWait bounds the start of a process that runs main.
const mainWait = 30 * time.Second

// TestMainHelper is the process that mainProcess returns: vmbetter with the
// arguments after "--". In a normal run it does nothing.
func TestMainHelper(t *testing.T) {
	if os.Getenv(mainEnv) != "1" {
		return
	}

	// main adds its own loggers
	log.DelLogger("stderr")
	os.Args = append([]string{"vmbetter"}, os.Args[slices.Index(os.Args, "--")+1:]...)
	main()
	os.Exit(0)
}

// mainProc is a process that runs main.
type mainProc struct {
	*exec.Cmd
	stdout, stderr bytes.Buffer
}

// mainProcess returns a process, not started, that runs main with args in the
// folder dir. Its temporary folder is dir too.
func mainProcess(t *testing.T, dir string, args ...string) *mainProc {
	t.Helper()

	p := &mainProc{}
	p.Cmd = exec.CommandContext(t.Context(), os.Args[0], append([]string{"-test.run=^TestMainHelper$", "--"}, args...)...)
	p.Dir = dir
	// a race build waits 1 s before it exits
	p.Env = append(os.Environ(), mainEnv+"=1", "TMPDIR="+dir, "GORACE=atexit_sleep_ms=0")
	if cover := flag.Lookup("test.gocoverdir").Value.String(); cover != "" {
		p.Env = append(p.Env, "GOCOVERDIR="+cover)
	}
	p.Stdout, p.Stderr = &p.stdout, &p.stderr

	return p
}

// end runs p to its end, and checks its exit status and its error output.
func (p *mainProc) end(t *testing.T, status int, stderr string) {
	t.Helper()

	if err := p.Start(); err != nil {
		t.Fatal(err)
	}
	p.wait(t, status, stderr)
}

// wait waits for the end of p, and does the checks of end.
func (p *mainProc) wait(t *testing.T, status int, stderr string) {
	t.Helper()

	err := p.Wait()
	if got := p.ProcessState.ExitCode(); got != status {
		t.Errorf("exit status %d, want %d: %v", got, status, err)
	}
	if got := p.stderr.String(); !strings.Contains(got, stderr) || stderr == "" && got != "" {
		t.Errorf("stderr = %q, want %q", got, stderr)
	}
}

// Bug: vmbetter copied a folder of the first parent, which has no overlay, in
// place of the missing overlay of the second one, and the build was a success.
func TestMainOverlayOfParent(t *testing.T) {
	dir := t.TempDir()
	for name, text := range map[string]string{
		"vm.conf":      `parents = "a/a.conf b/b.conf"` + "\n" + `overlay = "ov"`,
		"a/a.conf":     `packages = "vim"`,
		"a/files/of_a": "",
		"b/b.conf":     `overlay = "gone/files"`,
		"ov/f":         "",
	} {
		writeFile(t, filepath.Join(dir, name), text, 0o644)
	}
	fakePrograms(t, map[string]string{"debootstrap": "", "cp": `exec /bin/cp "$@"`})

	mainProcess(t, dir, "-1", "vm.conf").end(t, 1, "b/gone/files")

	if _, err := os.Stat(filepath.Join(dir, "vm_stage1")); !os.IsNotExist(err) {
		t.Errorf("the stage 1 folder: %v, want none", err)
	}
}

// newSignalTest returns a directory for "vmbetter -2 stage1 vm.conf", whose
// postbuild creates "ready", waits for "end", and creates "ended" on SIGTERM.
func newSignalTest(t *testing.T) (dir string, calls func() []string) {
	t.Helper()

	dir = t.TempDir()
	writeFile(t, filepath.Join(dir, "vm.conf"), `postbuild = "true"`, 0o644)
	writeFile(t, filepath.Join(dir, "stage1", "tmp", "f"), "", 0o644)

	return dir, fakePrograms(t, map[string]string{
		"mount": "", "umount": "", "bash": "", "find": "", "cpio": "", "gzip": "", "cp": "",
		"chroot": `trap ': > ended; exit 1' TERM; : > ready
			i=0; while [ ! -e end ] && [ $i -lt 1000 ]; do /bin/sleep 0.02; i=$((i+1)); echo line >&2; done`,
	})
}

// Bug: a signal killed vmbetter before its cleanup, so /proc and /dev stayed
// mounted in the build directory. After Ctrl-C in "vmbetter 2>&1 | tee log",
// the signal is SIGPIPE.
func TestMainSignals(t *testing.T) {
	tests := []struct {
		name   string
		signal os.Signal // none: the output closes
	}{
		{"SIGINT", os.Interrupt},
		{"SIGTERM", syscall.SIGTERM},
		{"SIGHUP", syscall.SIGHUP},
		{"closed output", nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir, calls := newSignalTest(t)

			p := mainProcess(t, dir, "-2", "stage1", "vm.conf")
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			if tt.signal == nil {
				p.Stderr = w
			}
			if err := p.Start(); err != nil {
				t.Fatal(err)
			}
			w.Close()
			polltest.UntilWithin(t, "the postbuild runs", mainWait, func() bool { return exists(filepath.Join(dir, "ready")) })
			r.Close()
			if tt.signal != nil {
				if err := p.Process.Signal(tt.signal); err != nil {
					t.Fatal(err)
				}
			}
			p.wait(t, 1, map[bool]string{true: "stopped by a signal"}[tt.signal != nil])

			want := []string{
				"mount -t proc none stage1/proc",
				"mount -o bind /dev stage1/dev",
				"mount --make-private stage1/dev",
				"chroot stage1 /bin/bash /tmp/postbuild.bash",
				"umount stage1/dev",
				"umount stage1/proc",
			}
			if diff := cmp.Diff(want, calls()); diff != "" {
				t.Errorf("programs (-want +got):\n%s", diff)
			}
			// debootstrap needs the time to unmount its mounts
			if !exists(filepath.Join(dir, "ended")) {
				t.Error("the postbuild had no time for its cleanup")
			}
		})
	}
}

// Bug: a second Ctrl-C also ended umount, so /dev of the host stayed mounted in the
// build directory.
func TestMainSignalAgain(t *testing.T) {
	dir, _ := newSignalTest(t)
	path := os.Getenv("PATH")
	fakePrograms(t, map[string]string{"umount": `: > umount.ready
		i=0; while [ ! -e umount.end ] && [ $i -lt 1000 ]; do /bin/sleep 0.02; i=$((i+1)); done; echo "$1" >> unmounted`})
	t.Setenv("PATH", os.Getenv("PATH")+":"+path)

	p := mainProcess(t, dir, "-2", "stage1", "vm.conf")
	p.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := p.Start(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"ready", "umount.ready"} {
		polltest.UntilWithin(t, name, mainWait, func() bool { return exists(filepath.Join(dir, name)) })
		if err := syscall.Kill(-p.Process.Pid, syscall.SIGINT); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, filepath.Join(dir, "umount.end"), "", 0o644)
	p.wait(t, 1, "stopped by a signal")

	if got, want := readFile(t, filepath.Join(dir, "unmounted")), "stage1/dev\nstage1/proc\n"; got != want {
		t.Errorf("unmounted %q, want %q", got, want)
	}
}

// A signal that vmbetter ignores from its start, as with nohup, does not stop it.
func TestMainIgnoredSignals(t *testing.T) {
	dir, calls := newSignalTest(t)

	p := mainProcess(t, dir, "-2", "stage1", "vm.conf")
	p.Args = append([]string{"sh", "-c", `trap "" HUP INT; exec "$@"`, "sh"}, p.Args...)
	p.Path = "/bin/sh"
	if err := p.Start(); err != nil {
		t.Fatal(err)
	}
	polltest.UntilWithin(t, "the postbuild runs", mainWait, func() bool { return exists(filepath.Join(dir, "ready")) })
	for _, s := range []os.Signal{syscall.SIGHUP, os.Interrupt} {
		if err := p.Process.Signal(s); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, filepath.Join(dir, "end"), "", 0o644)
	p.wait(t, 0, "not found") // the programs of the other outputs

	got := calls()
	if want := "bash -c set -euo pipefail"; got[len(got)-1] != want {
		t.Errorf("last program %q, want %q", got[len(got)-1], want)
	}
}
