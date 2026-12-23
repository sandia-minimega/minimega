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
	"pgregory.net/rapid"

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

// captureLog collects the minilog messages at level and above until the end of
// the test.
func captureLog(t *testing.T, level log.Level) *lockedBuffer {
	t.Helper()

	b := &lockedBuffer{}
	log.AddLogger(t.Name(), b, level, false)

	t.Cleanup(func() { log.DelLogger(t.Name()) })

	return b
}

// goodProcs holds the QEMU processes of the VMs that addGoodVMs adds.
var goodProcs = map[string]string{
	"200/stat":    qemuStat(200),
	"200/cmdline": cmdline("qemu-system-x86_64", "-name", "20", "-uuid", "u-same"),
	"300/stat":    qemuStat(300),
	"300/cmdline": cmdline("qemu-system-x86_64", "-name", "30", "-uuid", "u-other"),
}

// goodVMs is what RecoverVMs finds for the VMs that addGoodVMs adds.
var goodVMs = map[string][]MinimegaQemuKVM{
	"a": {{
		QemuProcess: QemuProcess{PID: 200, UUID: "u-same", VMID: "20"},
		Namespace:   "a",
		State:       "RUNNING",
	}},
	"b": {{
		QemuProcess: QemuProcess{PID: 300, UUID: "u-other", VMID: "30"},
		Namespace:   "b",
		State:       "RUNNING",
	}},
}

// addGoodVMs adds one running VM to namespace a and one to namespace b, which
// a test puts next to a VM or a path that RecoverVMs skips.
func addGoodVMs(t *testing.T, root string) {
	t.Helper()

	addVM(t, root, "a", "u-same", "20", ptr("RUNNING"))
	addVM(t, root, "b", "u-other", "30", ptr("RUNNING"))
}

// deepDir makes depth nested folders under parent, with a full path longer
// than PATH_MAX, so that the walk gets an error even when the test runs as root.
func deepDir(t *testing.T, parent string, depth int) {
	t.Helper()

	if err := os.MkdirAll(parent, 0o755); err != nil {
		t.Fatal(err)
	}

	r, err := os.OpenRoot(parent)
	if err != nil {
		t.Fatal(err)
	}

	name := strings.Repeat("d", 200)

	for i := 0; i < depth; i++ {
		if err := r.Mkdir(name, 0o755); err != nil {
			r.Close()
			t.Fatal(err)
		}

		next, err := r.OpenRoot(name)
		r.Close()

		if err != nil {
			t.Fatal(err)
		}

		r = next
	}

	r.Close()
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
		errPrefix string
		errIs     error
		wantLog   string
		warn      bool // wantLog is a warning, and not an error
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
			errIs:     syscall.ENOTDIR,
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
			// Bug: a VM whose QEMU process had another VM ID stopped the recovery of all VMs.
			name: "VMID mismatch",
			setup: func(t *testing.T) string {
				t.Helper()

				root := newRoot(t)
				addVM(t, root, "a", "u-run", "1", ptr("RUNNING"))
				addGoodVMs(t, root)
				fakeProc(t, map[string]string{
					"100/stat":    qemuStat(100),
					"100/cmdline": cmdline("qemu-system-x86_64", "-name", "9", "-uuid", "u-run"),
					"200/stat":    qemuStat(200),
					"200/cmdline": cmdline("qemu-system-x86_64", "-name", "20", "-uuid", "u-same"),
					"300/stat":    qemuStat(300),
					"300/cmdline": cmdline("qemu-system-x86_64", "-name", "30", "-uuid", "u-other"),
				})

				return root
			},
			want:    goodVMs,
			wantLog: "vm u-run in namespace a has ID 1, but its QEMU process 100 has ID 9 -- skipping",
		},
		{
			// Bug: a state file that could not be read stopped the recovery of all VMs.
			name: "state read error",
			setup: func(t *testing.T) string {
				t.Helper()

				root := newRoot(t)
				addVM(t, root, "a", "u-run", "1", nil)
				if err := os.Mkdir(filepath.Join(root, "1", "state"), 0o755); err != nil {
					t.Fatal(err)
				}

				addGoodVMs(t, root)
				fakeProc(t, goodProcs)

				return root
			},
			want:    goodVMs,
			wantLog: "vm u-run in namespace a has a state file that cannot be read: read %ROOT%/1/state: is a directory -- skipping",
		},
		{
			// Bug: a walk error under a namespace folder stopped the recovery of all VMs.
			name: "path too long under a namespace",
			setup: func(t *testing.T) string {
				t.Helper()

				root := newRoot(t)
				addGoodVMs(t, root)
				deepDir(t, filepath.Join(root, "namespaces", "a"), 25)
				fakeProc(t, goodProcs)

				return root
			},
			want:    goodVMs,
			wantLog: ": file name too long -- skipping",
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
			warn:    true,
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
			// Bug: the log hid a skipped VM, because the default level is ERROR.
			level := log.ERROR
			if tt.warn {
				level = log.WARN
			}

			logs := captureLog(t, level)
			root := tt.setup(t)

			got, err := RecoverVMs(root)

			if tt.errPrefix == "" {
				if err != nil {
					t.Fatalf("RecoverVMs() error = %v, want nil", err)
				}
			} else {
				if err == nil {
					t.Fatalf("RecoverVMs() error = nil, want an error")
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

			wantLog := strings.ReplaceAll(tt.wantLog, "%ROOT%", root)
			if wantLog != "" && !strings.Contains(logs.String(), wantLog) {
				t.Errorf("log = %q, want it to contain %q", logs.String(), wantLog)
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
		{name: "no open", stat: "x) S 0", want: "x"},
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
				"-5/stat":      qemuStat(5),
				"-5/cmdline":   full("7", "U"),
			},
			want: map[string]QemuProcess{},
		},
		{
			name: "names that start with 0 or 9",
			files: map[string]string{
				"0/stat":      qemuStat(0),
				"0/cmdline":   full("1", "U0"),
				"900/stat":    qemuStat(900),
				"900/cmdline": full("2", "U900"),
			},
			want: map[string]QemuProcess{
				"U0":   {PID: 0, UUID: "U0", VMID: "1"},
				"U900": {PID: 900, UUID: "U900", VMID: "2"},
			},
		},
		{
			name: "a name with leading zeros is read by its name",
			files: map[string]string{
				"0012/stat":    qemuStat(12),
				"0012/cmdline": full("7", "U"),
				"12/stat":      "12 (bash) S 1",
				"12/cmdline":   full("8", "V"),
				"0034/cmdline": full("9", "W"),
				"34/stat":      qemuStat(34),
				"34/cmdline":   full("34", "U34"),
			},
			want: map[string]QemuProcess{
				"U":   {PID: 12, UUID: "U", VMID: "7"},
				"U34": {PID: 34, UUID: "U34", VMID: "34"},
			},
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
			name:     "last -name wins",
			cmdline:  "-name\x00a\x00-name\x00b\x00-uuid\x00u\x00",
			wantName: "b",
			wantUUID: "u",
		},
		{
			name:     "last -uuid wins",
			cmdline:  "-uuid\x00x\x00-name\x007\x00-uuid\x00y\x00",
			wantName: "7",
			wantUUID: "y",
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

func TestCmdlineIDsRoundTrip(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		filler := rapid.StringMatching(`[a-z0-9=,.-]{1,8}`).Filter(func(s string) bool {
			return s != "-name" && s != "-uuid"
		})

		fillers := rapid.SliceOf(filler).Draw(t, "fillers")
		name := rapid.StringMatching(`[0-9]{1,4}`).Draw(t, "name")
		uuid := rapid.StringMatching(`[0-9a-f-]{1,36}`).Draw(t, "uuid")

		units := make([][]string, 0, len(fillers)+2)
		for _, f := range fillers {
			units = append(units, []string{f})
		}

		for _, pair := range [][]string{{"-name", name}, {"-uuid", uuid}} {
			i := rapid.IntRange(0, len(units)).Draw(t, "position")
			units = append(units[:i], append([][]string{pair}, units[i:]...)...)
		}

		var args []string
		for _, u := range units {
			args = append(args, u...)
		}

		text := strings.Join(args, "\x00")
		if rapid.Bool().Draw(t, "trailing NUL") {
			text += "\x00"
		}

		gotName, gotUUID := cmdlineIDs(text)
		if gotName != name || gotUUID != uuid {
			t.Fatalf("cmdlineIDs(%q) = %q, %q, want %q, %q", text, gotName, gotUUID, name, uuid)
		}
	})
}

func FuzzStatName(f *testing.F) {
	for _, seed := range []string{qemuStat(1234), "", "(", ")", "12 (qemu", "x)", "((()))", "1 (a) b) S"} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, stat string) {
		got := statName(stat)

		if strings.Contains(got, ")") {
			t.Errorf("statName(%q) = %q, which has a )", stat, got)
		}

		if got != "" && !strings.Contains(stat, got+")") {
			t.Errorf("statName(%q) = %q, which is not followed by ) in the input", stat, got)
		}
	})
}

func FuzzCmdlineIDs(f *testing.F) {
	seeds := []string{
		cmdline("qemu-system-x86_64", "-name", "7", "-uuid", "U"),
		"-name",
		"-uuid",
		"",
		"\x00",
		"-name\x00a\x00-name\x00b\x00-uuid\x00u\x00",
		"x\x00-uuid\x00u\x00-name",
	}
	for _, seed := range seeds {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, text string) {
		name, uuid := cmdlineIDs(text)
		args := strings.Split(text, "\x00")

		for _, opt := range []struct{ flag, value string }{{"-name", name}, {"-uuid", uuid}} {
			if opt.value == "" {
				continue
			}

			found := false
			for i := 0; i+1 < len(args); i++ {
				if args[i] == opt.flag && args[i+1] == opt.value {
					found = true

					break
				}
			}

			if !found {
				t.Errorf("cmdlineIDs(%q) gives %s %q, which is not in the input", text, opt.flag, opt.value)
			}
		}
	})
}

func TestRecoverVMs(t *testing.T) {
	logs := captureLog(t, log.WARN)

	fakeProc(t, map[string]string{
		"100/stat":    qemuStat(100),
		"100/cmdline": cmdline("qemu-system-x86_64", "-name", "1", "-uuid", "u-run"),
		"101/stat":    qemuStat(101),
		"101/cmdline": cmdline("qemu-system-x86_64", "-name", "2", "-uuid", "u-pause"),
		"102/stat":    qemuStat(102),
		"102/cmdline": cmdline("qemu-system-x86_64", "-name", "3", "-uuid", "u-build"),
		"105/stat":    qemuStat(105),
		"105/cmdline": cmdline("qemu-system-x86_64", "-name", "5", "-uuid", "u-quit"),
		"106/stat":    qemuStat(106),
		"106/cmdline": cmdline("qemu-system-x86_64", "-name", "8", "-uuid", "u-err-run"),
		"107/stat":    qemuStat(107),
		"107/cmdline": cmdline("qemu-system-x86_64", "-name", "99", "-uuid", "u-err-id"),
	})

	root := newRoot(t)
	addVM(t, root, "a", "u-build", "3", nil)
	addVM(t, root, "a", "u-gone", "4", ptr("RUNNING"))
	addVM(t, root, "a", "u-pause", "2", ptr("PAUSED"))
	addVM(t, root, "a", "u-run", "1", ptr("RUNNING\n"))
	addVM(t, root, "b", "u-err", "6", ptr("ERROR"))
	addVM(t, root, "b", "u-err-id", "9", ptr("ERROR"))
	addVM(t, root, "b", "u-err-run", "8", ptr("ERROR"))
	addVM(t, root, "b", "u-nobuild", "7", nil)
	addVM(t, root, "b", "u-quit", "5", ptr("QUIT"))

	if err := os.Symlink(filepath.Join(root, "99"), filepath.Join(root, "namespaces", "b", "u-dangling")); err != nil {
		t.Fatal(err)
	}

	vm := func(ns, uuid, vmid, state string, pid int) MinimegaQemuKVM {
		return MinimegaQemuKVM{
			QemuProcess: QemuProcess{PID: pid, UUID: uuid, VMID: vmid},
			Namespace:   ns,
			State:       state,
		}
	}

	want := map[string][]MinimegaQemuKVM{
		"a": {
			vm("a", "u-build", "3", "BUILDING", 102),
			vm("a", "u-gone", "4", "QUIT", 0),
			vm("a", "u-pause", "2", "PAUSED", 101),
			vm("a", "u-run", "1", "RUNNING", 100),
		},
		"b": {
			vm("b", "u-err", "6", "ERROR", 0),
			vm("b", "u-err-id", "9", "ERROR", 0),
			// Bug: the QEMU of a VM in ERROR or QUIT had no owner.
			vm("b", "u-err-run", "8", "PAUSED", 106),
			vm("b", "u-nobuild", "7", "QUIT", 0),
			vm("b", "u-quit", "5", "PAUSED", 105),
		},
	}

	got, err := RecoverVMs(root)
	if err != nil {
		t.Fatalf("RecoverVMs() error = %v", err)
	}

	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("RecoverVMs() mismatch (-want +got):\n%s", diff)
	}

	const wantLog = "vm u-dangling in namespace b doesn't have a valid ID -- skipping"
	if !strings.Contains(logs.String(), wantLog) {
		t.Errorf("log = %q, want it to contain %q", logs.String(), wantLog)
	}
}

// Bug: a namespace folder that could not be read stopped the recovery of all VMs.
func TestRecoverVMsWalkError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a folder with mode 000")
	}

	logs := captureLog(t, log.ERROR)
	fakeProc(t, goodProcs)

	root := newRoot(t)
	addVM(t, root, "b", "u-other", "30", ptr("RUNNING"))

	dir := filepath.Join(root, "namespaces", "a")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(dir, 0o000); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })

	got, err := RecoverVMs(root)
	if err != nil {
		t.Fatalf("RecoverVMs() error = %v, want nil", err)
	}

	want := map[string][]MinimegaQemuKVM{"b": goodVMs["b"]}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("RecoverVMs() mismatch (-want +got):\n%s", diff)
	}

	wantLog := fmt.Sprintf("cannot read a in namespaces: open %s: permission denied -- skipping", dir)
	if !strings.Contains(logs.String(), wantLog) {
		t.Errorf("log = %q, want it to contain %q", logs.String(), wantLog)
	}
}

func TestRecoverVMsNamespacesWalkError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a folder with mode 000")
	}

	fakeProc(t, nil)

	root := newRoot(t)
	addVM(t, root, "b", "u-other", "30", ptr("RUNNING"))

	dir := filepath.Join(root, "namespaces")
	if err := os.Chmod(dir, 0o000); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })

	got, err := RecoverVMs(root)
	if !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("RecoverVMs() error = %v, want errors.Is %v", err, fs.ErrPermission)
	}

	if !strings.HasPrefix(err.Error(), "recovering vms: ") {
		t.Errorf("RecoverVMs() error = %q, want the prefix %q", err, "recovering vms: ")
	}

	if got != nil {
		t.Errorf("RecoverVMs() = %v, want nil", got)
	}
}

// Bug: with a root behind a link, no VM had its ID, and a VM with a QEMU was
// skipped.
func TestRecoverVMsLinkedRoot(t *testing.T) {
	logs := captureLog(t, log.WARN)
	fakeProc(t, map[string]string{
		"100/stat":    qemuStat(100),
		"100/cmdline": cmdline("qemu-system-x86_64", "-name", "1", "-uuid", "u-run"),
	})

	dir := newRoot(t)
	root := filepath.Join(dir, "link")
	if err := os.Symlink(filepath.Join(dir, "base"), root); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "base"), 0o755); err != nil {
		t.Fatal(err)
	}
	addVM(t, root, "a", "u-quit", "2", ptr("QUIT"))
	addVM(t, root, "a", "u-run", "1", ptr("RUNNING"))

	got, err := RecoverVMs(root)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]MinimegaQemuKVM{"a": {
		{QemuProcess: QemuProcess{UUID: "u-quit", VMID: "2"}, Namespace: "a", State: "QUIT"},
		{QemuProcess: QemuProcess{PID: 100, UUID: "u-run", VMID: "1"}, Namespace: "a", State: "RUNNING"},
	}}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("RecoverVMs() mismatch (-want +got):\n%s", diff)
	}
	if logs.String() != "" {
		t.Errorf("log = %q, want none", logs.String())
	}
}

// Bug: a link to a folder that is not the folder of a VM gave a VM with the ID 0.
func TestRecoverVMsNotAVMFolder(t *testing.T) {
	logs := captureLog(t, log.ERROR)
	fakeProc(t, nil)

	root := newRoot(t)
	addVM(t, root, "a", "u-good", "3", ptr("QUIT"))
	outside := newRoot(t)

	links := map[string]string{
		"u-outside": outside,
		"u-parent":  filepath.Dir(root),
		"u-root":    root,
		"u-deeper":  filepath.Join(root, "3", "4"),
		"u-name":    filepath.Join(root, "namespaces"),
	}
	if err := os.Mkdir(links["u-deeper"], 0o755); err != nil {
		t.Fatal(err)
	}
	for uuid, target := range links {
		if err := os.Symlink(target, filepath.Join(root, "namespaces", "a", uuid)); err != nil {
			t.Fatal(err)
		}
	}

	got, err := RecoverVMs(root)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]MinimegaQemuKVM{"a": {{QemuProcess: QemuProcess{UUID: "u-good", VMID: "3"}, Namespace: "a", State: "QUIT"}}}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("RecoverVMs() mismatch (-want +got):\n%s", diff)
	}
	for uuid, target := range links {
		if want := fmt.Sprintf("vm %s in namespace a has the folder %s, which has no VM ID -- skipping", uuid, target); !strings.Contains(logs.String(), want) {
			t.Errorf("log = %q, want it to contain %q", logs.String(), want)
		}
	}
}
