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
