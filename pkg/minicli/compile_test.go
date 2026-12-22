// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package minicli

import "testing"

// Register panicked on a handler with no patterns.
func TestRegisterRejects(t *testing.T) {
	for _, tc := range []struct {
		name     string
		patterns []string
		want     string
	}{
		{"no patterns", nil, "handler has no patterns"},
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
