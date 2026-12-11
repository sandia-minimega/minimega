// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package nbd

import (
	"errors"
	"os"
	"path/filepath"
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
