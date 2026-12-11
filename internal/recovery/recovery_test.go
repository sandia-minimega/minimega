// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package recovery

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/google/go-cmp/cmp"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// newRoot returns a temporary minimega base folder with its links resolved, so
// that a VMID (a path relative to the root) is right where the temp folder is
// a link.
func newRoot(t *testing.T) string {
	t.Helper()

	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	return root
}

// ptr returns a pointer to s, for the state argument of addVM.
func ptr(s string) *string {
	return &s
}

// addVM makes the folder of VM vmid under root, writes its state file when
// state is not nil, and links <root>/namespaces/<ns>/<uuid> to the folder.
func addVM(t *testing.T, root, ns, uuid, vmid string, state *string) {
	t.Helper()

	dir := filepath.Join(root, vmid)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	if state != nil {
		if err := os.WriteFile(filepath.Join(dir, "state"), []byte(*state), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	nsDir := filepath.Join(root, "namespaces", ns)
	if err := os.MkdirAll(nsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(dir, filepath.Join(nsDir, uuid)); err != nil {
		t.Fatal(err)
	}
}

// fakeProc writes files, keyed by their paths relative to a new folder, sets
// procDir to that folder until the end of the test, and returns the folder.
func fakeProc(t *testing.T, files map[string]string) string {
	t.Helper()

	dir := t.TempDir()

	for rel, body := range files {
		path := filepath.Join(dir, rel)

		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	old := procDir
	procDir = dir

	t.Cleanup(func() { procDir = old })

	return dir
}

// qemuStat returns the text of /proc/<pid>/stat for a QEMU process, with the
// command name truncated by the kernel.
func qemuStat(pid int) string {
	return fmt.Sprintf("%d (qemu-system-x86) S 1 %d %d 0 -1 4194560", pid, pid, pid)
}

// cmdline returns the text of /proc/<pid>/cmdline for args, as the kernel
// writes it: each argument ends with a NUL byte.
func cmdline(args ...string) string {
	return strings.Join(args, "\x00") + "\x00"
}

// lockedBuffer is a bytes.Buffer that a logger can write while a test reads it.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

// captureLog collects the minilog messages at WARN and above until the end of
// the test.
func captureLog(t *testing.T) *lockedBuffer {
	t.Helper()

	b := &lockedBuffer{}
	log.AddLogger(t.Name(), b, log.WARN, false)

	t.Cleanup(func() { log.DelLogger(t.Name()) })

	return b
}

// fakeProcess returns a new proc folder that holds one process.
func fakeProcess(t *testing.T, pid, comm, cmdline string) string {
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
		procs, err := processesIn(fakeProcess(t, "42", tt.comm, args))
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
	procs, err := processesIn(fakeProcess(t, "7", "qemu-system-aar", "qemu\x00-name\x00vm0\x00"))
	if err != nil {
		t.Fatal(err)
	}
	if len(procs) != 0 {
		t.Errorf("got %v", procs)
	}
}

func TestRecoverVMsErrors(t *testing.T) {
	tests := []struct {
		name      string
		setup     func(t *testing.T) string
		want      map[string][]MinimegaQemuKVM
		errText   string
		errPrefix string
		errIs     error
		wantLog   string
	}{
		{
			name: "no namespaces folder",
			setup: func(t *testing.T) string {
				t.Helper()

				root := newRoot(t)
				fakeProc(t, nil)
				procDir = filepath.Join(root, "no-proc")

				return root
			},
		},
		{
			name: "empty namespaces folder",
			setup: func(t *testing.T) string {
				t.Helper()

				root := newRoot(t)
				if err := os.Mkdir(filepath.Join(root, "namespaces"), 0o755); err != nil {
					t.Fatal(err)
				}

				fakeProc(t, map[string]string{})

				return root
			},
			want: map[string][]MinimegaQemuKVM{},
		},
		{
			name: "namespaces cannot be read",
			setup: func(t *testing.T) string {
				t.Helper()

				root := filepath.Join(newRoot(t), "file")
				if err := os.WriteFile(root, nil, 0o644); err != nil {
					t.Fatal(err)
				}

				fakeProc(t, nil)

				return root
			},
			errPrefix: "inspecting minimega namespaces:",
		},
		{
			name: "proc error",
			setup: func(t *testing.T) string {
				t.Helper()

				root := newRoot(t)
				if err := os.Mkdir(filepath.Join(root, "namespaces"), 0o755); err != nil {
					t.Fatal(err)
				}

				fakeProc(t, nil)
				procDir = filepath.Join(root, "no-proc")

				return root
			},
			errPrefix: "discovering QEMU processes:",
			errIs:     fs.ErrNotExist,
		},
		{
			name: "VMID mismatch",
			setup: func(t *testing.T) string {
				t.Helper()

				root := newRoot(t)
				addVM(t, root, "a", "u-run", "1", ptr("RUNNING"))
				fakeProc(t, map[string]string{
					"100/stat":    qemuStat(100),
					"100/cmdline": cmdline("qemu-system-x86_64", "-name", "9", "-uuid", "u-run"),
				})

				return root
			},
			errText: "recovering vms: unknown mismatch between vm with UUID u-run and ID 9",
		},
		{
			name: "state read error",
			setup: func(t *testing.T) string {
				t.Helper()

				root := newRoot(t)
				addVM(t, root, "a", "u-run", "1", nil)
				if err := os.Mkdir(filepath.Join(root, "1", "state"), 0o755); err != nil {
					t.Fatal(err)
				}

				fakeProc(t, nil)

				return root
			},
			errPrefix: "recovering vms: reading state file for vm 1:",
			errIs:     syscall.EISDIR,
		},
		{
			// Bug R1: a regular file directly under namespaces/ panicked.
			name: "file directly under namespaces",
			setup: func(t *testing.T) string {
				t.Helper()

				root := newRoot(t)
				addVM(t, root, "a", "u-run", "1", ptr("RUNNING"))
				if err := os.WriteFile(filepath.Join(root, "namespaces", "stray"), nil, 0o644); err != nil {
					t.Fatal(err)
				}

				fakeProc(t, map[string]string{
					"100/stat":    qemuStat(100),
					"100/cmdline": cmdline("qemu-system-x86_64", "-name", "1", "-uuid", "u-run"),
				})

				return root
			},
			want: map[string][]MinimegaQemuKVM{
				"a": {{
					QemuProcess: QemuProcess{PID: 100, UUID: "u-run", VMID: "1"},
					Namespace:   "a",
					State:       "RUNNING",
				}},
			},
			wantLog: "stray in namespaces is not in a namespace folder -- skipping",
		},
		{
			// Bug R1: a link directly under namespaces/ panicked.
			name: "link directly under namespaces",
			setup: func(t *testing.T) string {
				t.Helper()

				root := newRoot(t)
				if err := os.MkdirAll(filepath.Join(root, "1"), 0o755); err != nil {
					t.Fatal(err)
				}

				if err := os.Mkdir(filepath.Join(root, "namespaces"), 0o755); err != nil {
					t.Fatal(err)
				}

				if err := os.Symlink(filepath.Join(root, "1"), filepath.Join(root, "namespaces", "u-x")); err != nil {
					t.Fatal(err)
				}

				fakeProc(t, nil)

				return root
			},
			want: map[string][]MinimegaQemuKVM{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logs := captureLog(t)
			root := tt.setup(t)

			got, err := RecoverVMs(root)

			if tt.errText == "" && tt.errPrefix == "" {
				if err != nil {
					t.Fatalf("RecoverVMs() error = %v, want nil", err)
				}
			} else {
				if err == nil {
					t.Fatalf("RecoverVMs() error = nil, want an error")
				}

				if tt.errText != "" && err.Error() != tt.errText {
					t.Errorf("RecoverVMs() error = %q, want %q", err, tt.errText)
				}

				if !strings.HasPrefix(err.Error(), tt.errPrefix) {
					t.Errorf("RecoverVMs() error = %q, want the prefix %q", err, tt.errPrefix)
				}

				if tt.errIs != nil && !errors.Is(err, tt.errIs) {
					t.Errorf("RecoverVMs() error = %v, want errors.Is %v", err, tt.errIs)
				}
			}

			if diff := cmp.Diff(tt.want, got); diff != "" {
				t.Errorf("RecoverVMs() mismatch (-want +got):\n%s", diff)
			}

			if tt.wantLog != "" && !strings.Contains(logs.String(), tt.wantLog) {
				t.Errorf("log = %q, want it to contain %q", logs.String(), tt.wantLog)
			}
		})
	}
}

func TestStatName(t *testing.T) {
	tests := []struct {
		name string
		stat string
		want string
	}{
		{name: "qemu", stat: qemuStat(100), want: "qemu-system-x86"},
		{name: "bash", stat: "1 (bash) S 0", want: "bash"},
		{name: "empty name", stat: "1 () S 0", want: ""},
		// Bug R2: a stat text with no ")" after the first "(" panicked.
		{name: "empty", stat: "", want: ""},
		// Bug R2: a stat text with no ")" after the first "(" panicked.
		{name: "no close", stat: "12 (qemu", want: ""},
		// Bug R2: a stat text with no ")" after the first "(" panicked.
		{name: "open only", stat: "(", want: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := statName(tt.stat); got != tt.want {
				t.Errorf("statName(%q) = %q, want %q", tt.stat, got, tt.want)
			}
		})
	}
}

func TestProcesses(t *testing.T) {
	full := func(name, uuid string) string {
		return cmdline("qemu-system-x86_64", "-name", name, "-uuid", uuid, "-m", "512")
	}

	batch := map[string]string{
		"1015/stat":    qemuStat(1015),
		"1015/cmdline": full("15", "U15"),
	}
	for pid := 1000; pid < 1015; pid++ {
		batch[fmt.Sprintf("%d/stat", pid)] = fmt.Sprintf("%d (bash) S 1", pid)
	}

	tests := []struct {
		name     string
		files    map[string]string
		procPath string
		want     map[string]QemuProcess
		wantIs   error
	}{
		{
			name: "qemu with name and uuid",
			files: map[string]string{
				"100/stat":    qemuStat(100),
				"100/cmdline": full("7", "U1"),
			},
			want: map[string]QemuProcess{"U1": {PID: 100, UUID: "U1", VMID: "7"}},
		},
		{
			name: "other command",
			files: map[string]string{
				"200/stat":    "200 (bash) S 1",
				"200/cmdline": full("7", "U2"),
			},
			want: map[string]QemuProcess{},
		},
		{
			name: "full binary name matches by its prefix",
			files: map[string]string{
				"201/stat":    "201 (qemu-system-x86_64) S 1",
				"201/cmdline": full("7", "U2"),
			},
			want: map[string]QemuProcess{"U2": {PID: 201, UUID: "U2", VMID: "7"}},
		},
		{
			name: "no uuid",
			files: map[string]string{
				"300/stat":    qemuStat(300),
				"300/cmdline": cmdline("qemu-system-x86_64", "-name", "7"),
			},
			want: map[string]QemuProcess{},
		},
		{
			name: "no name",
			files: map[string]string{
				"301/stat":    qemuStat(301),
				"301/cmdline": cmdline("qemu-system-x86_64", "-uuid", "U"),
			},
			want: map[string]QemuProcess{},
		},
		{
			name: "names that are not PIDs",
			files: map[string]string{
				"self/stat":    qemuStat(1),
				"self/cmdline": full("7", "U"),
				"12a/stat":     qemuStat(12),
				"12a/cmdline":  full("7", "U"),
			},
			want: map[string]QemuProcess{},
		},
		{
			name:  "no stat",
			files: map[string]string{"400/cmdline": full("7", "U")},
			want:  map[string]QemuProcess{},
		},
		{
			name:  "no cmdline",
			files: map[string]string{"500/stat": qemuStat(500)},
			want:  map[string]QemuProcess{},
		},
		{
			// Bug R2: a stat text with no ")" after the first "(" panicked.
			name: "stat with no close",
			files: map[string]string{
				"600/stat":    "600 (qemu-system-x86",
				"600/cmdline": full("7", "U6"),
			},
			want: map[string]QemuProcess{},
		},
		{
			// Bug R3: a cmdline that ended with -name or -uuid panicked.
			name: "cmdline ends with -name",
			files: map[string]string{
				"700/stat":    qemuStat(700),
				"700/cmdline": "qemu\x00-uuid\x00U7\x00-name",
			},
			want: map[string]QemuProcess{},
		},
		{
			name:  "more than one batch",
			files: batch,
			want:  map[string]QemuProcess{"U15": {PID: 1015, UUID: "U15", VMID: "15"}},
		},
		{
			name:     "proc folder missing",
			procPath: "missing",
			wantIs:   fs.ErrNotExist,
		},
		{
			name:     "proc is a file",
			files:    map[string]string{"file": ""},
			procPath: "file",
			wantIs:   syscall.ENOTDIR,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := fakeProc(t, tt.files)
			if tt.procPath != "" {
				procDir = filepath.Join(dir, tt.procPath)
			}

			got, err := processes()
			if tt.wantIs != nil {
				if !errors.Is(err, tt.wantIs) {
					t.Fatalf("processes() error = %v, want errors.Is %v", err, tt.wantIs)
				}

				return
			}

			if err != nil {
				t.Fatalf("processes() error = %v", err)
			}

			if diff := cmp.Diff(tt.want, got); diff != "" {
				t.Errorf("processes() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestCmdlineIDs(t *testing.T) {
	tests := []struct {
		name     string
		cmdline  string
		wantName string
		wantUUID string
	}{
		{
			name:     "name before uuid",
			cmdline:  cmdline("qemu-system-x86_64", "-name", "7", "-uuid", "U", "-m", "512"),
			wantName: "7",
			wantUUID: "U",
		},
		{
			name:     "uuid before name",
			cmdline:  cmdline("qemu-system-x86_64", "-uuid", "U", "-name", "7"),
			wantName: "7",
			wantUUID: "U",
		},
		{
			name:    "neither",
			cmdline: cmdline("qemu-system-x86_64", "-m", "512"),
		},
		{
			// Bug R3: a cmdline that ended with -name or -uuid panicked.
			name:     "ends with -name",
			cmdline:  "qemu\x00-uuid\x00U\x00-name",
			wantUUID: "U",
		},
		{
			// Bug R3: a cmdline that ended with -name or -uuid panicked.
			name:     "ends with -uuid",
			cmdline:  "qemu\x00-name\x007\x00-uuid",
			wantName: "7",
		},
		{
			name:    "empty",
			cmdline: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			name, uuid := cmdlineIDs(tt.cmdline)
			if name != tt.wantName || uuid != tt.wantUUID {
				t.Errorf("cmdlineIDs(%q) = %q, %q, want %q, %q", tt.cmdline, name, uuid, tt.wantName, tt.wantUUID)
			}
		})
	}
}
