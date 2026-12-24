// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package testenv

import (
	"fmt"
	"testing"

	"github.com/google/go-cmp/cmp"
)

const missing = "mm-testenv-no-such-command"

// recorder is a [testing.TB] that records how a test would have ended.
type recorder struct {
	testing.TB

	ended string
}

func (r *recorder) Helper() {}

func (r *recorder) Skipf(format string, args ...any) {
	r.ended = "skip: " + fmt.Sprintf(format, args...)
}

func (r *recorder) Fatalf(format string, args ...any) {
	r.ended = "fail: " + fmt.Sprintf(format, args...)
}

// A missing command skips the test, or fails it when CI is set; commands that
// exist do neither.
func TestRequireCommands(t *testing.T) {
	tests := map[string]struct {
		ci       string
		commands []string
		want     string
	}{
		"local, missing": {ci: "", commands: []string{missing}, want: "skip: " + missing + " is not installed"},
		"CI, missing": {
			ci: "true", commands: []string{missing},
			want: "fail: " + missing + " is not installed (CI is set, so the test may not skip)",
		},
		"CI, present":    {ci: "true", commands: []string{"sh"}, want: ""},
		"local, present": {ci: "", commands: []string{"sh"}, want: ""},
		"CI, none named": {ci: "true", commands: nil, want: ""},
		"CI, second of two missing": {
			ci: "1", commands: []string{"sh", missing},
			want: "fail: " + missing + " is not installed (CI is set, so the test may not skip)",
		},
		"local, first of two missing": {
			ci: "", commands: []string{missing + "-1", missing + "-2"},
			want: "skip: " + missing + "-1 is not installed",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Setenv("CI", tc.ci)

			r := &recorder{TB: t, ended: ""}
			RequireCommands(r, tc.commands...)

			if diff := cmp.Diff(tc.want, r.ended); diff != "" {
				t.Errorf("RequireCommands(%q) with CI=%q mismatch (-want +got):\n%s", tc.commands, tc.ci, diff)
			}
		})
	}
}

// InCI is true when CI holds any value, even "false", and false when it is empty.
func TestInCI(t *testing.T) {
	for ci, want := range map[string]bool{"": false, "true": true, "1": true, "false": true} {
		t.Run(fmt.Sprintf("CI=%q", ci), func(t *testing.T) {
			t.Setenv("CI", ci)

			if got := InCI(); got != want {
				t.Errorf("InCI() with CI=%q = %t, want %t", ci, got, want)
			}
		})
	}
}

// Skipf formats its reason, and skips the test locally or fails it in CI.
func TestSkipf(t *testing.T) {
	tests := map[string]struct {
		ci     string
		format string
		args   []any
		want   string
	}{
		"local":         {ci: "", format: "no %s on %d", args: []any{"qemu", 2}, want: "skip: no qemu on 2"},
		"CI":            {ci: "true", format: "no %s", args: []any{"qemu"}, want: "fail: no qemu (CI is set, so the test may not skip)"},
		"local, no arg": {ci: "", format: "100%% done", want: "skip: 100% done"},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Setenv("CI", tc.ci)

			r := &recorder{TB: t, ended: ""}
			Skipf(r, tc.format, tc.args...)

			if diff := cmp.Diff(tc.want, r.ended); diff != "" {
				t.Errorf("Skipf(%q, %v) with CI=%q mismatch (-want +got):\n%s", tc.format, tc.args, tc.ci, diff)
			}
		})
	}
}

// RequirePrivileged skips without MM_TEST_PRIVILEGED, also in CI, and with
// MM_TEST_PRIVILEGED=1 fails when the test is not root or a command is missing.
func TestRequirePrivileged(t *testing.T) {
	const skip = "skip: set MM_TEST_PRIVILEGED=1 to run tests that need root"

	tests := map[string]struct {
		env      string
		ci       string
		euid     int
		commands []string
		want     string
	}{
		"unset":       {env: "", ci: "", euid: 0, commands: nil, want: skip},
		"unset in CI": {env: "", ci: "true", euid: 0, commands: []string{missing}, want: skip},
		"other value": {env: "yes", ci: "", euid: 0, commands: nil, want: `fail: MM_TEST_PRIVILEGED="yes", want 1 or unset`},
		"zero":        {env: "0", ci: "", euid: 0, commands: nil, want: `fail: MM_TEST_PRIVILEGED="0", want 1 or unset`},
		"not root": {
			env: "1", ci: "", euid: 1000, commands: nil,
			want: "fail: MM_TEST_PRIVILEGED=1, but the test does not run as root",
		},
		"root":          {env: "1", ci: "", euid: 0, commands: nil, want: ""},
		"root, present": {env: "1", ci: "", euid: 0, commands: []string{"sh"}, want: ""},
		"root, second missing": {
			env: "1", ci: "", euid: 0, commands: []string{"sh", missing},
			want: "fail: MM_TEST_PRIVILEGED=1, but " + missing + " is not installed",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Setenv(PrivilegedEnv, tc.env)
			t.Setenv("CI", tc.ci)

			old := geteuid
			geteuid = func() int { return tc.euid }
			t.Cleanup(func() { geteuid = old })

			r := &recorder{TB: t, ended: ""}
			RequirePrivileged(r, tc.commands...)

			if diff := cmp.Diff(tc.want, r.ended); diff != "" {
				t.Errorf("RequirePrivileged(%q) with %s=%q, CI=%q, euid %d mismatch (-want +got):\n%s",
					tc.commands, PrivilegedEnv, tc.env, tc.ci, tc.euid, diff)
			}
		})
	}
}
