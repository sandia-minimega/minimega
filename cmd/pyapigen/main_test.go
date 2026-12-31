// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"os"
	"path/filepath"
	"testing"
)

// fakeMinimega returns the path of a program that runs the shell script body.
func fakeMinimega(t *testing.T, body string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "minimega")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	return path
}

// Bug: a warning of minimega on stderr was a part of its JSON, and the error of
// a minimega that failed did not say why.
func TestParseCLI(t *testing.T) {
	tests := []struct {
		name, script string
		handlers     int
		want         string // the error
	}{
		{"handlers", `echo '[{"shared_prefix": "a"}, {"shared_prefix": "b"}]'`, 2, ""},
		{"warning", `echo "warning: GOCOVERDIR not set" >&2; echo '[{"shared_prefix": "a"}]'`, 1, ""},
		{"failure", `echo "no library" >&2; exit 3`, 0, "exit status 3: no library\n"},
		{"no JSON", `echo usage`, 0, "invalid character 'u' looking for beginning of value"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handlers, err := parseCLI(fakeMinimega(t, tt.script))

			var got string
			if err != nil {
				got = err.Error()
			}
			if len(handlers) != tt.handlers || got != tt.want {
				t.Errorf("%d handlers, error %q, want %d and %q", len(handlers), got, tt.handlers, tt.want)
			}
		})
	}
}
