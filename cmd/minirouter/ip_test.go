// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"net"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/internal/testenv"
)

// Bug: after a failed delete, "ip flush" forgot the address that stayed and
// kept one that was gone.
func TestIPFlushKeepsFailed(t *testing.T) {
	logs := newGuest(t)
	calls := fakePrograms(t, "ip")

	command(t, "ip add 0 10.0.0.1/24")
	command(t, "ip add 0 10.0.0.2/24")
	calls()

	t.Setenv("FAKE_FAIL", "ip addr del 10.0.0.2/24*")
	command(t, "ip flush")
	wantLog(t, logs, "exit status 1: it failed")
	if d := cmp.Diff(map[int][]string{0: {"10.0.0.2/24"}}, IPs); d != "" {
		t.Errorf("addresses (-want +got):\n%s", d)
	}

	t.Setenv("FAKE_FAIL", "")
	calls()
	command(t, "ip flush")
	if d := cmp.Diff([]string{"ip addr del 10.0.0.2/24 dev eth0"}, calls()); d != "" {
		t.Errorf("the next flush (-want +got):\n%s", d)
	}
	if len(IPs) != 0 {
		t.Errorf("addresses after the flush: %v", IPs)
	}
}

// addrs returns the addresses that the kernel has for the interface, and no
// IPv6 link-local address.
func addrs(t *testing.T, iface string) []string {
	t.Helper()

	i, err := net.InterfaceByName(iface)
	if err != nil {
		t.Fatal(err)
	}
	as, err := i.Addrs()
	if err != nil {
		t.Fatal(err)
	}

	var res []string
	for _, a := range as {
		if ip, _, err := net.ParseCIDR(a.String()); err == nil && !ip.IsLinkLocalUnicast() && !ip.IsLoopback() {
			res = append(res, a.String())
		}
	}
	slices.Sort(res)

	return res
}

// program runs a program on the goroutine of the test, and returns its output.
func program(t *testing.T, args ...string) string {
	t.Helper()

	out, err := exec.Command(args[0], args[1:]...).CombinedOutput()
	if err != nil {
		t.Fatalf("%q: %v: %s", args, err, out)
	}

	return strings.TrimSpace(string(out))
}

// Bug: a router that rebooted after a commit with no change of the addresses
// had no addresses. Now each commit has them, and an address that the
// interface has stays.
func TestIPUnchangedCommit(t *testing.T) {
	testenv.NetNS(t)
	testenv.RequireCommands(t, "ip")
	logs := newGuest(t)
	program(t, "ip", "link", "add", "eth0", "type", "veth", "peer", "name", "eth1")

	const adds = "ip add 0 10.0.0.1/24\nip add 0 10.0.0.2/24\nip add 0 fd00::1/64\nip add 1 10.0.1.1/24\nip add lo 11.0.0.1/32"
	check := func(what string) {
		t.Helper()

		got := [][]string{addrs(t, "eth0"), addrs(t, "eth1"), addrs(t, "lo")}
		want := [][]string{{"10.0.0.1/24", "10.0.0.2/24", "fd00::1/64"}, {"10.0.1.1/24"}, {"11.0.0.1/32"}}
		if d := cmp.Diff(want, got); d != "" {
			t.Errorf("%v: addresses (-want +got):\n%s", what, d)
		}
		wantLog(t, logs, "")
	}

	// a router that booted
	commands(t, adds)
	check("the first commit")

	commands(t, adds)
	check("the same commit")

	// a new minirouter does not know the addresses
	clear(IPs)
	commands(t, adds)
	check("a commit after a restart of minirouter")

	command(t, "ip flush")
	if got := slices.Concat(addrs(t, "eth0"), addrs(t, "eth1"), addrs(t, "lo")); got != nil {
		t.Errorf("addresses after the flush: %q", got)
	}
	wantLog(t, logs, "")
}
