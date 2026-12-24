// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package minilog

import (
	golog "log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

// setupInit saves the flags and os.Stderr, points os.Stderr at a new file,
// and restores them and removes the loggers of Init when the test ends. It
// returns a temporary folder and the path of the stderr file.
func setupInit(t *testing.T) (dir, stderr string) {
	t.Helper()

	dir = t.TempDir()
	stderr = filepath.Join(dir, "stderr")

	f, err := os.Create(stderr)
	if err != nil {
		t.Fatal(err)
	}

	oldLevel, oldVerbose, oldFile, oldStderr := LevelFlag, VerboseFlag, FileFlag, os.Stderr
	os.Stderr = f

	t.Cleanup(func() {
		DelLogger("stderr")

		if l, ok := loggers["file"]; ok {
			if err := l.logger.(*golog.Logger).Writer().(*os.File).Close(); err != nil {
				t.Error(err)
			}
		}

		DelLogger("file")

		LevelFlag, VerboseFlag, FileFlag, os.Stderr = oldLevel, oldVerbose, oldFile, oldStderr

		if err := f.Close(); err != nil {
			t.Error(err)
		}
	})

	return dir, stderr
}

// readFile returns the text of the file at path.
func readFile(t *testing.T, path string) string {
	t.Helper()

	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	return string(b)
}

func TestInit(t *testing.T) {
	tests := []struct {
		name        string
		verbose     bool
		file        bool
		prefill     string
		level       Level
		wantLoggers []string
		check       func(t *testing.T, stderr, logfile string)
	}{
		{
			name:        "no outputs",
			verbose:     false,
			file:        false,
			level:       ERROR,
			wantLoggers: nil,
			check:       nil,
		},
		{
			name:        "stderr and file",
			verbose:     true,
			file:        true,
			level:       WARN,
			wantLoggers: []string{"file", "stderr"},
			check: func(t *testing.T, stderr, logfile string) {
				t.Helper()

				Info("hidden")
				Warn("shown")

				got := lines(t, readFile(t, stderr))
				if len(got) != 1 || !strings.Contains(got[0], "\x1b[33mWARN init_test.go:") || !strings.Contains(got[0], "shown\x1b[0m") {
					t.Errorf("stderr lines = %q, want one colored WARN line", got)
				}

				re := regexp.MustCompile(`^WARN init_test\.go:\d+: shown$`)

				got = lines(t, readFile(t, logfile))
				if len(got) != 1 || !re.MatchString(got[0]) {
					t.Errorf("log file lines = %q, want one line that matches %s", got, re)
				}
			},
		},
		{
			name:        "appends to an existing file",
			verbose:     false,
			file:        true,
			prefill:     "2000/01/01 00:00:00 old line\n",
			level:       WARN,
			wantLoggers: []string{"file"},
			check: func(t *testing.T, _, logfile string) {
				t.Helper()

				Warn("shown")

				re := regexp.MustCompile(`^WARN init_test\.go:\d+: shown$`)

				got := lines(t, readFile(t, logfile))
				if len(got) != 2 || got[0] != "old line" || !re.MatchString(got[1]) {
					t.Errorf("log file lines = %q, want \"old line\", then one line that matches %s", got, re)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir, stderr := setupInit(t)

			logfile := filepath.Join(dir, "a", "b", "mini.log")

			VerboseFlag, LevelFlag, FileFlag = tt.verbose, tt.level, ""
			if tt.file {
				FileFlag = logfile
			}

			if tt.prefill != "" {
				if err := os.MkdirAll(filepath.Dir(logfile), 0o700); err != nil {
					t.Fatal(err)
				}

				if err := os.WriteFile(logfile, []byte(tt.prefill), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			if code, exited := runUntilExit(t, Init); exited {
				t.Fatalf("Init exited with code %d; stderr: %q", code, readFile(t, stderr))
			}

			if diff := cmp.Diff(tt.wantLoggers, sortedLoggers()); diff != "" {
				t.Fatalf("Loggers() mismatch (-want +got):\n%s", diff)
			}

			for _, name := range tt.wantLoggers {
				if lvl, _ := GetLevel(name); lvl != tt.level {
					t.Errorf("GetLevel(%s) = %v, want %v", name, lvl, tt.level)
				}
			}

			if tt.check != nil {
				tt.check(t, stderr, logfile)
			}
		})
	}
}

func TestInitFailures(t *testing.T) {
	tests := []struct {
		name    string
		file    func(t *testing.T, dir string) string
		wantErr string
	}{
		{
			name: "folder cannot be made",
			file: func(t *testing.T, dir string) string {
				t.Helper()

				if err := os.WriteFile(filepath.Join(dir, "plain"), nil, 0o600); err != nil {
					t.Fatal(err)
				}

				return filepath.Join(dir, "plain", "mini.log")
			},
			wantErr: "not a directory",
		},
		{
			name:    "file cannot be opened",
			file:    func(_ *testing.T, dir string) string { return dir },
			wantErr: "is a directory",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir, stderr := setupInit(t)

			VerboseFlag, LevelFlag, FileFlag = false, DEBUG, tt.file(t, dir)

			code, exited := runUntilExit(t, Init)
			if !exited || code != 1 {
				t.Errorf("exit = %d, %v; want 1, true", code, exited)
			}

			got := readFile(t, stderr)
			if !strings.Contains(got, tt.wantErr) {
				t.Errorf("stderr = %q, want it to contain %q", got, tt.wantErr)
			}

			if n := strings.Count(got, "\n"); n != 1 || strings.TrimSpace(got) == "" {
				t.Errorf("stderr = %q, want one error line, so Init stops at the first error", got)
			}

			if _, err := GetLevel("file"); err == nil {
				t.Errorf("logger file is registered, want it absent")
			}
		})
	}
}
