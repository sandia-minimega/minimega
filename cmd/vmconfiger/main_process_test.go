// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"flag"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

// mainEnv makes TestMainHelper run main in place of the tests.
const mainEnv = "MM_TEST_MAIN"

// TestMainHelper is the process that runMain starts: vmconfiger with the arguments
// after "--". In a normal run it does nothing.
func TestMainHelper(t *testing.T) {
	if os.Getenv(mainEnv) != "1" {
		return
	}

	os.Args = append([]string{"vmconfiger"}, os.Args[slices.Index(os.Args, "--")+1:]...)
	main()
	os.Exit(0)
}

// runMain runs main with args in the folder dir, and returns its output, its
// error output, and its exit status.
func runMain(t *testing.T, dir string, args ...string) (stdout, stderr string, status int) {
	t.Helper()

	cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestMainHelper$", "--"}, args...)...)
	cmd.Dir = dir
	// a race build waits 1 s before it exits
	cmd.Env = append(os.Environ(), mainEnv+"=1", "GORACE=atexit_sleep_ms=0")
	if cover := flag.Lookup("test.gocoverdir").Value.String(); cover != "" {
		cmd.Env = append(cmd.Env, "GOCOVERDIR="+cover)
	}
	var out, errs strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errs

	if err := cmd.Run(); err != nil && cmd.ProcessState == nil {
		t.Fatal(err)
	}

	return out.String(), errs.String(), cmd.ProcessState.ExitCode()
}

func TestMainErrors(t *testing.T) {
	// outside of the module, there is no package cmd/minimega
	dir := t.TempDir()
	tests := []struct {
		name           string
		args           []string
		stdout, stderr string
	}{
		{"no types", nil, "USAGE: vmconfiger [OPTIONS]", "comma-separated list of type names"},
		{"argument", []string{"-type", "BaseConfig", "file"}, "USAGE: vmconfiger [OPTIONS]", "comma-separated list of type names"},
		{"no package", []string{"-type", "BaseConfig"}, "", "FATAL "},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stdout, stderr, status := runMain(t, dir, tt.args...)
			if status != 1 || !strings.Contains(stdout, tt.stdout) || !strings.Contains(stderr, tt.stderr) {
				t.Errorf("status %d, stdout %q, stderr %q, want 1, %q, %q", status, stdout, stderr, tt.stdout, tt.stderr)
			}
			if got, err := os.ReadDir(dir); len(got) != 0 || err != nil {
				t.Errorf("files: %v, %v, want none", got, err)
			}
		})
	}
}
