// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package recovery

import (
	"bytes"
	"os/exec"
	"runtime"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/internal/testenv"
)

// TestRecoverVMsRealQEMU checks that the stat name and cmdline rules match a
// real kernel and QEMU.
func TestRecoverVMsRealQEMU(t *testing.T) {
	if runtime.GOOS != "linux" {
		testenv.Skipf(t, "needs /proc")
	}

	testenv.RequireCommands(t, "qemu-system-x86_64")

	const uuid = "8e3f1a2b-0c4d-4e5f-8a9b-0c1d2e3f4a5b"

	var stderr bytes.Buffer

	// Runs after the process ends, when nothing writes stderr any more.
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("qemu stderr:\n%s", stderr.String())
		}
	})

	cmd := exec.Command("qemu-system-x86_64",
		"-machine", "none", "-nodefaults", "-display", "none", "-accel", "tcg",
		"-name", "7", "-uuid", uuid)
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		t.Fatalf("starting qemu: %v", err)
	}

	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})

	pid := cmd.Process.Pid

	polltest.UntilWithin(t, "qemu in /proc", 30*time.Second, func() bool {
		procs, err := processes()
		if err != nil {
			t.Fatalf("processes() error = %v", err)
		}

		p, ok := procs[uuid]

		return ok && p.PID == pid && p.VMID == "7"
	})

	root := newRoot(t)
	addVM(t, root, "real", uuid, "7", ptr("RUNNING"))

	want := map[string][]MinimegaQemuKVM{
		"real": {{
			QemuProcess: QemuProcess{PID: pid, UUID: uuid, VMID: "7"},
			Namespace:   "real",
			State:       "RUNNING",
		}},
	}

	got, err := RecoverVMs(root)
	if err != nil {
		t.Fatalf("RecoverVMs() error = %v", err)
	}

	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("RecoverVMs() mismatch (-want +got):\n%s", diff)
	}
}
