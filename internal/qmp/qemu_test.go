// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package qmp

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/internal/testenv"
)

// dialQEMU connects to a QEMU that starts with wait=on. With wait=off, QEMU can
// break a handshake that comes while it starts the monitor.
func dialQEMU(t *testing.T, path string) (q Conn, err error) {
	t.Helper()

	polltest.UntilWithin(t, "the QMP socket", 30*time.Second, func() bool {
		q, err = Dial(path)
		return !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ECONNREFUSED)
	})
	return q, err
}

// TestQEMUOracle runs the commands of Conn against a real QEMU.
func TestQEMUOracle(t *testing.T) {
	testenv.RequireCommands(t, "qemu-system-x86_64")

	dir := t.TempDir()
	path := filepath.Join(dir, "qmp")

	// A file, not a bytes.Buffer, so that no copy goroutine races the reads.
	stderrFile, err := os.Create(filepath.Join(dir, "stderr"))
	if err != nil {
		t.Fatal(err)
	}
	defer stderrFile.Close()
	stderr := func() string {
		b, _ := os.ReadFile(stderrFile.Name())
		return "\nqemu stderr:\n" + string(b)
	}

	cmd := exec.Command("qemu-system-x86_64",
		"-machine", "none", "-nodefaults", "-display", "none", "-accel", "tcg",
		"-qmp", "unix:"+path+",server=on,wait=on")
	cmd.Stderr = stderrFile
	if err := cmd.Start(); err != nil {
		t.Fatalf("start qemu: %v", err)
	}
	stop := sync.OnceFunc(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	t.Cleanup(stop)

	q, err := dialQEMU(t, path)
	if err != nil {
		t.Fatalf("Dial: %v%s", err, stderr())
	}
	t.Cleanup(func() {
		stop()
		polltest.Within(t, "the QMP reader to stop", func() { drain(&q) })
		q.conn.Close()
	})

	wantStatus := func(want string) {
		t.Helper()

		s, err := q.Status()
		if err != nil {
			t.Fatalf("Status: %v%s", err, stderr())
		}
		if s["status"] != want || s["running"] != (want == "running") {
			t.Fatalf("Status = %v, want status %s%s", s, want, stderr())
		}
	}
	waitEvent := func(name string) {
		t.Helper()

		var got map[string]interface{}
		polltest.Within(t, "the "+name+" event", func() {
			for got = q.Message(); got != nil && got["event"] != name; got = q.Message() {
			}
		})
		if got == nil {
			t.Fatalf("the reader stopped before the %s event%s", name, stderr())
		}
	}
	wantDevices := func(want ...string) {
		t.Helper()

		blocks, err := q.QueryBlock()
		if err != nil {
			t.Fatalf("QueryBlock: %v%s", err, stderr())
		}
		got := []string{}
		for _, b := range blocks {
			if m, ok := b.(map[string]interface{}); ok {
				got = append(got, fmt.Sprint(m["device"]))
			}
		}
		if want == nil {
			want = []string{}
		}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Fatalf("QueryBlock devices (-want +got):\n%s%s", diff, stderr())
		}
	}

	wantStatus("running")

	raw, err := q.Raw(`{"execute":"query-status"}`)
	if err != nil || !strings.Contains(raw, `"status":"running"`) {
		t.Fatalf("Raw = %q, %v; want the running status%s", raw, err, stderr())
	}

	if err := q.Stop(); err != nil {
		t.Fatalf("Stop: %v%s", err, stderr())
	}
	waitEvent("STOP")
	wantStatus("paused")

	if err := q.Start(); err != nil {
		t.Fatalf("Start: %v%s", err, stderr())
	}
	waitEvent("RESUME")
	wantStatus("running")

	hmp, err := q.HumanMonitorCommand("info status")
	if err != nil || !strings.Contains(hmp, "VM status: running") {
		t.Fatalf("HumanMonitorCommand = %q, %v; want VM status: running%s", hmp, err, stderr())
	}

	wantDevices()

	jobs, err := q.QueryBlockJobs()
	if err != nil || len(jobs) != 0 {
		t.Fatalf("QueryBlockJobs = %v, %v; want an empty list%s", jobs, err, stderr())
	}

	if _, err := q.QueryMigrate(); err != nil {
		t.Fatalf("QueryMigrate: %v%s", err, stderr())
	}

	if err := q.BlockdevEject("nodev", false); err == nil || !strings.HasPrefix(err.Error(), "eject failed:") {
		t.Fatalf("BlockdevEject = %v, want eject failed%s", err, stderr())
	}

	if err := q.BlockdevChange("nodev", "/nonexistent.iso"); err == nil || !strings.HasPrefix(err.Error(), "change failed:") {
		t.Fatalf("BlockdevChange = %v, want change failed%s", err, stderr())
	}

	img := filepath.Join(dir, "a.img")
	if err := os.WriteFile(img, make([]byte, 1<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	resp, err := q.DriveAdd("d1", img)
	if err != nil {
		t.Fatalf("DriveAdd: %v%s", err, stderr())
	}
	t.Logf("DriveAdd: %q", resp)
	wantDevices("d1")

	resp, err = q.DriveDel("d1")
	if err != nil {
		t.Fatalf("DriveDel: %v%s", err, stderr())
	}
	t.Logf("DriveDel: %q", resp)
	wantDevices()
}
