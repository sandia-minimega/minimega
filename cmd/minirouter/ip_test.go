// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"fmt"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"pgregory.net/rapid"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/internal/testenv"
)

func TestIPCommands(t *testing.T) {
	logs := newGuest(t)
	calls := fakePrograms(t, "ip", "dhclient")

	for _, tc := range []struct {
		line, fail string
		want       []string
		log        string
	}{
		{line: "ip add 0 10.0.0.1/24", want: []string{"ip link set eth0 up", "ip addr replace 10.0.0.1/24 dev eth0"}},
		{line: "ip add 0 fd00::1/64", want: []string{"ip link set eth0 up", "ip addr replace fd00::1/64 dev eth0"}},
		{line: "ip add lo 11.0.0.1/32", want: []string{"ip link set lo up", "ip addr replace 11.0.0.1/32 dev lo"}},
		{line: "ip add 1 10.0.1.1/24", fail: "ip link*", want: []string{"ip link set eth1 up"}, log: "exit status 1: it failed"},
		{line: "ip add 1 10.0.1.1/24", fail: "ip addr*", want: []string{"ip link set eth1 up", "ip addr replace 10.0.1.1/24 dev eth1"}, log: "exit status 1: it failed"},
		{line: "ip add 1 dhcp", fail: "dhclient*", want: []string{"ip link set eth1 up", "dhclient -e IF_METRIC=100 -pf /var/run/dhclient.minirouter-eth1.pid eth1"}, log: "exit status 1"},
		{line: "ip add lo dhcp", want: []string{"ip link set lo up"}, log: "Cannot put dhcp on Loopback interface"},
		{line: "ip add 2 10.0.2.1/24", log: "no such network"},
		{line: "ip add eth0 10.0.2.1/24", log: `parsing "eth0": invalid syntax`},
	} {
		t.Setenv("FAKE_FAIL", tc.fail)
		command(t, tc.line)
		if d := cmp.Diff(tc.want, calls()); d != "" {
			t.Errorf("%v: programs (-want +got):\n%s", tc.line, d)
		}
		wantLog(t, logs, tc.log)
	}

	// only the addresses that an interface has are in the record
	want := map[int][]string{0: {"10.0.0.1/24", "fd00::1/64"}, -1: {"11.0.0.1/32"}}
	if d := cmp.Diff(want, IPs); d != "" {
		t.Errorf("addresses (-want +got):\n%s", d)
	}

	t.Setenv("FAKE_FAIL", "")
	setVar(t, &sysClassNet, t.TempDir())
	command(t, "ip flush")
	wantLog(t, logs, "no such network")
	if d := cmp.Diff([]string{"ip addr del 11.0.0.1/32 dev lo"}, calls()); d != "" {
		t.Errorf("flush with no interfaces: programs (-want +got):\n%s", d)
	}
}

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

// Bug: "ip flush" forgot an interface with DHCP, and each commit started one
// more dhclient for it.
func TestIPDHCPRecord(t *testing.T) {
	logs := newGuest(t)
	calls := fakePrograms(t, "ip", "dhclient")

	const eth0, eth1 = "-pf /var/run/dhclient.minirouter-eth0.pid eth0", "-pf /var/run/dhclient.minirouter-eth1.pid eth1"
	for _, tc := range []struct {
		line string
		want []string
	}{
		{"ip add 0 dhcp", []string{"ip link set eth0 up", "dhclient -e IF_METRIC=100 " + eth0}},
		{"ip add 1 dhcp", []string{"ip link set eth1 up", "dhclient -e IF_METRIC=100 " + eth1}},
		{"ip add 1 dhcp", []string{"ip link set eth1 up"}},
		{"ip flush", []string{"dhclient -r " + eth0, "dhclient -r " + eth1}},
		{"ip flush", nil},
		{"ip add 0 dhcp", []string{"ip link set eth0 up", "dhclient -e IF_METRIC=100 " + eth0}},
	} {
		command(t, tc.line)
		got := calls()
		if tc.line == "ip flush" {
			slices.Sort(got)
		}
		if d := cmp.Diff(tc.want, got); d != "" {
			t.Errorf("%v: programs (-want +got):\n%s", tc.line, d)
		}
	}
	wantLog(t, logs, "")
}

// Bug: the release of a lease also removes the static IPv4 addresses. The flush
// then failed for them, and the record kept them.
func TestIPFlushReleasesLast(t *testing.T) {
	logs := newGuest(t)
	calls := fakePrograms(t, "ip", "dhclient")

	commands(t, "ip add 0 10.0.0.1/24\nip add 0 dhcp\nip add 0 10.0.0.2/24\nip add 0 dhcp")
	calls()
	command(t, "ip flush")
	want := []string{
		"ip addr del 10.0.0.2/24 dev eth0",
		"ip addr del 10.0.0.1/24 dev eth0",
		"dhclient -r -pf /var/run/dhclient.minirouter-eth0.pid eth0",
	}
	if d := cmp.Diff(want, calls()); d != "" {
		t.Errorf("programs (-want +got):\n%s", d)
	}
	wantLog(t, logs, "")
}

// The record has the addresses that the interfaces have after any commits, also
// when some of the programs fail.
func TestIPRecordModel(t *testing.T) {
	newGuest(t)
	fakePrograms(t, "ip", "dhclient")

	ips := []string{"10.0.0.1/24", "10.0.0.2/24", "dhcp"}
	rapid.Check(t, func(t *rapid.T) {
		clear(IPs)
		want := map[int]map[string]bool{0: {}, 1: {}}

		for range rapid.IntRange(1, 6).Draw(t, "commands") {
			idx, ip := rapid.IntRange(0, 1).Draw(t, "index"), rapid.SampledFrom(ips).Draw(t, "ip")
			fails := rapid.Bool().Draw(t, "fails")

			if rapid.IntRange(0, 3).Draw(t, "flush") == 0 {
				os.Setenv("FAKE_FAIL", "")
				if fails {
					os.Setenv("FAKE_FAIL", map[bool]string{
						true:  fmt.Sprintf("dhclient -r * eth%d", idx),
						false: fmt.Sprintf("ip addr del %v dev eth%d", ip, idx),
					}[ip == "dhcp"])
				}
				kept := fails && want[idx][ip]
				command(t, "ip flush")
				want = map[int]map[string]bool{0: {}, 1: {}}
				if kept {
					want[idx][ip] = true
				}
				continue
			}

			os.Setenv("FAKE_FAIL", "")
			if fails {
				os.Setenv("FAKE_FAIL", "ip link*")
			}
			command(t, fmt.Sprintf("ip add %d %v", idx, ip))
			if !fails {
				want[idx][ip] = true
			}
		}

		for idx, m := range want {
			if d := cmp.Diff(slices.Sorted(maps.Keys(m)), slices.Sorted(slices.Values(IPs[idx]))); d != "" {
				t.Fatalf("addresses of eth%d (-want +got):\n%s", idx, d)
			}
		}
	})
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

// Bug: a router that rebooted after a commit that changed no addresses came up
// with none.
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

// Bug: with one pid file, "dhclient -r" ended the dhclient of a different
// interface.
func TestIPDHCPOwnClient(t *testing.T) {
	testenv.RequirePrivileged(t, "dhclient", "dnsmasq", "ip", "nsenter", "sleep", "unshare")
	testenv.NetNS(t)
	logs := newGuest(t)

	// start runs a program until the end of the test
	start := func(args ...string) string {
		cmd := exec.Command(args[0], args[1:]...)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			cmd.Process.Kill()
			cmd.Wait()
		})
		return fmt.Sprint(cmd.Process.Pid)
	}

	// the DHCP server has a network namespace of its own, which sleep holds
	pid := start("unshare", "--net", "sleep", "60")
	polltest.Until(t, "the namespace of the server exists", func() bool {
		b, err := os.ReadFile("/proc/" + pid + "/comm")
		return err == nil && string(b) == "sleep\n"
	})
	server := []string{"nsenter", "--net", "--target", pid}
	for i := range 2 {
		peer := fmt.Sprintf("peer%d", i)
		program(t, "ip", "link", "add", fmt.Sprintf("eth%d", i), "type", "veth", "peer", "name", peer, "netns", pid)
		program(t, append(server, "ip", "addr", "add", fmt.Sprintf("10.0.%d.1/24", i), "dev", peer)...)
		program(t, append(server, "ip", "link", "set", peer, "up")...)
	}
	leases := filepath.Join(t.TempDir(), "leases")
	start(append(server, "dnsmasq", "--keep-in-foreground", "--user=root", "--port=0", "--no-ping", "--conf-file=/dev/null",
		"--pid-file=", "--log-facility=/dev/null", "--dhcp-leasefile="+leases,
		"--dhcp-range=10.0.0.10,10.0.0.10", "--dhcp-range=10.0.1.10,10.0.1.10")...)
	polltest.Until(t, "the server runs", func() bool {
		_, err := os.Stat(leases)
		return err == nil
	})

	// clients returns the interfaces that have a running dhclient
	clients := func() []string {
		var res []string
		for i := range 2 {
			b, err := os.ReadFile(fmt.Sprintf(DHCLIENT_PID, fmt.Sprint("eth", i)))
			if err != nil {
				continue
			}
			if _, err := os.Stat("/proc/" + strings.TrimSpace(string(b))); err == nil {
				res = append(res, fmt.Sprintf("eth%d", i))
			}
		}
		return res
	}
	t.Cleanup(func() { command(t, "ip flush") })

	command(t, "ip add 0 dhcp")
	command(t, "ip add 1 dhcp")
	// a dhclient writes its pid file after it left the foreground
	polltest.Until(t, "each interface has a dhclient", func() bool { return len(clients()) == 2 })
	if d := cmp.Diff([][]string{{"10.0.0.10/24"}, {"10.0.1.10/24"}}, [][]string{addrs(t, "eth0"), addrs(t, "eth1")}); d != "" {
		t.Errorf("leases (-want +got):\n%s", d)
	}
	// a default route of bird has the metric 0, and comes before the one of a lease
	if got, want := program(t, "ip", "-4", "route", "show", "default"), "default via 10.0.0.1 dev eth0 metric 100"; got != want {
		t.Errorf("default route of the lease = %q, want %q", got, want)
	}

	if err := ipDel(0, "dhcp"); err != nil {
		t.Error(err)
	}
	if d := cmp.Diff([]string{"eth1"}, clients()); d != "" {
		t.Errorf("clients after the release of eth0 (-want +got):\n%s", d)
	}
	if d := cmp.Diff([][]string{nil, {"10.0.1.10/24"}}, [][]string{addrs(t, "eth0"), addrs(t, "eth1")}); d != "" {
		t.Errorf("leases after the release of eth0 (-want +got):\n%s", d)
	}

	command(t, "ip flush")
	if got := slices.Concat(clients(), addrs(t, "eth1")); got != nil {
		t.Errorf("after the flush: %q", got)
	}
	wantLog(t, logs, "")
}
