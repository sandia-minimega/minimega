package recovery

import (
	"os"
	"path/filepath"
	"testing"
)

func fakeProc(t *testing.T, pid, comm, cmdline string) string {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, pid)
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	stat := pid + " (" + comm + ") S 1 1 1 0\n"
	if err := os.WriteFile(filepath.Join(dir, "stat"), []byte(stat), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cmdline"), []byte(cmdline), 0o644); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestProcessesIn(t *testing.T) {
	// comm holds 15 characters at most, so aarch64 shows as qemu-system-aar
	args := "qemu\x00-name\x00vm0\x00-uuid\x00u0\x00"

	tests := []struct {
		comm string
		want bool
	}{
		{"qemu-system-x86", true},
		{"qemu-system-aar", true},
		{"qemu-img", false},
		{"bash", false},
		{"firecracker", false},
		{"jailer", false},
	}

	for _, tt := range tests {
		procs, err := processesIn(fakeProc(t, "42", tt.comm, args))
		if err != nil {
			t.Fatal(err)
		}

		p, ok := procs["u0"]
		if ok != tt.want {
			t.Errorf("%s: found = %v, want %v", tt.comm, ok, tt.want)
		}
		if ok && (p.PID != 42 || p.VMID != "vm0" || p.UUID != "u0") {
			t.Errorf("%s: got %+v", tt.comm, p)
		}
	}
}

func TestProcessesInNeedsNameAndUUID(t *testing.T) {
	procs, err := processesIn(fakeProc(t, "7", "qemu-system-aar", "qemu\x00-name\x00vm0\x00"))
	if err != nil {
		t.Fatal(err)
	}
	if len(procs) != 0 {
		t.Errorf("got %v", procs)
	}
}

// The VMs of this test have no process, so they are recovered as QUIT.
func TestRecoverVMsFirecrackerQuit(t *testing.T) {
	root := t.TempDir()
	fcVM := filepath.Join(t.TempDir(), "vm", "3")

	if err := os.MkdirAll(fcVM, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fcVM, "state"), []byte("RUNNING\n"), 0644); err != nil {
		t.Fatal(err)
	}

	nsDir := filepath.Join(root, "namespaces", "minimega")
	if err := os.MkdirAll(nsDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(fcVM, filepath.Join(root, "3")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "3"), filepath.Join(nsDir, "u3")); err != nil {
		t.Fatal(err)
	}

	got, err := RecoverVMs(root)
	if err != nil {
		t.Fatal(err)
	}

	vms := got["minimega"]
	if len(vms) != 1 {
		t.Fatalf("RecoverVMs() = %v, want one VM", got)
	}
	if vms[0].State != "QUIT" || vms[0].PID != 0 || vms[0].UUID != "u3" {
		t.Errorf("RecoverVMs() VM = %+v, want state QUIT, no PID, UUID u3", vms[0])
	}

	resolved, err := filepath.EvalSymlinks(fcVM)
	if err != nil {
		t.Fatal(err)
	}
	if p, err := filepath.EvalSymlinks(filepath.Join(root, vms[0].VMID)); err != nil || p != resolved {
		t.Errorf("VMID %q resolves to %q (%v), want %q", vms[0].VMID, p, err, resolved)
	}
}
