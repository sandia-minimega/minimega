// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/sandia-minimega/minimega/v2/internal/ron"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// updateFixture sets *f_path to a new directory and returns the path of an
// installed binary with the content "new" and the path of its backup with the
// content "old".
func updateFixture(t *testing.T) (exe, backup string) {
	t.Helper()

	old := *f_path
	*f_path = t.TempDir()
	t.Cleanup(func() { *f_path = old })

	exe = filepath.Join(t.TempDir(), "miniccc")
	backup = updateBackupPath(exe)
	if err := os.WriteFile(exe, []byte("new"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(backup, []byte("old"), 0755); err != nil {
		t.Fatal(err)
	}
	return exe, backup
}

func TestRollbackUpdate(t *testing.T) {
	exe, backup := updateFixture(t)

	if ok, err := rollbackUpdate(exe); ok || err != nil {
		t.Fatalf("rollbackUpdate without marker = %v, %v; want false, nil", ok, err)
	}
	if got, _ := os.ReadFile(exe); string(got) != "new" {
		t.Fatalf("binary = %q without marker, want new", got)
	}

	if err := writeUpdateMarker(backup); err != nil {
		t.Fatal(err)
	}
	if ok, err := rollbackUpdate(exe); !ok || err != nil {
		t.Fatalf("rollbackUpdate = %v, %v; want true, nil", ok, err)
	}
	if got, _ := os.ReadFile(exe); string(got) != "old" {
		t.Fatalf("binary = %q, want the backup", got)
	}
	if _, err := os.Stat(updateMarkerPath()); !os.IsNotExist(err) {
		t.Fatalf("marker still exists: %v", err)
	}

	// one rollback for each marker
	os.WriteFile(exe, []byte("new"), 0755)
	if ok, _ := rollbackUpdate(exe); ok {
		t.Fatal("second rollbackUpdate restored again")
	}
	if got, _ := os.ReadFile(exe); string(got) != "new" {
		t.Fatalf("binary = %q after second rollback, want new", got)
	}
}

// A marker whose backup is gone must not make a rollback loop.
func TestRollbackUpdateMissingBackup(t *testing.T) {
	exe, backup := updateFixture(t)
	if err := writeUpdateMarker(backup); err != nil {
		t.Fatal(err)
	}
	os.Remove(backup)

	if ok, err := rollbackUpdate(exe); ok || err == nil {
		t.Fatalf("rollbackUpdate = %v, %v; want false and an error", ok, err)
	}
	if _, err := os.Stat(updateMarkerPath()); !os.IsNotExist(err) {
		t.Fatalf("marker still exists: %v", err)
	}
	if got, _ := os.ReadFile(exe); string(got) != "new" {
		t.Fatalf("binary = %q, want it unchanged", got)
	}
}

func TestAgentCommandRollsBackFailedUpdate(t *testing.T) {
	exe, backup := updateFixture(t)
	if err := writeUpdateMarker(backup); err != nil {
		t.Fatal(err)
	}
	start := agentCommand(exe)

	var out bytes.Buffer
	log.AddLogger("rollback-test", &out, log.ERROR, false)
	defer log.DelLogger("rollback-test")

	// The first run is the updated agent that starts now.
	start(0)
	if got, _ := os.ReadFile(exe); string(got) != "new" {
		t.Fatalf("binary = %q after the first start, want new", got)
	}

	start(1)
	if got, _ := os.ReadFile(exe); string(got) != "old" {
		t.Fatalf("binary = %q after a restart, want the backup", got)
	}
	if !strings.Contains(out.String(), "restored the old binary") {
		t.Fatalf("log = %q, want the rollback", out.String())
	}

	// a rollback that fails is also in the log
	out.Reset()
	if err := writeUpdateMarker(backup); err != nil {
		t.Fatal(err)
	}
	os.Remove(backup)
	start(2)
	if !strings.Contains(out.String(), "rollback failed") {
		t.Fatalf("log = %q, want the failed rollback", out.String())
	}
}

// The marker must exist when the updated binary starts, and only a supervised
// agent writes it.
func TestRestartUpdatedMarker(t *testing.T) {
	for _, sup := range []bool{true, false} {
		exe, _ := updateFixture(t)
		update := updateTempPath(exe)
		os.WriteFile(update, []byte("update"), 0755)

		oldSup, oldExec := supervised, execUpdated
		supervised = sup
		var marker []byte
		var execErr error
		execUpdated = func(path string, argv, envv []string) error {
			marker, execErr = os.ReadFile(updateMarkerPath())
			return syscall.ENOEXEC
		}

		err := restartUpdated(exe, update)
		supervised, execUpdated = oldSup, oldExec

		if err == nil {
			t.Fatal("restartUpdated succeeded with a failed exec")
		}
		if sup && string(marker) != updateBackupPath(exe) {
			t.Errorf("supervised: marker = %q, %v; want the backup path", marker, execErr)
		}
		if !sup && execErr == nil {
			t.Errorf("unsupervised: marker exists: %q", marker)
		}
		// the failed exec restores the binary and removes the marker
		if _, err := os.Stat(updateMarkerPath()); !os.IsNotExist(err) {
			t.Errorf("supervised=%v: marker still exists after a failed exec: %v", sup, err)
		}
		if got, _ := os.ReadFile(exe); string(got) != "new" {
			t.Errorf("supervised=%v: binary = %q after a failed exec, want the old binary", sup, got)
		}
	}
}

// A command that runs during the update stays in the inflight file after the
// exec. The updated agent must not see it, or it would skip the command after
// a restart and run the command again without one.
func TestRestartUpdatedRemovesInflight(t *testing.T) {
	exe, _ := updateFixture(t)
	update := updateTempPath(exe)
	os.WriteFile(update, []byte("update"), 0755)
	markInflight(&ron.Command{ID: 3, Command: []string{"true"}})

	oldExec := execUpdated
	var inflightErr error
	execUpdated = func(path string, argv, envv []string) error {
		_, inflightErr = os.Stat(inflightPath())
		return syscall.ENOEXEC
	}
	restartUpdated(exe, update)
	execUpdated = oldExec

	if !os.IsNotExist(inflightErr) {
		t.Fatalf("inflight file at the exec: %v, want it removed", inflightErr)
	}
}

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
	client.Processes = map[int]*Process{}
	defer func() { client.Processes = nil }()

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
