// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakePrograms makes the scripts the only programs on PATH: a body can use only
// the shell and absolute paths. The result returns the first line of each command
// line so far.
func fakePrograms(t *testing.T, scripts map[string]string) func() []string {
	t.Helper()

	dir := t.TempDir()
	calls := filepath.Join(t.TempDir(), "calls")
	for name, body := range scripts {
		script := fmt.Sprintf("#!/bin/sh\nline=\"${0##*/} $*\"; echo \"${line%%%%'\n'*}\" >> '%v'\n%v\n", calls, body)
		writeFile(t, filepath.Join(dir, name), script, 0o755)
	}
	t.Setenv("PATH", dir)

	return func() []string {
		t.Helper()

		b, err := os.ReadFile(calls)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}

		return strings.FieldsFunc(string(b), func(r rune) bool { return r == '\n' })
	}
}

// writeFile writes a file with text and mode, and the folders above it.
func writeFile(t *testing.T, path, text string, mode os.FileMode) {
	t.Helper()

	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), mode); err != nil {
		t.Fatal(err)
	}
}

// exists reports if there is a file at path.
func exists(path string) bool {
	_, err := os.Stat(path)

	return err == nil
}

// readFile returns the text of a file.
func readFile(t *testing.T, path string) string {
	t.Helper()

	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	return string(b)
}
