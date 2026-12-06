// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sandia-minimega/minimega/v2/internal/ron"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// inflightFixture sets *f_path to a new directory and turns on the tracking of
// commands. It returns the path of a file that the commands of the test touch.
func inflightFixture(t *testing.T) string {
	t.Helper()

	oldPath, oldTrack := *f_path, trackInflight
	*f_path = t.TempDir()
	trackInflight, skipInflight = true, nil
	client.Responses = nil
	t.Cleanup(func() {
		*f_path, trackInflight, skipInflight = oldPath, oldTrack, nil
		client.Responses = nil
	})

	return filepath.Join(t.TempDir(), "ran")
}

func touchCommand(id int, file string) *ron.Command {
	return &ron.Command{ID: id, Command: []string{"touch", file}}
}

func ran(file string) bool {
	_, err := os.Stat(file)
	return err == nil
}

func TestCommandHashIgnoresServerFields(t *testing.T) {
	base := &ron.Command{ID: 1, Command: []string{"a", "b"}}
	same := &ron.Command{ID: 1, Command: []string{"a", "b"}, Issued: 4, Prefix: "p", Once: true,
		CheckedIn: []string{"x"}, Filter: &ron.Filter{UUID: "u"}}
	if commandHash(base) != commandHash(same) {
		t.Error("hash changes with the fields that the server sets")
	}

	level := log.ERROR
	for name, c := range map[string]*ron.Command{
		"command":    {ID: 1, Command: []string{"a", "c"}},
		"split":      {ID: 1, Command: []string{"a b"}},
		"background": {ID: 1, Command: []string{"a", "b"}, Background: true},
		"send":       {ID: 1, Command: []string{"a", "b"}, FilesSend: []string{"f"}},
		"recv":       {ID: 1, Command: []string{"a", "b"}, FilesRecv: []string{"f"}},
		"pid":        {ID: 1, Command: []string{"a", "b"}, PID: 3},
		"killall":    {ID: 1, Command: []string{"a", "b"}, KillAll: "x"},
		"conntest":   {ID: 1, Command: []string{"a", "b"}, ConnTest: &ron.ConnTest{Endpoint: "e"}},
		"level":      {ID: 1, Command: []string{"a", "b"}, Level: &level},
		"session":    {ID: 1, Command: []string{"a", "b"}, Session: ron.SessionUser},
		"stdin":      {ID: 1, Command: []string{"a", "b"}, Stdin: "s"},
	} {
		if commandHash(c) == commandHash(base) {
			t.Errorf("hash does not change with %v", name)
		}
	}
}

func TestRunGuardedTracksCommand(t *testing.T) {
	file := inflightFixture(t)

	// the marker exists while the command runs
	seen := filepath.Join(t.TempDir(), "seen")
	c := &ron.Command{ID: 7, Command: []string{"cp", inflightPath(), seen}}
	runGuarded(c)

	got, err := os.ReadFile(seen)
	if err != nil || !strings.Contains(string(got), `"ID":7`) {
		t.Fatalf("marker during the command = %q, %v; want the command ID", got, err)
	}
	if _, err := os.Stat(inflightPath()); !os.IsNotExist(err) {
		t.Fatalf("marker still exists after the command: %v", err)
	}
	if len(client.Responses) != 1 {
		t.Fatalf("responses = %v, want 1", client.Responses)
	}

	// without a supervisor the agent does not write the marker
	trackInflight = false
	runGuarded(&ron.Command{ID: 8, Command: []string{"cp", inflightPath(), file}})
	if ran(file) {
		t.Error("unsupervised agent wrote the marker")
	}
}

func TestLoadInflightSkipsCommandOnce(t *testing.T) {
	file := inflightFixture(t)

	// the agent stopped while it ran command 5
	markInflight(touchCommand(5, file))
	loadInflight("2")
	if _, err := os.Stat(inflightPath()); !os.IsNotExist(err) {
		t.Fatalf("marker still exists after the load: %v", err)
	}

	// another command is not skipped, and the same ID with other fields is
	// not skipped
	runGuarded(touchCommand(6, file))
	if !ran(file) {
		t.Fatal("agent skipped a command that did not stop it")
	}
	os.Remove(file)
	runGuarded(&ron.Command{ID: 5, Command: []string{"touch", file, file}})
	if !ran(file) {
		t.Fatal("agent skipped a command with the same ID and other fields")
	}
	os.Remove(file)
	client.Responses = nil

	runGuarded(touchCommand(5, file))
	if ran(file) {
		t.Fatal("agent ran the command that stopped it")
	}
	if len(client.Responses) != 1 {
		t.Fatalf("responses = %v, want 1", client.Responses)
	}
	r := client.Responses[0]
	if r.ID != 5 || r.ExitCode != -1 || !r.RecordExitCode || !strings.Contains(r.Stderr, "stopped while") {
		t.Fatalf("response = %+v, want ID 5, exit code -1 and the reason", r)
	}

	// the entry is for one use
	runGuarded(touchCommand(5, file))
	if !ran(file) {
		t.Fatal("agent skipped the command twice")
	}
}

func TestLoadInflightWithoutRestartDeletesMarker(t *testing.T) {
	file := inflightFixture(t)

	// the first start of an agent with a supervisor, and an agent without one
	for _, restarts := range []string{"0", ""} {
		markInflight(touchCommand(5, file))
		loadInflight(restarts)
		if _, err := os.Stat(inflightPath()); !os.IsNotExist(err) {
			t.Fatalf("restarts %q: marker still exists: %v", restarts, err)
		}
		runGuarded(touchCommand(5, file))
		if !ran(file) {
			t.Fatalf("restarts %q: agent skipped a command after a start that was not a restart", restarts)
		}
		os.Remove(file)
	}

	// a marker that the agent cannot read is deleted and skips nothing
	os.WriteFile(inflightPath(), []byte("garbage"), 0600)
	loadInflight("2")
	if _, err := os.Stat(inflightPath()); !os.IsNotExist(err) {
		t.Fatalf("bad marker still exists: %v", err)
	}
	if skipInflight != nil {
		t.Fatalf("bad marker gave the skip entry %v", skipInflight)
	}
}

func TestMarkInflightLogsWriteError(t *testing.T) {
	file := inflightFixture(t)

	var out bytes.Buffer
	log.AddLogger("inflight-test", &out, log.WARN, false)
	defer log.DelLogger("inflight-test")

	markInflight(touchCommand(5, file))
	if out.Len() != 0 {
		t.Fatalf("log = %q for a marker that the agent could write", out.String())
	}

	*f_path = filepath.Join(*f_path, "missing")
	markInflight(touchCommand(5, file))
	if !strings.Contains(out.String(), "miniccc-inflight") {
		t.Fatalf("log = %q, want the write error", out.String())
	}
}
