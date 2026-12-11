// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package nbd

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
)

var errFake = errors.New("fake failure")

// fakeEnv replaces the folders, the command runner, and the sleep of the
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
	oldRun, oldSleep := runCommand, sleep

	t.Cleanup(func() {
		devDir, lockDir, sysBlockDir, maxPartPath = oldDev, oldLock, oldSysBlock, oldMaxPart
		runCommand, sleep = oldRun, oldSleep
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

	sleep = func(d time.Duration) {
		e.mu.Lock()
		e.sleeps = append(e.sleeps, d)
		slept := e.slept
		e.mu.Unlock()

		if slept != nil {
			slept()
		}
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

func TestDisconnectDevice(t *testing.T) {
	tests := []struct {
		name    string
		out     string
		err     error
		wantErr string
		wantIs  bool
	}{
		{name: "disconnects"},
		{name: "fails with output", out: "busy\n", err: errFake, wantErr: "unable to disconnect nbd: busy\n"},
		// Bug N2: DisconnectDevice dropped the error of qemu-nbd when it printed nothing.
		{name: "fails with no output", err: errFake, wantErr: "unable to disconnect nbd: fake failure", wantIs: true},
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

			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("DisconnectDevice() = %v, want nil", err)
				}

				return
			}

			if err == nil || err.Error() != tt.wantErr {
				t.Fatalf("DisconnectDevice() = %v, want %q", err, tt.wantErr)
			}

			if tt.wantIs && !errors.Is(err, errFake) {
				t.Errorf("errors.Is(%v, errFake) = false, want true", err)
			}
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
			wantErr: "unable to connect to nbd: fake failure",
			wantIs:  errFake,
		},
		{
			name:    "no device on any attempt",
			setup:   func(*testing.T, *fakeEnv) {},
			sleeps:  []time.Duration{10 * time.Second, 10 * time.Second, 10 * time.Second},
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

			switch {
			case tt.wantErr == "" && tt.wantIs == nil:
				if err != nil {
					t.Fatalf("connect() error = %v, want nil", err)
				}
			case tt.wantErr != "" && (err == nil || err.Error() != tt.wantErr):
				t.Fatalf("connect() error = %v, want %q", err, tt.wantErr)
			}

			if tt.wantIs != nil && !errors.Is(err, tt.wantIs) {
				t.Errorf("errors.Is(%v, %v) = false, want true", err, tt.wantIs)
			}
		})
	}
}
