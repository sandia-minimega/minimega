// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package bridge

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The error of a missing ovs-vsctl did not say that it is missing.
func TestCheckOVSMissing(t *testing.T) {
	t.Setenv("PATH", t.TempDir())

	if err := CheckOVS(); !errors.Is(err, exec.ErrNotFound) {
		t.Errorf("CheckOVS() = %v, want %v", err, exec.ErrNotFound)
	}
}

// scriptOVS puts a shell script named ovs-vsctl first on PATH.
func scriptOVS(t *testing.T, script string) {
	t.Helper()

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ovs-vsctl"), []byte("#!/bin/sh\n"+script+"\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
}

// A warning of ovs-vsctl on stderr broke the JSON on stdout.
func TestOVSExecWarning(t *testing.T) {
	scriptOVS(t, `echo 'ovsdb_idl|WARN|x' >&2; echo '{"headings":[],"data":[]}'`)
	if got, err := ListMirrors(""); err != nil || len(got) != 0 {
		t.Errorf("ListMirrors with a warning on stderr: %v, %v", got, err)
	}

	scriptOVS(t, "echo to-stderr >&2; echo to-stdout; exit 1")
	err := CheckOVS()
	if err == nil || !strings.Contains(err.Error(), "to-stdout") || !strings.Contains(err.Error(), "to-stderr") {
		t.Errorf("CheckOVS() = %v, want the text of stdout and stderr", err)
	}
}
