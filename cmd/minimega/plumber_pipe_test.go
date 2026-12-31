// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"strings"
	"testing"

	"github.com/sandia-minimega/minimega/v2/internal/miniplumber"
)

// Bug: a plumb element with no fields panicked and ended minimega.
func TestPlumbRejectsEmptyElement(t *testing.T) {
	old := plumber
	plumber = miniplumber.New(nil)
	t.Cleanup(func() { plumber = old })

	ns := &Namespace{Name: "plumb-test", Hosts: map[string]bool{}, Bridges: map[string]uint32{}}
	addTestNamespace(t, ns)

	for _, cmd := range []string{
		`plumb foo ""`,
		`plumb foo " "`,
		`plumb "" foo`,
		`plumb foo '"abc'`,
	} {
		t.Run(cmd, func(t *testing.T) {
			if got := runCmdErr(t, ns, cmd); !strings.Contains(got, "invalid pipeline element: ") {
				t.Errorf("error = %q, want an invalid pipeline element", got)
			}
			if got := plumber.Pipelines(); len(got) != 0 {
				t.Errorf("pipelines after the error: %q, want none", got)
			}
		})
	}
}
