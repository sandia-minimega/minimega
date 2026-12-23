// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

// Bug: "clear router <vm>" left the default gateway and the upstream DNS server.
func TestClearRouterRemovesAll(t *testing.T) {
	ns, r := rtrTFull(t)
	runCmdOK(t, ns, "clear router rtr")

	want := []string{
		"ip flush",
		"dnsmasq flush",
		"route del default",
		"dnsmasq commit",
		"bird flush",
		"bird commit",
		"fw flush",
		"fw default accept",
	}
	got := slices.DeleteFunc(rtrTLines(t, r), func(l string) bool {
		// a router always has these two
		return strings.HasPrefix(l, "log level ") || strings.HasPrefix(l, "bird routerid ")
	})
	if d := cmp.Diff(want, got); d != "" {
		t.Errorf("config (-want +got):\n%s", d)
	}

	runCmdOK(t, ns, "clear router")
	if got, want := runCmdErr(t, ns, "router rtr"), "vm rtr not a router"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}
