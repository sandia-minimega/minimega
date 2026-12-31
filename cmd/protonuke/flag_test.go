// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"math"
	"testing"

	"pgregory.net/rapid"
)

func TestParseFileSize(t *testing.T) {
	for s, want := range map[string]FileSize{
		"0B": 0, "7B": 7, "7KB": 7 << 10, "7MB": 7 << 20, "7": 7 << 20, "+7": 7 << 20,
		"8796093022207MB": 8796093022207 << 20,
	} {
		if got, err := ParseFileSize(s); err != nil || got != want {
			t.Errorf("ParseFileSize(%q) = %v, %v, want %v", s, uint(got), err, uint(want))
		}
	}

	for _, s := range []string{"", "B", "KB", "MB", "x", "7GB", "7 MB", "7mb", "1.5", "99999999999999999999B"} {
		if got, err := ParseFileSize(s); err == nil {
			t.Errorf("ParseFileSize(%q) = %v, want an error", s, uint(got))
		}
	}
}

// The help text shows a size that the flag accepts, and that is less than one
// unit smaller than the size.
func TestFileSizeString(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		size := FileSize(rapid.UintRange(0, math.MaxInt).Draw(t, "size"))

		var got FileSize
		if err := got.Set(size.String()); err != nil {
			t.Fatalf("%v: %v", size.String(), err)
		}
		if got > size || size-got > size/2 && size-got >= 1<<20 {
			t.Fatalf("%v becomes %v", uint(size), uint(got))
		}
	})
}
