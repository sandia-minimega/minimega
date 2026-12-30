// Copyright 2015-2023 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"fmt"
	"runtime"
	"testing"

	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
)

func TestClearAffinityFilterKeepsAffinityDisabled(t *testing.T) {
	ns := &Namespace{VMs: VMs{m: map[int]VM{}}, affinityFilter: []string{"1"}}

	c := &minicli.Command{BoolArgs: map[string]bool{"filter": true}}
	if err := cliOptimizeClear(ns, c, &minicli.Response{}); err != nil {
		t.Fatal(err)
	}

	if len(ns.affinityFilter) != 0 {
		t.Errorf("filter not cleared: %v", ns.affinityFilter)
	}
	if ns.affinityEnabled {
		t.Error("clear optimize affinity filter enabled affinity")
	}
}

// A filter with a CPU that this node does not have is an error, with and without brackets.
func TestAffinityFilterLimits(t *testing.T) {
	n := runtime.NumCPU()
	want := fmt.Sprintf("cannot expand CPU range: value of out range: %v", n)

	for _, filter := range []string{fmt.Sprint(n), fmt.Sprintf("[%v]", n)} {
		ns := &Namespace{VMs: VMs{m: map[int]VM{}}}
		c := &minicli.Command{
			BoolArgs:   map[string]bool{"affinity": true, "filter": true},
			StringArgs: map[string]string{"filter": filter},
		}

		if err := cliOptimizeAffinity(ns, c, &minicli.Response{}); err == nil || err.Error() != want {
			t.Errorf("filter %q: got error %v, want %q", filter, err, want)
		}
		if len(ns.affinityFilter) != 0 || ns.affinityEnabled {
			t.Errorf("filter %q: got filter %v and affinity %v, want no change", filter, ns.affinityFilter, ns.affinityEnabled)
		}
	}
}
