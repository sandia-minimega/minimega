// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
)

// vmcTIDs returns the sorted IDs of the VMs of ns.
func vmcTIDs(ns *Namespace) []int {
	return slices.Sorted(maps.Keys(ns.VMs.m))
}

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

// Bug: "vm flush" reported no error when it could not flush a VM.
func TestVMFlushReportsError(t *testing.T) {
	for _, tc := range []struct {
		cmd  string
		want []int // the VMs that stay
	}{
		{"vm flush", nil},
		{"vm flush all", []int{1}},
	} {
		t.Run(tc.cmd, func(t *testing.T) {
			ns := vmcTNamespace(t)
			for i, name := range []string{"good", "bad"} {
				ns.VMs.m[i] = testFlushableKVM(t, i, name, ns.Name, VM_QUIT)
			}

			// the flush cannot remove an alias that is a folder with a file
			alias := filepath.Join(*f_base, "namespaces", ns.Name, ns.VMs.m[1].GetUUID())
			if err := os.Remove(alias); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(alias, "x"), 0o755); err != nil {
				t.Fatal(err)
			}

			got := ""
			for _, r := range runCmd(t, ns, tc.cmd) {
				got += r.Error
			}
			if !strings.Contains(got, "directory not empty") {
				t.Errorf("error %q, want %q", got, "directory not empty")
			}
			if ids := vmcTIDs(ns); !slices.Equal(ids, tc.want) {
				t.Errorf("VMs that stay = %v, want %v", ids, tc.want)
			}
		})
	}
}
