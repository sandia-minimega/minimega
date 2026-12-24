// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package minilog

import (
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
)

// stdPrefix is the prefix that golog.LstdFlags puts before each line.
var stdPrefix = regexp.MustCompile(`^\d{4}/\d{2}/\d{2} \d{2}:\d{2}:\d{2} `)

// addBuffer registers a logger named name that writes to a new lockedBuffer,
// and removes it when the test ends.
func addBuffer(t *testing.T, name string, level Level, color bool) *lockedBuffer {
	t.Helper()

	b := new(lockedBuffer)

	AddLogger(name, b, level, color)
	t.Cleanup(func() { DelLogger(name) })

	return b
}

// stubExit replaces exit until the test ends. The stub sends the code on the
// returned channel (buffer 8) and then calls runtime.Goexit, so no code after
// the exit call runs, as with os.Exit.
func stubExit(t *testing.T) <-chan int {
	t.Helper()

	codes := make(chan int, 8)
	old := exit

	exit = func(code int) {
		codes <- code

		runtime.Goexit()
	}

	t.Cleanup(func() { exit = old })

	return codes
}

// runUntilExit runs fn under polltest.Within with exit stubbed, and returns
// the exit code, or exited false when fn returned without a call to exit.
func runUntilExit(t *testing.T, fn func()) (code int, exited bool) {
	t.Helper()

	codes := stubExit(t)

	polltest.Within(t, "the call", fn)

	select {
	case code = <-codes:
		return code, true
	default:
		return 0, false
	}
}

// lines splits the text of a buffer into lines and drops the
// "YYYY/MM/DD hh:mm:ss " prefix of each, failing the test when a line has no
// such prefix.
func lines(t *testing.T, text string) []string {
	t.Helper()

	ret := []string{}
	if text == "" {
		return ret
	}

	for _, line := range strings.Split(strings.TrimSuffix(text, "\n"), "\n") {
		loc := stdPrefix.FindStringIndex(line)
		if loc == nil {
			t.Fatalf("line %q has no date and time prefix", line)
		}

		ret = append(ret, line[loc[1]:])
	}

	return ret
}
