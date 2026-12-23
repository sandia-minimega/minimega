// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"strconv"
	"testing"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
)

// Bug: the conflict check compared each name with each name, and a count had no limit.
func TestExpandLaunchNamesLarge(t *testing.T) {
	const limit = 1 << 20

	for _, tc := range []struct {
		arg  string
		want int
		err  string
	}{
		{arg: strconv.Itoa(limit), want: limit},
		{arg: "a[1-100000]", want: 100000},
		{arg: strconv.Itoa(limit + 1), err: "invalid number of vms (must be <= 1048576)"},
	} {
		var names []string
		var err error
		polltest.Within(t, "expandLaunchNames("+tc.arg+")", func() {
			names, _, err = expandLaunchNames(tc.arg)
		})

		got := ""
		if err != nil {
			got = err.Error()
		}
		if got != tc.err {
			t.Errorf("%v: error %q, want %q", tc.arg, got, tc.err)
		}
		if len(names) != tc.want {
			t.Errorf("%v: %v names, want %v", tc.arg, len(names), tc.want)
		}
	}
}
