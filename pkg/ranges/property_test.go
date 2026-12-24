// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package ranges

import (
	"slices"
	"strconv"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"pgregory.net/rapid"
)

// UnsplitRange and SplitRange are inverses: splitting the condensed form of a
// set of names gives back the names in numeric order.
func TestUnsplitSplitRangeRoundTrip(t *testing.T) {
	r, err := NewRange("kn", 1, 520)
	if err != nil {
		t.Fatalf("NewRange() error = %v", err)
	}

	rapid.Check(t, func(t *rapid.T) {
		nums := rapid.SliceOfNDistinct(rapid.IntRange(r.Min, r.Max), 1, 50, rapid.ID[int]).Draw(t, "nums")

		names := make([]string, 0, len(nums))
		for _, n := range nums {
			names = append(names, r.Prefix+strconv.Itoa(n))
		}

		condensed, err := r.UnsplitRange(names)
		if err != nil {
			t.Fatalf("UnsplitRange(%q) error = %v", names, err)
		}

		got, err := r.SplitRange(condensed)
		if err != nil {
			t.Fatalf("SplitRange(%q) error = %v", condensed, err)
		}

		sorted := slices.Clone(nums)
		slices.Sort(sorted)

		want := make([]string, 0, len(sorted))
		for _, n := range sorted {
			want = append(want, r.Prefix+strconv.Itoa(n))
		}

		if diff := cmp.Diff(want, got); diff != "" {
			t.Fatalf("SplitRange(UnsplitRange(%q)) = SplitRange(%q) mismatch (-want +got):\n%s", names, condensed, diff)
		}
	})
}

// uniqueSorted returns the names in sorted order with no duplicates.
func uniqueSorted(names []string) []string {
	return slices.Compact(slices.Sorted(slices.Values(names)))
}

// SplitList gives back each name that UnsplitList condensed, one time and with its zeros.
func TestUnsplitListRoundTrip(t *testing.T) {
	name := rapid.StringMatching(`(h|h-|node|n1a|h1\.)?[0-9]{0,3}`).Filter(func(s string) bool { return s != "" })

	rapid.Check(t, func(t *rapid.T) {
		names := rapid.SliceOfN(name, 0, 40).Draw(t, "names")

		condensed := UnsplitList(names)
		got, err := SplitList(condensed)
		if err != nil {
			t.Fatalf("SplitList(UnsplitList(%q)) = SplitList(%q) error = %v", names, condensed, err)
		}
		slices.Sort(got)

		if diff := cmp.Diff(uniqueSorted(names), got, cmpopts.EquateEmpty()); diff != "" {
			t.Fatalf("SplitList(UnsplitList(%q)) = SplitList(%q) mismatch (-want +got):\n%s", names, condensed, diff)
		}
	})
}
