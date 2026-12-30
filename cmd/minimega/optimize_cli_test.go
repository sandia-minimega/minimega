// Copyright 2015-2023 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"fmt"
	"runtime"
	"testing"

	"github.com/google/go-cmp/cmp"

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

func TestOptimizeCommand(t *testing.T) {
	ns := nsTNew(t, "optimize")
	old := ksmEnabled
	t.Cleanup(func() { ksmEnabled = old })

	check := func(want ...string) {
		t.Helper()
		if diff := cmp.Diff([][]string{want}, runCmdOK(t, ns, "optimize")[0].Tabular); diff != "" {
			t.Errorf("optimize (-want +got):\n%s", diff)
		}
	}
	ksmEnabled = false
	check("disabled", "disabled", "disabled")
	for _, cmd := range []string{"optimize ksm false", "clear optimize ksm"} {
		if got := runCmdErr(t, ns, cmd); got != "ksm is not enabled" {
			t.Errorf("%q: error %q", cmd, got)
		}
	}

	ksmEnabled = true
	if got := runCmdOK(t, ns, "optimize ksm")[0].Response; got != "true" {
		t.Errorf("optimize ksm = %q", got)
	}
	runCmdOK(t, ns, "optimize hugepages /nosuch/pages")
	check("enabled", "/nosuch/pages", "disabled")
	if got := runCmdOK(t, ns, "optimize hugepages")[0].Response; got != "/nosuch/pages" {
		t.Errorf("optimize hugepages = %q", got)
	}

	runCmdOK(t, ns, "clear optimize hugepages")
	check("enabled", "disabled", "disabled")

	ksmEnabled = false
	runCmdOK(t, ns, "optimize hugepages /nosuch/pages")
	runCmdOK(t, ns, "clear optimize")
	check("disabled", "disabled", "disabled")
}
