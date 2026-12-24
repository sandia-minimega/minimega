// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/internal/testenv"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// Bug: "nuke" ended no QEMU and no dnsmasq when the base folder was a symbolic link.
func TestNukeProcesses(t *testing.T) {
	testenv.RequireCommands(t, "sleep", "kill")

	for _, tc := range []struct {
		name string
		base func(t *testing.T, dir string) string
		link bool
	}{
		{"folder", func(_ *testing.T, dir string) string { return dir }, false},
		{"link", nukeTLink, true},
		{"link with a slash", func(t *testing.T, dir string) string { return nukeTLink(t, dir) + "/" }, true},
		{"link to a link", func(t *testing.T, dir string) string { return nukeTLink(t, nukeTLink(t, dir)) }, true},
		{"link above the folder", func(t *testing.T, dir string) string {
			return filepath.Join(nukeTLink(t, filepath.Dir(dir)), filepath.Base(dir))
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// the warning has the path with no links in it
			top, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			dir := filepath.Join(top, "target")

			var procs []*exec.Cmd
			files := []string{"0/qemu.pid", "dnsmasq_x/dnsmasq.pid"}
			for _, file := range files {
				cmd := exec.Command("sleep", "600")
				if err := cmd.Start(); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { cmd.Process.Kill() })
				procs = append(procs, cmd)

				path := filepath.Join(dir, file)
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				cliTWrite(t, filepath.Dir(path), filepath.Base(path), strconv.Itoa(cmd.Process.Pid)+"\n")
				cliTWrite(t, filepath.Dir(path), "other", "")
			}

			base := tc.base(t, dir)
			logs := nsTLog(t, log.WARN)
			nukeProcesses(base)

			for i, cmd := range procs {
				polltest.Within(t, "the end of the process of "+files[i], func() { cmd.Wait() })
			}
			for _, file := range files {
				// Bug: a later nuke ended the process that had the number then
				if _, err := os.Stat(filepath.Join(dir, file)); !os.IsNotExist(err) {
					t.Errorf("pid file %v: %v, want no file", file, err)
				}
				if _, err := os.Stat(filepath.Join(dir, filepath.Dir(file), "other")); err != nil {
					t.Errorf("a file is gone: %v", err)
				}
			}

			want := ""
			if tc.link {
				want = "base path " + base + " is a symbolic link: nuke follows it to " + dir + ", removes the link and the PID files of the QEMU and dnsmasq processes that ended, and leaves the other files in that folder"
			}
			if got := logs.String(); want == "" && got != "" || !strings.Contains(got, want) || strings.Count(got, "\n") > 1 {
				t.Errorf("warnings = %q, want %q", got, want)
			}
		})
	}
}

// nukeTLink returns a new symbolic link to dir.
func nukeTLink(t *testing.T, dir string) string {
	t.Helper()

	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}

	return link
}

// Bug: "nuke" also read the pid files that a guest sent, so a guest was able to end
// any process of the host.
func TestNukeProcessesOtherFiles(t *testing.T) {
	testenv.RequireCommands(t, "sleep", "kill")

	base := t.TempDir()
	cmd := exec.Command("sleep", "600")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{
		"files/miniccc_responses/1/u/qemu.pid", "files/miniccc_responses/1/u/dnsmasq.pid",
		"0/fs/qemu.pid", "0/dnsmasq.pid", "dnsmasq_x/qemu.pid", "dnsmasq.pid", "namespaces/7/qemu.pid",
	} {
		dir := filepath.Join(base, filepath.Dir(path))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		cliTWrite(t, dir, filepath.Base(path), strconv.Itoa(cmd.Process.Pid)+"\n")
	}

	nukeProcesses(base)

	// the first signal that ends the process is in its exit status
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	cmd.Wait()
	if got := cmd.ProcessState.Sys().(syscall.WaitStatus).Signal(); got != syscall.SIGKILL {
		t.Errorf("nuke ended the process with %v", got)
	}
}

func TestNukeProcessesBadPID(t *testing.T) {
	bin := t.TempDir()
	calls := filepath.Join(bin, "calls")
	nsTTool(t, "kill", `echo "$@" >> `+calls)

	base := t.TempDir()
	for i, pid := range []string{"", "x", "0", "1", "-1", "-5", "12 13"} {
		dir := filepath.Join(base, strconv.Itoa(i))
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		cliTWrite(t, dir, "qemu.pid", pid)
	}

	logs := nsTLog(t, log.WARN)
	nukeProcesses(base)
	if got := strings.Count(logs.String(), "invalid pid in "); got != 7 {
		t.Errorf("%d errors, want 7:\n%s", got, logs)
	}
	if b, err := os.ReadFile(calls); !os.IsNotExist(err) {
		t.Errorf("kill ran with %q, %v", b, err)
	}
}

// nuke does not follow a link below the base folder.
func TestNukeProcessesLinkedFolder(t *testing.T) {
	base, other := t.TempDir(), t.TempDir()
	calls := filepath.Join(other, "calls")
	nsTTool(t, "kill", `echo "$@" >> `+calls)

	for link, name := range map[string]string{"7": "qemu.pid", "dnsmasq_x": "dnsmasq.pid"} {
		// a PID is at most 4194304
		cliTWrite(t, other, name, "4194305")
		if err := os.Symlink(other, filepath.Join(base, link)); err != nil {
			t.Fatal(err)
		}
	}

	nukeProcesses(base)
	for _, name := range []string{"qemu.pid", "dnsmasq.pid"} {
		if _, err := os.Stat(filepath.Join(other, name)); err != nil {
			t.Error(err)
		}
	}
	if b, err := os.ReadFile(calls); !os.IsNotExist(err) {
		t.Errorf("kill ran with %q, %v", b, err)
	}
}

func TestNukeProcessesDanglingLink(t *testing.T) {
	base := nukeTLink(t, filepath.Join(t.TempDir(), "gone"))
	logs := nsTLog(t, log.WARN)

	nukeProcesses(base)
	if got, want := logs.String(), "unable to follow the base path "+base; !strings.Contains(got, want) || strings.Contains(got, "leaves the") {
		t.Errorf("log = %q, want only %q", got, want)
	}
}

// netTShell starts a shell that runs script and then waits for a signal. It returns
// after script.
func netTShell(t *testing.T, script string) *exec.Cmd {
	t.Helper()
	testenv.RequireCommands(t, "sh", "sleep")

	cmd := exec.Command("sh", "-c", script+"; echo up; while :; do sleep 0.01; done")
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cmd.Process.Kill()
		cmd.Wait()
	})
	if _, err := out.Read(make([]byte, 3)); err != nil {
		t.Fatal(err)
	}

	return cmd
}

// The pid file goes when its process is gone already, and stays when it still runs.
func TestNukeProcessesPIDFiles(t *testing.T) {
	testenv.RequireCommands(t, "kill")

	old := nukeWait
	nukeWait = 50 * time.Millisecond
	t.Cleanup(func() { nukeWait = old })

	cmd := netTShell(t, `trap "" TERM`)

	base := t.TempDir()
	// a PID is at most 4194304
	pids := map[string]string{"0": strconv.Itoa(cmd.Process.Pid), "1": "4194305", "2": "x"}
	for id, pid := range pids {
		if err := os.Mkdir(filepath.Join(base, id), 0o755); err != nil {
			t.Fatal(err)
		}
		cliTWrite(t, filepath.Join(base, id), "qemu.pid", pid)
	}

	logs := nsTLog(t, log.WARN)
	nukeProcesses(base)

	for id, want := range map[string]bool{"0": true, "1": false, "2": true} {
		if _, err := os.Stat(filepath.Join(base, id, "qemu.pid")); (err == nil) != want {
			t.Errorf("pid file with %q: %v, want it to stay = %v", pids[id], err, want)
		}
	}
	got := logs.String()
	// Bug: the message said that the file stays, but "nuke" then removes the base folder
	want := "process " + pids["0"] + " still runs (pid file " + filepath.Join(base, "0", "qemu.pid") + ")"
	if !strings.Contains(got, want) || strings.Count(got, "\n") != 2 {
		t.Errorf("log = %q, want %q and the bad pid", got, want)
	}
}

// nuke waits for a process that needs time to end. QEMU and dnsmasq can remove
// their pid files, and that is no error.
func TestNukeProcessesWait(t *testing.T) {
	testenv.RequireCommands(t, "kill", "rm")

	base := t.TempDir()
	pidFile := func(id string) string { return filepath.Join(base, id, "qemu.pid") }
	traps := map[string]string{"0": "sleep 0.2", "1": "rm " + pidFile("1")}
	for id, trap := range traps {
		cmd := netTShell(t, "trap '"+trap+"; exit' TERM")
		if err := os.Mkdir(filepath.Join(base, id), 0o755); err != nil {
			t.Fatal(err)
		}
		cliTWrite(t, filepath.Join(base, id), "qemu.pid", strconv.Itoa(cmd.Process.Pid))
	}

	logs := nsTLog(t, log.WARN)
	nukeProcesses(base)

	for id, trap := range traps {
		if _, err := os.Stat(pidFile(id)); !os.IsNotExist(err) {
			t.Errorf("pid file of the process with %q: %v, want no file", trap, err)
		}
	}
	if got := logs.String(); got != "" {
		t.Errorf("log = %q, want none", got)
	}
}
