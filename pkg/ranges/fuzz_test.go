// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package ranges

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/google/go-cmp/cmp"
)

// condensable matches the names that SplitList reads back from the text of UnsplitList.
var condensable = regexp.MustCompile(`^\PN*[0-9]{0,9}$`)

func FuzzSplitList(f *testing.F) {
	for _, s := range []string{
		"foo,bar[0-1],kn[1,2,3]", "h[001-010,5]", "a[1-2]b", "a[[1]]", ",,x,",
		"h[3-1]", "h9[1-1001]", "h[1-2-3]",
	} {
		f.Add(s)
	}

	old := maxExpand
	maxExpand = 1000
	f.Cleanup(func() { maxExpand = old })

	f.Fuzz(func(t *testing.T, in string) {
		// the time of UnsplitList grows with the square of the length of a name
		if len(in) > 200 {
			return
		}

		names, err := SplitList(in)
		if err != nil {
			return
		}
		if len(names) > maxExpand {
			t.Fatalf("SplitList(%q) = %d names, want at most %d", in, len(names), maxExpand)
		}

		names = slices.DeleteFunc(names, func(s string) bool { return s == "" })
		roundTrip := len(names) > 0

		for _, name := range names {
			if strings.ContainsAny(name, ",[]") {
				t.Fatalf("SplitList(%q) = %q, want no name with a separator", in, names)
			}
			if !utf8.ValidString(name) || !condensable.MatchString(name) {
				roundTrip = false
			}
		}
		if !roundTrip {
			return
		}

		condensed := UnsplitList(names)
		got, err := SplitList(condensed)
		if err != nil {
			t.Fatalf("SplitList(UnsplitList(%q)) = SplitList(%q) error = %v", names, condensed, err)
		}
		slices.Sort(got)

		if diff := cmp.Diff(uniqueSorted(names), got); diff != "" {
			t.Fatalf("SplitList(UnsplitList(%q)) = SplitList(%q) mismatch (-want +got):\n%s", names, condensed, diff)
		}
	})
}

func FuzzSplitRange(f *testing.F) {
	for _, s := range []string{
		"kn1", "kn[1-3,100]", "kn[008-011,100]", "kn[1-521]", "kn[", "kn[]", "kn[+5]",
		"x1", "kn[5,1-2,5]",
	} {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, in string) {
		r, err := NewRange("kn", 1, 520)
		if err != nil {
			t.Fatalf("NewRange() error = %v", err)
		}

		// SplitRange does not check the limits of a name that has no brackets
		names, err := r.SplitRange(in)
		if err != nil || !strings.HasPrefix(in, "kn[") {
			return
		}
		if len(names) == 0 {
			t.Fatalf("SplitRange(%q) = no names, want one or more", in)
		}

		last := r.Min - 1
		for _, name := range names {
			num, ok := strings.CutPrefix(name, r.Prefix)
			n, err := strconv.Atoi(num)
			if !ok || err != nil || n <= last || n > r.Max {
				t.Fatalf("SplitRange(%q) = %q, want kn<n> in numeric order, n from 1 to 520, with no duplicates", in, names)
			}
			last = n
		}
	})
}
