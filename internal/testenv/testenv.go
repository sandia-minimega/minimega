// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

// Package testenv skips a test locally when its environment, such as a command on PATH, is
// missing, but fails it in CI so coverage is never silently dropped. Only tests import it.
package testenv

import (
	"fmt"
	"os"
	"os/exec"
	"testing"
)

// PrivilegedEnv names the variable that turns on the tests that need root.
const PrivilegedEnv = "MM_TEST_PRIVILEGED"

// geteuid is os.Geteuid; tests replace it.
var geteuid = os.Geteuid

// InCI reports whether the tests run in CI, which sets CI to a non-empty value.
func InCI() bool {
	return os.Getenv("CI") != ""
}

// Skipf skips tb with the reason, or fails it in CI.
func Skipf(tb testing.TB, format string, args ...any) {
	tb.Helper()

	if InCI() {
		tb.Fatalf("%s (CI is set, so the test may not skip)", fmt.Sprintf(format, args...))

		return
	}

	tb.Skipf(format, args...)
}

// RequireCommands skips tb, or fails it in CI, when any named command is not
// on PATH.
func RequireCommands(tb testing.TB, names ...string) {
	tb.Helper()

	for _, name := range names {
		if _, err := exec.LookPath(name); err != nil {
			Skipf(tb, "%s is not installed", name)

			return
		}
	}
}

// RequirePrivileged gates a test that needs root, such as a test of taps, Open
// vSwitch, disk images, or network namespaces. Without MM_TEST_PRIVILEGED=1 it
// skips tb, also in CI. With it, it fails tb when the test does not run as
// root or when any named command is not on PATH.
func RequirePrivileged(tb testing.TB, commands ...string) {
	tb.Helper()

	v := os.Getenv(PrivilegedEnv)
	if v == "" {
		tb.Skipf("set %s=1 to run tests that need root", PrivilegedEnv)

		return
	}

	if v != "1" {
		tb.Fatalf("%s=%q, want 1 or unset", PrivilegedEnv, v)

		return
	}

	if geteuid() != 0 {
		tb.Fatalf("%s=1, but the test does not run as root", PrivilegedEnv)

		return
	}

	for _, name := range commands {
		if _, err := exec.LookPath(name); err != nil {
			tb.Fatalf("%s=1, but %s is not installed", PrivilegedEnv, name)

			return
		}
	}
}
