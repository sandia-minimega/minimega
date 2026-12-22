// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package minicli

import (
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/sandia-minimega/minimega/v2/internal/polltest"
)

// Register panicked on a handler with no patterns, and accepted a pattern that made Compile recurse with no end.
func TestRegisterRejects(t *testing.T) {
	for _, tc := range []struct {
		name     string
		patterns []string
		want     string
	}{
		{"no patterns", nil, "handler has no patterns"},
		{"nested command first", []string{"ok", "(command)"}, "pattern starts with a nested command: `(command)`"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolate(t)

			err := Register(&Handler{Patterns: tc.patterns})
			if err == nil || err.Error() != tc.want {
				t.Errorf("Register(%q) = %v, want the error %q", tc.patterns, err, tc.want)
			}
		})
	}
}

// Help("") sorted the shared slice of handlers while other goroutines could read it.
func TestHelpKeepsHandlerOrder(t *testing.T) {
	isolate(t, canned("zz", nil), canned("aa", nil))

	before, err := Doc()
	if err != nil {
		t.Fatal(err)
	}

	Help("")

	after, err := Doc()
	if err != nil {
		t.Fatal(err)
	}

	if before != after {
		t.Errorf("Help changed the order of the handlers from\n%s\nto\n%s", before, after)
	}
}

// The time to compile nested commands with short prefixes grew three times with each level.
func TestNestedCompileEnds(t *testing.T) {
	isolate(t)

	line := strings.Repeat(".c true ", 16) + "nosuch"

	polltest.Within(t, "Compile of 16 nested commands", func() {
		if c, err := Compile(line); err == nil {
			t.Errorf("Compile(%q) = %v, want an error", line, c)
		}
	})
}

// Suggest looked at each nested command two times at each level.
func TestNestedSuggestOnce(t *testing.T) {
	calls := 0

	isolate(t, canned("wrap (command)", nil), &Handler{
		Patterns: []string{"leaf <x>"},
		Suggest: func(_, _, prefix string) []string {
			calls++
			return []string{prefix + "bc"}
		},
	})

	line := strings.Repeat("wrap ", 10) + "leaf a"
	if diff := cmp.Diff([]string{"abc"}, Suggest(line)); diff != "" {
		t.Errorf("Suggest(%q) (-want +got):\n%s", line, diff)
	}

	if calls != 1 {
		t.Errorf("Suggest(%q) called the handler %d times, want 1", line, calls)
	}
}
