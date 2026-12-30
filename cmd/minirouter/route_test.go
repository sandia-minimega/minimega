// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/internal/testenv"
)

func TestRouteCommands(t *testing.T) {
	logs := newGuest(t)
	calls := fakePrograms(t, "ip")

	const (
		add4 = "ip -4 route replace default via 10.0.0.254 protocol static"
		add6 = "ip -6 route replace default via fd00::fe protocol static"
		del4 = "ip -4 route del default protocol static"
		del6 = "ip -6 route del default protocol static"
		all4 = "ip -4 route del default"
	)
	for _, tc := range []struct {
		line, fail, output string
		dhcp               bool
		want               []string
		log                string
	}{
		{line: "route add default gw 10.0.0.254", want: []string{add4, del6}},
		{line: "route add default gw fd00::fe", want: []string{del4, add6}},
		{line: "route add default gw 10.0.0.254", fail: add4, output: "no", want: []string{add4, del6}, log: "unable to set default route: exit status 1: no"},
		{line: "route del default", want: []string{all4, del6}},
		{line: "route del default", dhcp: true, want: []string{del4, del6}},
		{line: "route del default", fail: all4, output: "no", want: []string{all4, del6}, log: "unable to delete default route: exit status 1: no"},
		// a router with no default route, or with no IPv6, is not an error
		{line: "route del default", fail: "*", output: "RTNETLINK answers: No such process", want: []string{all4, del6}},
		{line: "route del default", fail: del6, output: "RTNETLINK answers: Operation not supported", want: []string{all4, del6}},
	} {
		t.Setenv("FAKE_FAIL", tc.fail)
		t.Setenv("FAKE_OUTPUT", tc.output)
		clear(IPs)
		if tc.dhcp {
			IPs[1] = []string{"dhcp"}
		}
		command(t, tc.line)
		if d := cmp.Diff(tc.want, calls()); d != "" {
			t.Errorf("%v (DHCP %v): programs (-want +got):\n%s", tc.line, tc.dhcp, d)
		}
		wantLog(t, logs, tc.log)
	}
}

// Bugs: a gateway change kept the default route to the old gateway, an
// unchanged gateway failed with "File exists", an IPv6 gateway failed with
// "Unknown host", and a router with DHCP lost its lease's route at each commit.
func TestRouteKernel(t *testing.T) {
	testenv.RequirePrivileged(t, "ip")
	testenv.NetNS(t)
	logs := newGuest(t)
	command(t, "route del default") // of a router with no addresses
	program(t, "ip", "link", "add", "eth0", "type", "veth", "peer", "name", "eth1")
	program(t, "ip", "link", "set", "eth1", "up")
	commands(t, "ip add 0 10.0.0.1/24\nip add 0 fd00::1/64")

	// defaults returns the gateways of the default routes, the one in use first
	defaults := func(version string) string {
		var res []string
		for _, l := range strings.Split(program(t, "ip", version, "route", "show", "default"), "\n") {
			if f := strings.Fields(l); len(f) > 2 {
				res = append(res, f[2])
			}
		}
		return strings.Join(res, " ")
	}

	const lease = "10.0.0.9"
	for _, tc := range []struct {
		line   string
		dhcp   bool
		v4, v6 string
	}{
		{line: "route add default gw 10.0.0.254", v4: "10.0.0.254"},
		{line: "route add default gw 10.0.0.254", v4: "10.0.0.254"},
		{line: "route add default gw 10.0.0.253", v4: "10.0.0.253"},
		{line: "route add default gw fd00::fe", v6: "fd00::fe"},
		{line: "route add default gw fd00::fd", v6: "fd00::fd"},
		{line: "route add default gw 10.0.0.254", v4: "10.0.0.254"},
		{line: "route del default"},
		{line: "route del default"},
		{line: "route add default gw fd00::fe", v6: "fd00::fe"},
		{line: "route del default"},
		// a default route that something else set
		{line: "route del default", dhcp: true, v4: lease},
		{line: "route add default gw 10.0.0.254", dhcp: true, v4: "10.0.0.254 " + lease},
		{line: "route add default gw fd00::fe", dhcp: true, v4: lease, v6: "fd00::fe"},
		{line: "route add default gw 10.0.0.253", dhcp: true, v4: "10.0.0.253 " + lease},
		{line: "route del default", dhcp: true, v4: lease},
		{line: "route del default"},
	} {
		delete(IPs, 1)
		if tc.dhcp {
			IPs[1] = []string{"dhcp"}
			// the route that dhclient-script sets
			program(t, "ip", "-4", "route", "replace", "default", "via", lease, "dev", "eth0", "metric", DHCP_METRIC)
		}
		command(t, tc.line)
		if d := cmp.Diff([]string{tc.v4, tc.v6}, []string{defaults("-4"), defaults("-6")}); d != "" {
			t.Errorf("%v (DHCP %v): gateways (-want +got):\n%s", tc.line, tc.dhcp, d)
		}
		wantLog(t, logs, "")
	}
}
