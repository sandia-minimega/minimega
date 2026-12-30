// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/internal/testenv"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

func TestShellCommand(t *testing.T) {
	testenv.RequireCommands(t, "sh", "printf")
	ns := cliTNamespace(t, "sys-shell")
	script := filepath.Join(t.TempDir(), "noshebang")
	if err := os.WriteFile(script, []byte("echo hi\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	killed := cliTWrite(t, t.TempDir(), "killed", "kill -9 $$\n")

	// phenix reads the exit status from the error, and the error of a command that succeeds
	for _, tc := range []struct{ cmd, want, err string }{
		{`shell printf "%s|" a "b  c" "*"`, "a|b  c|*|", ""},
		{`shell true`, "", ""},
		{`shell sh -c "echo out; echo note >&2"`, "out\n", "note\n"},
		{`shell sh -c "exit 7"`, "", "exit status 7"},
		// Bug: the error of a command that fails had no output.
		{`shell sh -c "echo out; echo note >&2; echo; exit 7"`, "", "exit status 7: note\nout"},
		{`shell sh -c "echo out; exit 7"`, "", "exit status 7: out"},
		{`shell sh ` + killed, "", "signal: killed"},
		{`shell sys-nosuch`, "", `exec: "sys-nosuch": executable file not found in $PATH`},
		{`shell ` + script, "", "fork/exec " + script + ": exec format error"},
	} {
		r := runCmd(t, ns, tc.cmd)[0]
		if r.Response != tc.want || r.Error != tc.err || r.Host != hostname {
			t.Errorf("%s: response %q, error %q, host %q; want %q, %q", tc.cmd, r.Response, r.Error, r.Host, tc.want, tc.err)
		}
	}
}

// sysTBackground gives the test an empty list of background processes. The
// cleanup waits for the end of the processes that the test started.
func sysTBackground(t *testing.T) *Namespace {
	t.Helper()

	resetBackground()
	backgroundProcessesRWLock.Lock()
	next := backgroundProcessNextID
	backgroundProcessNextID = 1
	backgroundProcessesRWLock.Unlock()
	t.Cleanup(func() {
		polltest.Until(t, "the background processes end", func() bool {
			backgroundProcessesRWLock.RLock()
			defer backgroundProcessesRWLock.RUnlock()

			for _, bp := range backgroundProcesses {
				if bp.Running {
					return false
				}
			}
			return true
		})
		resetBackground()
		backgroundProcessesRWLock.Lock()
		defer backgroundProcessesRWLock.Unlock()
		backgroundProcessNextID = next
	})

	return cliTNamespace(t, "sys-background")
}

func TestBackgroundCommands(t *testing.T) {
	testenv.RequireCommands(t, "sh", "sleep")
	ns := sysTBackground(t)
	logs := nsTLog(t, log.INFO)

	// the second process waits for the file end, or for the end of the test
	dir := t.TempDir()
	end := filepath.Join(dir, "end")
	waits := `background sh -c "while [ -d ` + dir + ` ] && [ ! -e ` + end + ` ]; do sleep 0.01; done; echo late"`
	for i, cmd := range []string{`background sh -c "echo out; echo problem >&2; exit 3"`, waits} {
		if got, want := runCmdOK(t, ns, cmd)[0].Response, fmt.Sprintf("Started background process with id %d", i+1); got != want {
			t.Errorf("%q = %q, want %q", cmd, got, want)
		}
	}

	status := func(id string) []string { return runCmdOK(t, ns, "background-status "+id)[0].Tabular[0] }
	ended := func(id string) {
		t.Helper()
		polltest.Until(t, "the end of process "+id, func() bool { return status(id)[2] == "false" })
	}
	ended("1")

	for _, tc := range []struct{ cmd, want, err string }{
		{"background-output 1", "out\n", ""},
		{"background-error 1", "problem\n", ""},
		{"background-output 2", "", "wait for process to finish before reading output"},
		{"background-error 2", "", "wait for process to finish before reading output"},
		{"background-output 3", "", "provided id does not exist in background process table"},
		{"background-error 3", "", "provided id does not exist in background process table"},
		{"background-status 3", "", "provided id does not exist in background process table"},
		{"background-output x", "", `strconv.ParseInt: parsing "x": invalid syntax`},
		{"background-error x", "", `strconv.ParseInt: parsing "x": invalid syntax`},
		{"background-status x", "", `strconv.ParseInt: parsing "x": invalid syntax`},
		{`background-output ""`, "", "ID is a required field"},
		{`background-error ""`, "", "ID is a required field"},
		{"background sys-nosuch", "", `exec: "sys-nosuch": executable file not found in $PATH`},
	} {
		if r := runCmd(t, ns, tc.cmd)[0]; r.Response != tc.want || r.Error != tc.err || r.Host != hostname {
			t.Errorf("%s: response %q, error %q, host %q; want %q, %q", tc.cmd, r.Response, r.Error, r.Host, tc.want, tc.err)
		}
	}
	if row := status("1"); row[0] != "1" || row[5] == "" || row[3] != "exit status 3" || !strings.HasSuffix(row[6], `sh -c echo out; echo problem >&2; exit 3`) {
		t.Errorf("status 1 = %q", row)
	}
	// Bug: a process that runs had an end time of the year 1.
	if row := status("2"); row[0] != "2" || row[2] != "true" || row[3] != "" || row[5] != "" {
		t.Errorf("status 2 = %q", row)
	}

	// a process that did not start leaves no entry, which would have no PID
	script := filepath.Join(t.TempDir(), "noshebang")
	if err := os.WriteFile(script, []byte("echo hi\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got, want := runCmdErr(t, ns, "background "+script), "exec format error"; !strings.Contains(got, want) {
		t.Errorf("error %q, want %q", got, want)
	}

	// a clear keeps the process that runs
	r := runCmdOK(t, ns, "background-status")[0]
	if diff := cmp.Diff(backgroundProcessTableHeader, r.Header); diff != "" || len(r.Tabular) != 2 {
		t.Errorf("status of all: %d rows, header (-want +got):\n%s", len(r.Tabular), diff)
	}
	if got, want := runCmdOK(t, ns, "clear background-status")[0].Response, "Cleared 1 elements from background-status"; got != want {
		t.Errorf("clear = %q, want %q", got, want)
	}
	if rows := runCmdOK(t, ns, "background-status")[0].Tabular; len(rows) != 1 || rows[0][0] != "2" {
		t.Errorf("status after the clear = %q", rows)
	}

	if err := os.WriteFile(end, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	ended("2")
	if got := runCmdOK(t, ns, "background-output 2")[0].Response; got != "late\n" {
		t.Errorf("output of 2 = %q", got)
	}
	for _, want := range []string{"Background process 1: out", "Background process 1: problem", "Background process 2: late"} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("log has no %q", want)
		}
	}
}

// Bug: the rows of "background-status" had a random order.
func TestBackgroundStatusOrder(t *testing.T) {
	ns := sysTBackground(t)

	const n = 12
	var want []string
	backgroundProcessesRWLock.Lock()
	for id := range n {
		cmd := exec.Command("true")
		cmd.Process = &os.Process{Pid: 1}
		backgroundProcesses[id] = &BackgroundProcess{ID: id, Command: cmd}
		want = append(want, strconv.Itoa(id))
	}
	backgroundProcessesRWLock.Unlock()

	var got []string
	for _, row := range runCmdOK(t, ns, "background-status")[0].Tabular {
		got = append(got, row[0])
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("IDs (-want +got):\n%s", diff)
	}
}

// The start of a process drops the entries that ended first, down to the limit.
func TestFlushOldBackgroundStatus(t *testing.T) {
	sysTBackground(t)

	const extra, running = 5, 3
	start := time.Now()
	want := map[int]bool{}
	backgroundProcessesRWLock.Lock()
	for id := range backgroundProcessMaxLen + extra {
		// the entries that ended first have the highest IDs
		backgroundProcesses[id] = &BackgroundProcess{ID: id, Running: id < running, TimeEnd: start.Add(-time.Duration(id) * time.Second)}
		want[id] = id < backgroundProcessMaxLen
	}
	backgroundProcessesRWLock.Unlock()

	flushOldBackgroundStatus()

	backgroundProcessesRWLock.Lock()
	defer backgroundProcessesRWLock.Unlock()
	for id, keep := range want {
		bp, ok := backgroundProcesses[id]
		if ok != keep {
			t.Errorf("entry %d is there: %v, want %v", id, ok, keep)
		}
		if ok {
			bp.Running = false
		}
	}
}
