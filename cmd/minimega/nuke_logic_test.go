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
	"testing"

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
			}

			base := tc.base(t, dir)
			logs := nsTLog(t, log.WARN)
			nukeProcesses(base)

			for i, cmd := range procs {
				polltest.Within(t, "the end of the process of "+files[i], func() { cmd.Wait() })
			}
			for _, file := range files {
				if _, err := os.Stat(filepath.Join(dir, file)); err != nil {
					t.Errorf("a file is gone: %v", err)
				}
			}

			want := ""
			if tc.link {
				want = "base path " + base + " is a symbolic link: nuke follows it to " + dir + ", removes the link, and leaves the files in that folder"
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

func TestNukeProcessesDanglingLink(t *testing.T) {
	base := nukeTLink(t, filepath.Join(t.TempDir(), "gone"))
	logs := nsTLog(t, log.WARN)

	nukeProcesses(base)
	if got, want := logs.String(), "unable to follow the base path "+base; !strings.Contains(got, want) || strings.Contains(got, "leaves the files") {
		t.Errorf("log = %q, want only %q", got, want)
	}
}
