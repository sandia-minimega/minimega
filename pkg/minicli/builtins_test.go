// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package minicli

import (
	"testing"

	"github.com/google/go-cmp/cmp"
)

// A row that is shorter than the header made .filter and .columns panic.
func TestShortRow(t *testing.T) {
	isolate(t, canned("short", func() []Responses {
		return []Responses{{{Host: "h1", Header: []string{"id", "name"}, Tabular: [][]string{{"1", "a"}, {"2"}}}}}
	}))

	for _, line := range []string{".filter name=a short", ".columns name short"} {
		want := []string{"Error (local): tabular width mismatch, host: h1, row: 1"}

		var got []string
		for _, r := range runLine(t, line) {
			got = append(got, r.Error())
		}

		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("%s: errors (-want +got):\n%s", line, diff)
		}
	}

	var got []string
	for _, r := range runLine(t, ".columns id short") {
		got = append(got, r.String())
	}

	if diff := cmp.Diff([]string{"host | id\nh1   | 1\nh1   | 2"}, got); diff != "" {
		t.Errorf("a column that each row has (-want +got):\n%s", diff)
	}
}
