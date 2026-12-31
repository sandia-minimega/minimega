// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package nbd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"pgregory.net/rapid"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/internal/testenv"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

var errFake = errors.New("fake failure")

// fakeEnv replaces the folders, the command runner, and the timer of the
// package, and records each command and each sleep.
type fakeEnv struct {
	dev, lock, sysBlock string

	mu     sync.Mutex
	calls  [][]string
	sleeps []time.Duration

	run   func(args []string) (string, error)
	slept func()
}

// newEnv points the seams at three new folders under t.TempDir and puts the
// old values back in a cleanup.
func newEnv(t testing.TB) *fakeEnv {
	t.Helper()

	root := t.TempDir()
	e := &fakeEnv{
		dev:      filepath.Join(root, "dev"),
		lock:     filepath.Join(root, "lock"),
		sysBlock: filepath.Join(root, "sys-block"),
	}

	for _, dir := range []string{e.dev, e.lock, e.sysBlock} {
		mkdirAll(t, dir)
	}

	oldDev, oldLock, oldSysBlock, oldMaxPart := devDir, lockDir, sysBlockDir, maxPartPath
	oldRun, oldAfter := runCommand, after

	t.Cleanup(func() {
		devDir, lockDir, sysBlockDir, maxPartPath = oldDev, oldLock, oldSysBlock, oldMaxPart
		runCommand, after = oldRun, oldAfter
	})

	devDir, lockDir, sysBlockDir = e.dev, e.lock, e.sysBlock
	maxPartPath = filepath.Join(root, "missing-max_part")

	runCommand = func(args ...string) (string, error) {
		e.mu.Lock()
		e.calls = append(e.calls, append([]string(nil), args...))
		run := e.run
		e.mu.Unlock()

		if run == nil {
			return "", nil
		}

		return run(args)
	}

	after = func(d time.Duration) <-chan time.Time {
		e.mu.Lock()
		e.sleeps = append(e.sleeps, d)
		slept := e.slept
		e.mu.Unlock()

		if slept != nil {
			slept()
		}

		return time.After(0)
	}

	return e
}

// recorded returns a copy of the recorded commands and sleeps.
func (e *fakeEnv) recorded() ([][]string, []time.Duration) {
	e.mu.Lock()
	defer e.mu.Unlock()

	return append([][]string(nil), e.calls...), append([]time.Duration(nil), e.sleeps...)
}

// addDev creates an empty file in the fake /dev for each name.
func (e *fakeEnv) addDev(t testing.TB, names ...string) {
	t.Helper()

	for _, name := range names {
		writeFile(t, filepath.Join(e.dev, name))
	}
}

// lockFile creates the qemu-nbd lock file of dev.
func (e *fakeEnv) lockFile(t testing.TB, dev string) {
	t.Helper()

	writeFile(t, filepath.Join(e.lock, "qemu-nbd-"+dev))
}

// pidFile creates the pid file of dev in the fake /sys/block.
func (e *fakeEnv) pidFile(t testing.TB, dev string) {
	t.Helper()

	mkdirAll(t, filepath.Join(e.sysBlock, dev))
	writeFile(t, filepath.Join(e.sysBlock, dev, "pid"))
}

// lockedBuffer is a bytes.Buffer that is safe for the logger and the test to
// use at the same time.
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

// captureLog adds a minilog logger at the warn level that writes to the
// returned buffer, and removes it in a cleanup.
func captureLog(t testing.TB) *lockedBuffer {
	t.Helper()

	buf := &lockedBuffer{}
	log.AddLogger(t.Name(), buf, log.WARN, false)
	t.Cleanup(func() { log.DelLogger(t.Name()) })

	return buf
}

func writeFile(t testing.TB, path string) {
	t.Helper()

	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
}

func mkdirAll(t testing.TB, dir string) {
	t.Helper()

	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestProcessWrapper(t *testing.T) {
	testenv.RequireCommands(t, "echo", "sh")

	tests := []struct {
		name     string
		args     []string
		want     []string
		wantErr  string
		wantExit int
		wantIs   error
	}{
		{name: "no arguments", wantErr: "empty argument list"},
		{name: "echo", args: []string{"echo", "hello"}, want: []string{"hello\n"}},
		{
			name:     "stdout and stderr with exit code",
			args:     []string{"sh", "-c", "echo out; echo err >&2; exit 3"},
			want:     []string{"out\n", "err\n"},
			wantExit: 3,
		},
		{name: "missing command", args: []string{"/nonexistent/cmd"}, wantIs: fs.ErrNotExist},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := processWrapper(tt.args...)

			if tt.want == nil && out != "" {
				t.Errorf("processWrapper() output = %q, want empty", out)
			}

			for _, w := range tt.want {
				if !strings.Contains(out, w) {
					t.Errorf("processWrapper() output = %q, want it to contain %q", out, w)
				}
			}

			switch {
			case tt.wantErr != "":
				if err == nil || err.Error() != tt.wantErr {
					t.Errorf("processWrapper() error = %v, want %q", err, tt.wantErr)
				}
			case tt.wantExit != 0:
				var exitErr *exec.ExitError
				if !errors.As(err, &exitErr) || exitErr.ExitCode() != tt.wantExit {
					t.Errorf("processWrapper() error = %v, want exit code %d", err, tt.wantExit)
				}
			case tt.wantIs != nil:
				if !errors.Is(err, tt.wantIs) {
					t.Errorf("errors.Is(%v, %v) = false, want true", err, tt.wantIs)
				}
			default:
				if err != nil {
					t.Errorf("processWrapper() error = %v, want nil", err)
				}
			}
		})
	}
}

// byCommand returns a runner that answers each command by its name.
func byCommand(answers map[string]func() (string, error)) func([]string) (string, error) {
	return func(args []string) (string, error) {
		if answer, ok := answers[args[0]]; ok {
			return answer()
		}

		return "", fmt.Errorf("unexpected command %v", args)
	}
}

func TestModprobe(t *testing.T) {
	ok := func() (string, error) { return "", nil }
	lsmodNBD := func() (string, error) { return "Module Size Used by\nnbd 65536 0\n", nil }
	modprobe := []string{"modprobe", "nbd", "max_part=10"}

	tests := []struct {
		name      string
		answers   map[string]func() (string, error)
		wantCalls [][]string
		wantErr   string
		wantIs    error
	}{
		{
			name:      "loads",
			answers:   map[string]func() (string, error){"modprobe": ok, "lsmod": lsmodNBD},
			wantCalls: [][]string{modprobe, {"lsmod"}},
		},
		{
			name: "modprobe fails",
			answers: map[string]func() (string, error){
				"modprobe": func() (string, error) { return "modprobe: FATAL\n", errFake },
				"lsmod":    lsmodNBD,
			},
			wantCalls: [][]string{modprobe},
			wantIs:    errFake,
		},
		{
			name: "module missing",
			answers: map[string]func() (string, error){
				"modprobe": ok,
				"lsmod":    func() (string, error) { return "Module Size Used by\nloop 1 0\n", nil },
			},
			wantCalls: [][]string{modprobe, {"lsmod"}},
			wantErr:   "add module 'nbd'",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			e.run = byCommand(tt.answers)

			err := Modprobe()

			calls, _ := e.recorded()
			if diff := cmp.Diff(tt.wantCalls, calls); diff != "" {
				t.Errorf("calls (-want +got):\n%s", diff)
			}

			checkErr(t, err, tt.wantErr, tt.wantIs)
		})
	}
}

// checkErr fails t when err does not have the text wantErr or does not wrap
// wantIs. With neither set, err must be nil.
func checkErr(t *testing.T, err error, wantErr string, wantIs error) {
	t.Helper()

	if wantErr == "" && wantIs == nil {
		if err != nil {
			t.Fatalf("error = %v, want nil", err)
		}

		return
	}

	if wantErr != "" && (err == nil || err.Error() != wantErr) {
		t.Fatalf("error = %v, want %q", err, wantErr)
	}

	if wantIs != nil && !errors.Is(err, wantIs) {
		t.Fatalf("errors.Is(%v, %v) = false, want true", err, wantIs)
	}
}

func TestReady(t *testing.T) {
	const warning = "no max_part parameter set for module nbd"

	tests := []struct {
		name     string
		out      string
		runErr   error
		maxPart  bool
		wantErr  string
		wantIs   error
		wantWarn bool
	}{
		{name: "loaded with max_part", out: "nbd 65536 0\n", maxPart: true},
		{name: "loaded without max_part", out: "nbd 65536 0\n", wantWarn: true},
		{name: "not loaded", out: "loop 1 0\n", maxPart: true, wantErr: "add module 'nbd'"},
		{name: "lsmod fails", runErr: errFake, maxPart: true, wantIs: errFake},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			buf := captureLog(t)
			e.run = func([]string) (string, error) { return tt.out, tt.runErr }

			if tt.maxPart {
				writeFile(t, maxPartPath)
			}

			err := Ready()

			calls, _ := e.recorded()
			if diff := cmp.Diff([][]string{{"lsmod"}}, calls); diff != "" {
				t.Errorf("calls (-want +got):\n%s", diff)
			}

			checkErr(t, err, tt.wantErr, tt.wantIs)

			if got := strings.Contains(buf.String(), warning); got != tt.wantWarn {
				t.Errorf("log %q contains %q = %v, want %v", buf.String(), warning, got, tt.wantWarn)
			}
		})
	}
}

func TestGetDevice(t *testing.T) {
	tests := []struct {
		name    string
		devs    []string
		locks   []string
		pids    []string
		setup   func(t *testing.T, e *fakeEnv)
		wantDev string
		wantIs  error
	}{
		{name: "first free", devs: []string{"nbd0", "nbd1"}, wantDev: "nbd0"},
		{name: "skips other names", devs: []string{"loop0", "nbd0p1", "nbd1", "sda"}, wantDev: "nbd1"},
		{name: "lock file marks in use", devs: []string{"nbd0", "nbd1"}, locks: []string{"nbd0"}, wantDev: "nbd1"},
		{name: "pid file marks in use", devs: []string{"nbd0", "nbd1"}, pids: []string{"nbd0"}, wantDev: "nbd1"},
		{name: "name order", devs: []string{"nbd2", "nbd10"}, wantDev: "nbd10"},
		{name: "all in use", devs: []string{"nbd0"}, locks: []string{"nbd0"}, wantIs: ErrNoDeviceAvailable},
		{name: "no nbd", devs: []string{"sda"}, wantIs: ErrNoDeviceAvailable},
		{
			name: "other stat error marks in use",
			devs: []string{"nbd0"},
			setup: func(t *testing.T, e *fakeEnv) {
				lockDir = filepath.Join(e.lock, "file")
				writeFile(t, lockDir)
			},
			wantIs: ErrNoDeviceAvailable,
		},
		{
			name: "dev folder missing",
			setup: func(_ *testing.T, e *fakeEnv) {
				devDir = filepath.Join(e.dev, "missing")
			},
			wantIs: fs.ErrNotExist,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			e.addDev(t, tt.devs...)

			for _, dev := range tt.locks {
				e.lockFile(t, dev)
			}

			for _, dev := range tt.pids {
				e.pidFile(t, dev)
			}

			if tt.setup != nil {
				tt.setup(t, e)
			}

			got, err := GetDevice()

			wantDev := ""
			if tt.wantDev != "" {
				wantDev = filepath.Join(e.dev, tt.wantDev)
			}

			if got != wantDev {
				t.Errorf("GetDevice() = %q, want %q", got, wantDev)
			}

			checkErr(t, err, "", tt.wantIs)

			if tt.wantIs == fs.ErrNotExist && errors.Is(err, ErrNoDeviceAvailable) {
				t.Errorf("GetDevice() error = %v, want an error other than ErrNoDeviceAvailable", err)
			}
		})
	}
}

func TestGetDeviceModel(t *testing.T) {
	names := []string{"nbd0", "nbd1", "nbd2", "nbd10", "nbd15", "nbd0p1", "nbd1p2", "nbd-pipe", "sda", "sda1", "loop0"}
	root := t.TempDir()

	rapid.Check(t, func(rt *rapid.T) {
		chosen := rapid.SliceOfNDistinct(rapid.SampledFrom(names), 0, len(names), rapid.ID[string]).Draw(rt, "names")
		locked := map[string]bool{}
		pid := map[string]bool{}

		dir, err := os.MkdirTemp(root, "iter")
		if err != nil {
			rt.Fatal(err)
		}

		dev := filepath.Join(dir, "dev")
		lock := filepath.Join(dir, "lock")
		sysBlock := filepath.Join(dir, "sys-block")

		for _, d := range []string{dev, lock, sysBlock} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				rt.Fatal(err)
			}
		}

		for _, name := range chosen {
			locked[name] = rapid.Bool().Draw(rt, "lock "+name)
			pid[name] = rapid.Bool().Draw(rt, "pid "+name)

			files := []string{filepath.Join(dev, name)}
			if locked[name] {
				files = append(files, filepath.Join(lock, "qemu-nbd-"+name))
			}

			if pid[name] {
				if err := os.MkdirAll(filepath.Join(sysBlock, name), 0o755); err != nil {
					rt.Fatal(err)
				}

				files = append(files, filepath.Join(sysBlock, name, "pid"))
			}

			for _, f := range files {
				if err := os.WriteFile(f, nil, 0o644); err != nil {
					rt.Fatal(err)
				}
			}
		}

		oldDev, oldLock, oldSysBlock := devDir, lockDir, sysBlockDir
		rt.Cleanup(func() { devDir, lockDir, sysBlockDir = oldDev, oldLock, oldSysBlock })

		devDir, lockDir, sysBlockDir = dev, lock, sysBlock

		sorted := append([]string(nil), chosen...)
		sort.Strings(sorted)

		want := ""
		for _, name := range sorted {
			if strings.Contains(name, "nbd") && !strings.Contains(name, "p") && !locked[name] && !pid[name] {
				want = filepath.Join(dev, name)

				break
			}
		}

		got, err := GetDevice()
		if want == "" {
			if got != "" || !errors.Is(err, ErrNoDeviceAvailable) {
				rt.Fatalf("GetDevice() = %q, %v, want ErrNoDeviceAvailable", got, err)
			}

			return
		}

		if got != want || err != nil {
			rt.Fatalf("GetDevice() = %q, %v, want %q, nil", got, err, want)
		}
	})
}

func TestDisconnectDevice(t *testing.T) {
	tests := []struct {
		name    string
		out     string
		err     error
		wantErr string
		wantIs  error
	}{
		{name: "disconnects"},
		{name: "fails with output", out: "busy\n", err: errFake, wantErr: "unable to disconnect nbd: busy\n"},
		// Bug N2: DisconnectDevice dropped the error of qemu-nbd when it printed nothing.
		{name: "fails with no output", err: errFake, wantErr: "unable to disconnect nbd: fake failure", wantIs: errFake},
		{name: "fails with white space output", out: "\n", err: errFake, wantErr: "unable to disconnect nbd: fake failure", wantIs: errFake},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			e.run = func([]string) (string, error) { return tt.out, tt.err }

			err := DisconnectDevice("/dev/nbd0")

			calls, _ := e.recorded()
			if diff := cmp.Diff([][]string{{"qemu-nbd", "-d", "/dev/nbd0"}}, calls); diff != "" {
				t.Errorf("calls (-want +got):\n%s", diff)
			}

			checkErr(t, err, tt.wantErr, tt.wantIs)
		})
	}
}

func TestConnectImage(t *testing.T) {
	ok := func([]string) (string, error) { return "", nil }

	tests := []struct {
		name     string
		readOnly bool
		setup    func(t *testing.T, e *fakeEnv)
		wantDev  string
		wantArgs [][]string
		sleeps   []time.Duration
		wantErr  string
		wantIs   error
	}{
		{
			name: "first try",
			setup: func(t *testing.T, e *fakeEnv) {
				e.addDev(t, "nbd0")
				e.run = ok
			},
			wantDev:  "nbd0",
			wantArgs: [][]string{{"qemu-nbd", "-c", "<dev>/nbd0", "img"}},
		},
		{
			name:     "read-only",
			readOnly: true,
			setup: func(t *testing.T, e *fakeEnv) {
				e.addDev(t, "nbd0")
				e.run = ok
			},
			wantDev:  "nbd0",
			wantArgs: [][]string{{"qemu-nbd", "--read-only", "-c", "<dev>/nbd0", "img"}},
		},
		{
			name: "claimed since the check",
			setup: func(t *testing.T, e *fakeEnv) {
				e.addDev(t, "nbd0", "nbd1")

				first := true
				e.run = func([]string) (string, error) {
					if !first {
						return "", nil
					}

					first = false
					e.lockFile(t, "nbd0")

					return "busy", errFake
				}
			},
			wantDev: "nbd1",
			wantArgs: [][]string{
				{"qemu-nbd", "-c", "<dev>/nbd0", "img"},
				{"qemu-nbd", "-c", "<dev>/nbd1", "img"},
			},
			sleeps: []time.Duration{time.Second},
		},
		{
			// Bug: connectImage did not wait for the last qemu-nbd to unlock the image.
			name: "image unlocked after a wait",
			setup: func(t *testing.T, e *fakeEnv) {
				e.addDev(t, "nbd0")

				locked := true
				e.slept = func() { locked = false }
				e.run = func([]string) (string, error) {
					if locked {
						return `Failed to get shared "write" lock`, errFake
					}

					return "", nil
				}
			},
			wantDev: "nbd0",
			wantArgs: [][]string{
				{"qemu-nbd", "-c", "<dev>/nbd0", "img"},
				{"qemu-nbd", "-c", "<dev>/nbd0", "img"},
			},
			sleeps: []time.Duration{time.Second},
		},
		{
			name: "qemu-nbd always fails",
			setup: func(t *testing.T, e *fakeEnv) {
				e.addDev(t, "nbd0")
				e.run = func([]string) (string, error) { return "busy", errFake }
			},
			wantArgs: [][]string{
				{"qemu-nbd", "-c", "<dev>/nbd0", "img"},
				{"qemu-nbd", "-c", "<dev>/nbd0", "img"},
				{"qemu-nbd", "-c", "<dev>/nbd0", "img"},
			},
			sleeps:  []time.Duration{time.Second, time.Second},
			wantErr: "unable to connect to nbd: busy",
		},
		{
			// Bug N3: connectImage dropped the error of qemu-nbd when it printed nothing.
			name: "no output from qemu-nbd",
			setup: func(t *testing.T, e *fakeEnv) {
				e.addDev(t, "nbd0")
				e.run = func([]string) (string, error) { return "", errFake }
			},
			wantArgs: [][]string{
				{"qemu-nbd", "-c", "<dev>/nbd0", "img"},
				{"qemu-nbd", "-c", "<dev>/nbd0", "img"},
				{"qemu-nbd", "-c", "<dev>/nbd0", "img"},
			},
			sleeps:  []time.Duration{time.Second, time.Second},
			wantErr: "unable to connect to nbd: fake failure",
			wantIs:  errFake,
		},
		{
			name: "white space output from qemu-nbd",
			setup: func(t *testing.T, e *fakeEnv) {
				e.addDev(t, "nbd0")
				e.run = func([]string) (string, error) { return " \n", errFake }
			},
			wantArgs: [][]string{
				{"qemu-nbd", "-c", "<dev>/nbd0", "img"},
				{"qemu-nbd", "-c", "<dev>/nbd0", "img"},
				{"qemu-nbd", "-c", "<dev>/nbd0", "img"},
			},
			sleeps:  []time.Duration{time.Second, time.Second},
			wantErr: "unable to connect to nbd: fake failure",
			wantIs:  errFake,
		},
		{
			// Bug: connectImage slept after the last attempt before it returned the error.
			name:    "no device on any attempt",
			setup:   func(*testing.T, *fakeEnv) {},
			sleeps:  []time.Duration{10 * time.Second, 10 * time.Second},
			wantErr: ErrNoDeviceAvailable.Error(),
			wantIs:  ErrNoDeviceAvailable,
		},
		{
			name: "device frees after a wait",
			setup: func(t *testing.T, e *fakeEnv) {
				e.addDev(t, "nbd0")
				e.lockFile(t, "nbd0")
				e.slept = func() {
					if err := os.Remove(filepath.Join(e.lock, "qemu-nbd-nbd0")); err != nil {
						t.Error(err)
					}
				}
				e.run = ok
			},
			wantDev:  "nbd0",
			wantArgs: [][]string{{"qemu-nbd", "-c", "<dev>/nbd0", "img"}},
			sleeps:   []time.Duration{10 * time.Second},
		},
		{
			name: "dev folder missing",
			setup: func(_ *testing.T, e *fakeEnv) {
				devDir = filepath.Join(e.dev, "missing")
			},
			wantIs: fs.ErrNotExist,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			tt.setup(t, e)

			connect := ConnectImage
			if tt.readOnly {
				connect = ConnectImageReadOnly
			}

			got, err := connect("img")

			wantDev := ""
			if tt.wantDev != "" {
				wantDev = filepath.Join(e.dev, tt.wantDev)
			}

			if got != wantDev {
				t.Errorf("connect() path = %q, want %q", got, wantDev)
			}

			var wantArgs [][]string
			for _, args := range tt.wantArgs {
				var a []string
				for _, arg := range args {
					a = append(a, strings.ReplaceAll(arg, "<dev>", e.dev))
				}

				wantArgs = append(wantArgs, a)
			}

			calls, sleeps := e.recorded()
			if diff := cmp.Diff(wantArgs, calls); diff != "" {
				t.Errorf("calls (-want +got):\n%s", diff)
			}

			if diff := cmp.Diff(tt.sleeps, sleeps); diff != "" {
				t.Errorf("sleeps (-want +got):\n%s", diff)
			}

			checkErr(t, err, tt.wantErr, tt.wantIs)
		})
	}
}

// The end of the context ends the wait before a retry.
func TestConnectImageContext(t *testing.T) {
	for _, tt := range []struct {
		name  string
		devs  []string
		calls int
	}{
		{name: "no free device"},
		{name: "qemu-nbd fails", devs: []string{"nbd0"}, calls: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			e.addDev(t, tt.devs...)
			e.run = func([]string) (string, error) { return "busy", errFake }

			ctx, stop := context.WithCancel(t.Context())
			after = func(time.Duration) <-chan time.Time {
				stop()
				return nil // the wait has no end of its own
			}

			var err error
			polltest.Within(t, "ConnectImageContext", func() { _, err = ConnectImageContext(ctx, "img") })
			if !errors.Is(err, context.Canceled) {
				t.Errorf("ConnectImageContext() error = %v, want %v", err, context.Canceled)
			}
			if calls, _ := e.recorded(); len(calls) != tt.calls {
				t.Errorf("ConnectImageContext() ran %q, want %d commands", calls, tt.calls)
			}
		})
	}
}

func TestConnectImageConcurrent(t *testing.T) {
	e := newEnv(t)
	e.addDev(t, "nbd0", "nbd1", "nbd2", "nbd3")

	var collisions atomic.Int32

	e.run = func(args []string) (string, error) {
		dev := args[len(args)-2]

		// Widen the window between the check and the claim.
		time.Sleep(10 * time.Millisecond)

		f, err := os.OpenFile(filepath.Join(e.lock, "qemu-nbd-"+filepath.Base(dev)), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err != nil {
			collisions.Add(1)

			return "busy", errFake
		}

		return "", f.Close()
	}

	const n = 4

	var wg sync.WaitGroup

	paths := make([]string, n)
	errs := make([]error, n)

	for i := 0; i < n; i++ {
		wg.Add(1)

		go func(i int) {
			defer wg.Done()

			paths[i], errs[i] = ConnectImage(fmt.Sprintf("img%d", i))
		}(i)
	}

	wg.Wait()

	seen := map[string]bool{}

	for i := 0; i < n; i++ {
		if errs[i] != nil {
			t.Errorf("ConnectImage(img%d) error = %v, want nil", i, errs[i])
		}

		if seen[paths[i]] {
			t.Errorf("ConnectImage(img%d) = %q, which another caller also got", i, paths[i])
		}

		seen[paths[i]] = true
	}

	if got := collisions.Load(); got != 0 {
		t.Errorf("collisions = %d, want 0", got)
	}
}
