// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/internal/testenv"
)

func TestRouteCommands(t *testing.T) {
	logs := newGuest(t)
	calls := fakePrograms(t, "route")

	for _, tc := range []struct{ line, fail, output, want, log string }{
		{line: "route add default gw 10.0.0.254", want: "route add default gw 10.0.0.254"},
		{line: "route add default gw 10.0.0.254", fail: "*", output: "no", want: "route add default gw 10.0.0.254", log: "unable to set default route: exit status 1: no"},
		{line: "route del default", want: "route del default"},
		{line: "route del default", fail: "*", output: "no", want: "route del default", log: "unable to delete default route: exit status 1: no"},
		// a router with no default route is not an error
		{line: "route del default", fail: "*", output: "SIOCDELRT: No such process", want: "route del default"},
	} {
		t.Setenv("FAKE_FAIL", tc.fail)
		t.Setenv("FAKE_OUTPUT", tc.output)
		command(t, tc.line)
		if d := cmp.Diff([]string{tc.want}, calls()); d != "" {
			t.Errorf("%v: programs (-want +got):\n%s", tc.line, d)
		}
		wantLog(t, logs, tc.log)
	}
}

// The kernel gets the default route, and a delete with no route logs no error.
func TestRouteKernel(t *testing.T) {
	testenv.RequirePrivileged(t, "ip", "route")
	testenv.NetNS(t)
	logs := newGuest(t)
	program(t, "ip", "link", "add", "eth0", "type", "veth", "peer", "name", "eth1")
	program(t, "ip", "link", "set", "eth1", "up")
	command(t, "ip add 0 10.0.0.1/24")

	command(t, "route add default gw 10.0.0.254")
	if got, want := program(t, "ip", "route", "show", "default"), "default via 10.0.0.254 dev eth0"; got != want {
		t.Errorf("default route = %q, want %q", got, want)
	}
	command(t, "route del default")
	command(t, "route del default")
	if got := program(t, "ip", "route", "show", "default"); got != "" {
		t.Errorf("default route after the delete = %q", got)
	}
	wantLog(t, logs, "")
}
