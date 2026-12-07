// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/sandia-minimega/minimega/v2/internal/ron"
)

func TestRestartUpdatedKeepsBinaryWhenExecFails(t *testing.T) {
	path := filepath.Join(t.TempDir(), "miniccc")
	update := updateTempPath(path)
	if err := os.WriteFile(path, []byte("old"), 0755); err != nil {
		t.Fatal(err)
	}
	// Not an ELF file and no "#!" line, so execve fails with ENOEXEC.
	if err := os.WriteFile(update, []byte{0, 1, 2, 3}, 0755); err != nil {
		t.Fatal(err)
	}

	if err := restartUpdated(path, update); err == nil {
		t.Fatal("restartUpdated succeeded with an invalid binary")
	}

	if got, err := os.ReadFile(path); err != nil || string(got) != "old" {
		t.Fatalf("installed binary = %q, %v; want %q", got, err, "old")
	}
}

func TestKillBackgroundStopsProcesses(t *testing.T) {
	newProcessTable(t)

	if _, stderr, code := runCommand(&ron.Command{Command: []string{"sleep", "60"}, Background: true}); code != 0 {
		t.Fatalf("start background process: %v, %v", code, stderr)
	}

	client.Lock()
	var pid int
	for k := range client.Processes {
		pid = k
	}
	client.Unlock()
	if pid == 0 {
		t.Fatal("background process is not registered")
	}

	killBackground()

	client.Lock()
	n := len(client.Processes)
	client.Unlock()
	if n != 0 {
		t.Errorf("%d background processes remain after killBackground", n)
	}
	if err := syscall.Kill(pid, 0); err == nil {
		t.Errorf("background process %d is still running", pid)
	}
}

// The update must also kill the processes that a command started.
func TestKillBackgroundStopsChildren(t *testing.T) {
	newProcessTable(t)

	pidFile := filepath.Join(t.TempDir(), "pid")
	runCommand(&ron.Command{
		Command:    []string{"sh", "-c", "sleep 60 & echo $! > \"$0\"; wait", pidFile},
		Background: true,
	})

	var child int
	waitFor(t, "child pid", func() bool {
		b, err := os.ReadFile(pidFile)
		if err != nil || !strings.HasSuffix(string(b), "\n") {
			return false
		}
		child, err = strconv.Atoi(strings.TrimSpace(string(b)))
		return err == nil
	})
	defer syscall.Kill(child, syscall.SIGKILL)

	killBackground()

	waitFor(t, "child to exit", func() bool { return gone(child) })
}
