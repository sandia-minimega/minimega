// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

// kvmTReadOnly is a file with a number that not even root can write.
const kvmTReadOnly = "/proc/sys/kernel/ngroups_max"

// The files of KSM, and their values before minimega changes them.
var (
	kvmTKSMFiles  = [3]string{"run", "pages_to_scan", "sleep_millisecs"}
	kvmTKSMValues = [3]string{"0\n", "100\n", "20\n"}
)

// kvmTKSM puts the files of KSM in a temporary folder. The returned function
// reads them, in the order of kvmTKSMFiles.
func kvmTKSM(t *testing.T) (dir string, read func() [3]string) {
	t.Helper()

	dir = t.TempDir()
	run, pages, sleep := ksmPathRun, ksmPathPagesToScan, ksmPathSleepMillisecs
	t.Cleanup(func() {
		ksmPathRun, ksmPathPagesToScan, ksmPathSleepMillisecs = run, pages, sleep
		ksmEnabled = false
	})

	paths := []*string{&ksmPathRun, &ksmPathPagesToScan, &ksmPathSleepMillisecs}
	for i, name := range kvmTKSMFiles {
		*paths[i] = filepath.Join(dir, name)
		if err := os.WriteFile(*paths[i], []byte(kvmTKSMValues[i]), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	return dir, func() (res [3]string) {
		for i, name := range kvmTKSMFiles {
			data, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil {
				t.Fatal(err)
			}
			res[i] = string(data)
		}
		return res
	}
}

func TestOptimizeKSM(t *testing.T) {
	ns := nsTNew(t, "kvmt")
	_, read := kvmTKSM(t)
	saved, tuned := [3]string{"0", "100", "20"}, [3]string{"1", "100000", "10"}

	for _, step := range []struct {
		cmd, err string
		files    [3]string
		enabled  string
	}{
		{"optimize ksm true", "", tuned, "true"},
		{"optimize ksm true", "ksm is already enabled", tuned, "true"},
		{"optimize ksm false", "", saved, "false"},
		{"optimize ksm false", "ksm is not enabled", saved, "false"},
		{"optimize ksm true", "", tuned, "true"},
		{"clear optimize ksm", "", saved, "false"},
		{"optimize ksm true", "", tuned, "true"},
		{"clear optimize", "", saved, "false"},
		{"clear optimize", "", saved, "false"},
	} {
		if step.err == "" {
			runCmdOK(t, ns, step.cmd)
		} else if err := runCmdErr(t, ns, step.cmd); err != step.err {
			t.Errorf("%q: error %q, want %q", step.cmd, err, step.err)
		}
		if d := cmp.Diff(step.files, read()); d != "" {
			t.Errorf("files after %q (-want +got):\n%s", step.cmd, d)
		}
		if got := runCmdOK(t, ns, "optimize ksm")[0].Response; got != step.enabled {
			t.Errorf("optimize ksm after %q: %q, want %q", step.cmd, got, step.enabled)
		}
	}

	runCmdOK(t, ns, "optimize ksm true")
	ksmPathRun = kvmTReadOnly
	if err := runCmdErr(t, ns, "clear optimize"); !strings.Contains(err, kvmTReadOnly) {
		t.Errorf("clear optimize with a file that it cannot write: error %q", err)
	}
}

func TestKSMFileErrors(t *testing.T) {
	for i, name := range kvmTKSMFiles {
		t.Run(name, func(t *testing.T) {
			dir, read := kvmTKSM(t)
			path := []*string{&ksmPathRun, &ksmPathPagesToScan, &ksmPathSleepMillisecs}[i]

			*path = filepath.Join(dir, "none")
			if err := ksmEnable(); err == nil || ksmEnabled {
				t.Errorf("no file: error %v, enabled %v", err, ksmEnabled)
			}
			if got := read(); got != kvmTKSMValues {
				t.Errorf("no file: a failed read changed the files to %q", got)
			}

			*path = kvmTReadOnly
			if err := ksmEnable(); err == nil || ksmEnabled {
				t.Errorf("no write: error %v, enabled %v", err, ksmEnabled)
			}

			// a disable that fails can run again
			dir, read = kvmTKSM(t)
			if err := ksmEnable(); err != nil {
				t.Fatal(err)
			}
			*path = kvmTReadOnly
			if err := ksmDisable(); err == nil || !ksmEnabled {
				t.Errorf("disable: error %v, enabled %v", err, ksmEnabled)
			}
			*path = filepath.Join(dir, name)
			if err := ksmDisable(); err != nil {
				t.Error(err)
			}
			if got := read(); got != [3]string{"0", "100", "20"} {
				t.Errorf("files after the second disable: %q", got)
			}
		})
	}
}
