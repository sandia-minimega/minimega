// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/sandia-minimega/minimega/v2/internal/testenv"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
)

// Bug: "clear router <vm>" left the default gateway, the upstream DNS server, and
// the log level.
func TestClearRouterRemovesAll(t *testing.T) {
	ns, r := rtrTFull(t)
	runCmdOK(t, ns, "clear router rtr")

	want := []string{
		"log level error",
		"ip flush",
		"dnsmasq flush",
		"route del default",
		"dnsmasq commit",
		"bird flush",
		"bird commit",
		"fw flush",
		"fw default accept",
	}
	if d := cmp.Diff(want, rtrTLines(t, r)); d != "" {
		t.Errorf("config (-want +got):\n%s", d)
	}

	runCmdOK(t, ns, "clear router")
	if got, want := runCmdErr(t, ns, "router rtr"), "vm rtr not a router"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// Each form of "clear router <vm>" removes the lines of its feature, and no
// other lines.
func TestClearRouterParts(t *testing.T) {
	const bird = "bird static |bird ospf |bird bgp "

	seen := map[string]bool{}
	for _, tc := range []struct {
		args  string
		gone  string // prefixes of the lines that go away
		added string // the line that replaces them
	}{
		{"rid", "bird routerid ", "bird routerid 11.0.0.2"},
		{"interface", "ip add ", ""},
		{"interface 0", "ip add 0 ", ""},
		// a static address and dhcp on one interface
		{"interface 1 dhcp", "ip add 1 dhcp", ""},
		{"interface 1 10.0.2.1/24", "ip add 1 10.0.2.1/24", ""},
		{"interface 2 all", "ip add 2 ", ""},
		{"interface 7 11.0.0.1/32 lo", "ip add lo 11.0.0.1/32", ""},
		// the index has no effect here
		{"interface 7 all lo", "ip add lo ", ""},
		{"dhcp", "dnsmasq dhcp ", ""},
		{"dhcp 10.0.1.1", "dnsmasq dhcp relay ", ""},
		{"dhcp 10.0.0.1 range", "dnsmasq dhcp range ", ""},
		{"dhcp 10.0.0.1 router", "dnsmasq dhcp option router ", ""},
		{"dhcp 10.0.0.1 dns", "dnsmasq dhcp option dns ", ""},
		{"dhcp 10.0.0.1 netmask", "dnsmasq dhcp netmask ", ""},
		{"dhcp 10.0.0.1 static", "dnsmasq dhcp static ", ""},
		{"dhcp 10.0.0.1 static 00:11:22:33:44:55", "dnsmasq dhcp static 10.0.0.1 00:11:22:33:44:55 ", ""},
		{"dhcp 10.0.1.1 relay", "dnsmasq dhcp relay ", ""},
		{"dhcp 10.0.1.1 relay 10.0.0.2", "dnsmasq dhcp relay ", ""},
		{"dns", "dnsmasq dns ", ""},
		{"dns 10.0.0.5", "dnsmasq dns 10.0.0.5 ", ""},
		{"upstream", "dnsmasq upstream ", ""},
		{"dnsmasq", "dnsmasq custom ", ""},
		{"dnsmasq address=/x.example/10.0.0.6", `dnsmasq custom "address=`, ""},
		{"gw", "route add default ", "route del default"},
		{"ra", "dnsmasq ra ", ""},
		{"ra 2001:db8::", "dnsmasq ra 2001:db8::", ""},
		{"route", bird, ""},
		{"route static", "bird static 12.|bird static 15.", ""},
		{"route static all", "bird static 12.|bird static 15.", ""},
		{"route static 12.0.0.0/24", "bird static 12.", ""},
		{"route static all out", "bird static 13.|bird static 14.", ""},
		{"route static 13.0.0.0/24 out", "bird static 13.", ""},
		{"route namedstatic", "bird static 13.|bird static 14.|bird static 16.", ""},
		{"route ospf", "bird ospf ", ""},
		{"route ospf 0", "bird ospf 0 ", ""},
		{"route ospf 0 1", "bird ospf 0 1", ""},
		{"route ospf 0 export out", "bird ospf 0 filter out", ""},
		{"route bgp b", "bird bgp b ", ""},
		{"route bgp b rrclient", "bird bgp b rrclient", ""},
		{"fw", "fw default |fw chain |fw accept |fw reject |fw drop ", "fw default accept"},
	} {
		cmd := "clear router rtr " + tc.args
		seen[minicli.MustCompile(cmd).Pattern()] = true

		t.Run(tc.args, func(t *testing.T) {
			ns, r := rtrTFull(t)
			runCmdOK(t, ns, cmd)

			var want []string
			added := tc.added
			for _, l := range strings.Split(rtrTAllConfig, "\n") {
				if !slices.ContainsFunc(strings.Split(tc.gone, "|"), func(p string) bool { return strings.HasPrefix(l, p) }) {
					want = append(want, l)
				} else if added != "" {
					want, added = append(want, added), ""
				}
			}
			if d := cmp.Diff(rtrTSorted(want), rtrTSorted(rtrTLines(t, r))); d != "" {
				t.Errorf("config (-want +got):\n%s", d)
			}
		})
	}

	var missing []string
	for _, v := range routerCLIHandlers[1].PatternItems {
		if p := minicli.PatternItems(v).String(); !seen[p] {
			missing = append(missing, p)
		}
	}
	// TestClearRouterRemovesAll and TestClearRouterBGPSide have these
	want := []string{"clear router", "clear router <vm>", "clear router <vm> route bgp <processname> <local,neighbor>"}
	if d := cmp.Diff(want, missing); d != "" {
		t.Errorf("commands with no case (-want +got):\n%s", d)
	}
}

func TestClearRouterBGPSide(t *testing.T) {
	for side, want := range map[string]string{
		"local":    "BGP Local IP:\t\nBGP Local As:\t0\nBGP Neighbor IP:\t20.0.0.1\nBGP Neighbor As:\t200\n",
		"neighbor": "BGP Local IP:\t10.0.0.1\nBGP Local As:\t100\nBGP Neighbor IP:\t\nBGP Neighbor As:\t0\n",
	} {
		ns, _ := rtrTFull(t)
		runCmdOK(t, ns, "clear router rtr route bgp b "+side)
		if got := runCmdOK(t, ns, "router rtr")[0].Response; !strings.Contains(got, want) {
			t.Errorf("%v: want %q in:\n%s", side, want, got)
		}
	}
}

// A refused command gives its reason and does not change the config of the
// router rtr.
func TestRouterErrors(t *testing.T) {
	ns, vm := rtrTNamespace(t)
	ns.VMs.m[2] = nsTVM(2, ns.Name, "ct")

	if got, want := runCmdErr(t, ns, "clear router rtr"), "no such router rtr"; got != want {
		t.Errorf("clear of a VM with no router: got %q, want %q", got, want)
	}

	for _, args := range []string{
		"interface 0 10.0.0.1/24",
		"interface 7 11.0.0.1/32 lo",
		"dhcp 10.0.0.1 router 10.0.0.1",
		"route static 12.0.0.0/24 10.0.0.7",
		"route static 13.0.0.0/24 0 out",
		"route ospf 0 1",
		"route bgp b rrclient",
		"ra 2001:db8::",
		"fw chain web default action drop",
	} {
		runCmdOK(t, ns, "router rtr "+args)
	}
	r := ns.FindRouter(vm)
	before, summary := rtrTSorted(rtrTLines(t, r)), r.String()

	const notNumber = `strconv.Atoi: parsing "x": invalid syntax`
	for _, tc := range []struct{ cmd, want string }{
		{"router none commit", "vm not found: none"},
		{"router ct fw default drop", "firewall rules cannot be applied to minirouter containers"},
		{"router rtr interface x 10.0.0.1/24", "invalid network: x : " + notNumber},
		{"router rtr interface 3 10.0.0.1/24", "no such network index: 3"},
		{"router rtr interface 0 10.0.0.1", "invalid IP: 10.0.0.1"},
		{"router rtr interface 0 10.0.0.1/24", "IP 10.0.0.1/24 already exists"},
		{"router rtr interface 0 dhcp lo", "Cannot put dhcp on loopback"},
		{"router rtr interface 0 11.0.0.1 lo", "invalid IP: 11.0.0.1"},
		{"router rtr interface 8 11.0.0.1/32 lo", "IP 11.0.0.1/32 already exists"},
		{"router rtr interface 7 11.0.0.1/32 lo", "IP 11.0.0.1/32 already exists"},
		// Bug: a second loopback address at one index replaced the first.
		{"router rtr interface 7 11.0.0.2/32 lo", "loopback index 7 already has address 11.0.0.1/32"},
		// Bug: the guest refused the route to a gateway that needs its interface.
		{"router rtr gw fe80::1", "invalid gateway: fe80::1, IPv6 link-local addresses are not supported"},
		{"router rtr gw fe80::1%eth0", "invalid gateway: fe80::1%eth0, IPv6 link-local addresses are not supported"},
		{"router rtr rid x", "invalid routerid: x"},
		// Bug: BIRD refused its whole config for an ID that is not IPv4.
		{"router rtr rid 2001:db8::1", "invalid routerid: 2001:db8::1"},
		{"router rtr rid ::ffff:1.1.1.1", "invalid routerid: ::ffff:1.1.1.1"},
		// Bug: an OSPF interface that the VM does not have gave no error.
		{"router rtr route ospf 0 3", "no such network index: 3"},
		{"router rtr route ospf 1 -1 cost 10", "no such network index: -1"},
		{"router rtr route ospf 0 x", "invalid network: x : " + notNumber},
		// Bug: an empty option dropped its value and gave no error.
		{`router rtr route ospf 0 1 "" x`, "option must not be empty"},
		{"router rtr dhcp x netmask 255.0.0.0", "invalid listen address: x: netmask needs an IPv4 address"},
		// Bug: the guest dropped a route to a next hop that is not an address, and BIRD
		// refused its whole config for an address of the other IP version.
		{"router rtr route static 9.0.0.0/8 gw.example", "invalid next hop: gw.example, want an IP address, or 0 to reject the traffic"},
		{"router rtr route static 9.0.0.0/8 10.0.0.7/24 out", "invalid next hop: 10.0.0.7/24, want an IP address, or 0 to reject the traffic"},
		{"router rtr route static 9.0.0.0/8 ::ffff:10.0.0.7", "invalid next hop: ::ffff:10.0.0.7, want an IP address, or 0 to reject the traffic"},
		{"router rtr route static 2001:db8::/64 fe80::1%eth0", "invalid next hop: fe80::1%eth0, want an IP address, or 0 to reject the traffic"},
		{"router rtr route static 9.0.0.0/8 2001:db8::7", "invalid next hop: 2001:db8::7, want the IP version of 9.0.0.0/8"},
		{"router rtr route static 2001:db8::/64 10.0.0.7 out", "invalid next hop: 10.0.0.7, want the IP version of 2001:db8::/64"},
		// Bug: BIRD refused its whole config for a network that is not a prefix.
		{"router rtr route static 12.0.0.5/24 10.0.0.7", "invalid network: 12.0.0.5/24, want a network address such as 12.0.0.0/24"},
		{"router rtr route static 12.0.0.0 10.0.0.7 out", "invalid network: 12.0.0.0, want a network address such as 12.0.0.0/24"},
		{"router rtr route static 2001:db8::1/64 2001:db8::7", "invalid network: 2001:db8::1/64, want a network address such as 12.0.0.0/24"},
		{"router rtr route static x 0", "invalid network: x, want a network address such as 12.0.0.0/24"},
		// Bug: BIRD refused its whole config for a name with a different character, or
		// for one that is too long.
		{"router rtr route static 14.0.0.0/24 0 a/b", `invalid route name: "a/b": BIRD accepts letters, digits, and _ . : -, and at most 57 characters`},
		{"router rtr route static 2001:db8::/64 2001:db8::7 a@b", `invalid route name: "a@b": BIRD accepts letters, digits, and _ . : -, and at most 57 characters`},
		{"router rtr route static 14.0.0.0/24 0 " + rtrTLabel63[:58], `invalid route name: "` + rtrTLabel63[:58] + `": BIRD accepts letters, digits, and _ . : -, and at most 57 characters`},
		{"router rtr route bgp a/b local 10.0.0.1 100", `invalid BGP process name: "a/b": BIRD accepts letters, digits, and _ . : -, and at most 60 characters`},
		{"router rtr route bgp a@b rrclient", `invalid BGP process name: "a@b": BIRD accepts letters, digits, and _ . : -, and at most 60 characters`},
		{"router rtr route bgp é export all x", `invalid BGP process name: "é": BIRD accepts letters, digits, and _ . : -, and at most 60 characters`},
		{"router rtr route bgp " + rtrTLabel63[:61] + " neighbor 10.0.0.1 100", `invalid BGP process name: "` + rtrTLabel63[:61] + `": BIRD accepts letters, digits, and _ . : -, and at most 60 characters`},
		{"router rtr fw accept in x 10.0.0.1 tcp", "converting fw interface index: " + notNumber},
		{"router rtr fw accept in 3 10.0.0.1 tcp", "no such network index: 3"},
		{"router rtr fw accept in 0 10.0.0.1:x tcp", "validating fw destination port x: " + notNumber},
		{"router rtr fw accept in 0 10.0.0.1:1:2 tcp", "malformed fw destination 10.0.0.1:1:2"},
		{"router rtr fw accept in 0 10.0.0.1:x 10.0.0.2 tcp", "validating fw source port x: " + notNumber},
		{"router rtr fw accept in 0 10.0.0.1:1:2 10.0.0.2 tcp", "malformed fw source 10.0.0.1:1:2"},
		{"router rtr fw chain web action accept 10.0.0.1:x tcp", "validating fw destination port x: " + notNumber},
		{"router rtr fw chain web action accept 10.0.0.1:1:2 tcp", "malformed fw destination 10.0.0.1:1:2"},
		{"router rtr fw chain web action accept 10.0.0.1:x 10.0.0.2 tcp", "validating fw source port x: " + notNumber},
		{"router rtr fw chain web action accept 10.0.0.1:1:2 10.0.0.2 tcp", "malformed fw source 10.0.0.1:1:2"},
		// Bug: a port that the guest refuses gave no error.
		{"router rtr fw accept in 0 10.0.0.1:65536 tcp", "validating fw destination port 65536: must be from 0 to 65535"},
		{"router rtr fw accept in 0 10.0.0.1:-1 10.0.0.2 tcp", "validating fw source port -1: must be from 0 to 65535"},
		{"router rtr fw chain web action accept 10.0.0.1:-1 tcp", "validating fw destination port -1: must be from 0 to 65535"},
		{"router rtr fw chain web action accept 10.0.0.1:65536 10.0.0.2 tcp", "validating fw source port 65536: must be from 0 to 65535"},
		// Bug: a port with no address succeeded, and the guest dropped the rule.
		{"router rtr fw accept in 0 :80 tcp", "fw destination :80 has no address: use 0.0.0.0/0:80 for any address"},
		{"router rtr fw accept in 0 :80 10.0.0.2 tcp", "fw source :80 has no address: use 0.0.0.0/0:80 for any address"},
		{"router rtr fw chain web action drop :80 tcp", "fw destination :80 has no address: use 0.0.0.0/0:80 for any address"},
		{"router rtr fw chain web action drop :80 10.0.0.2 tcp", "fw source :80 has no address: use 0.0.0.0/0:80 for any address"},
		{"router rtr fw accept in 0 [2001:db8::5] tcp", "malformed fw destination [2001:db8::5]"},
		{"router rtr fw accept in 0 [10.0.0.1]:80 tcp", "malformed fw destination [10.0.0.1]:80"},
		{"router rtr fw accept in 0 [2001:db8::5]:x tcp", "validating fw destination port x: " + notNumber},
		{"router rtr fw accept in 0 fe80::1%eth0 10.0.0.2 tcp", "malformed fw source fe80::1%eth0"},
		{"router rtr fw accept in 0 0.0.0.0/0 2001:db8::5 tcp", "fw source 0.0.0.0/0 and destination 2001:db8::5 must both be IPv4 or both be IPv6"},
		{"router rtr fw chain web action drop [::/0]:80 10.0.0.2 tcp", "fw source [::/0]:80 and destination 10.0.0.2 must both be IPv4 or both be IPv6"},
		{"router rtr fw chain web apply in x", "converting fw chain interface index: " + notNumber},
		{"router rtr fw chain web apply in 3", "no such network index: 3"},
		{"router rtr fw chain none apply in 0", "unknown chain none"},
		// Bug: a chain with one of these names changed the chain that the guest has.
		{"router rtr fw chain ESTABLISHED action drop 10.0.0.1 tcp", "fw chain name ESTABLISHED is reserved: the router has a chain with this name"},
		{"router rtr fw chain INPUT default action drop", "fw chain name INPUT is reserved: the router has a chain with this name"},
		{"router rtr fw chain FORWARD action drop 10.0.0.1 10.0.0.2 tcp", "fw chain name FORWARD is reserved: the router has a chain with this name"},
		{"router rtr fw chain OUTPUT apply in 0", "fw chain name OUTPUT is reserved: the router has a chain with this name"},
		// Bug: a chain with the name of an action clashed with it.
		{"router rtr fw chain ACCEPT default action drop", "fw chain name ACCEPT is reserved: iptables has an action with this name"},
		{"router rtr fw chain DROP action accept 10.0.0.1 tcp", "fw chain name DROP is reserved: iptables has an action with this name"},
		{"router rtr fw chain REJECT action accept 10.0.0.1 10.0.0.2 tcp", "fw chain name REJECT is reserved: iptables has an action with this name"},
		{"router rtr fw chain RETURN apply in 0", "fw chain name RETURN is reserved: iptables has an action with this name"},
		{"router rtr fw chain QUEUE default action drop", "fw chain name QUEUE is reserved: iptables has an action with this name"},
		// Bug: the error of a host without the VM was not the one that a cluster ignores.
		{"clear router none", "vm not found: none"},
		{"clear router rtr interface x", notNumber},
		{"clear router rtr interface 0 x", "invalid IP: x"},
		{"clear router rtr interface 0 10.0.0.2/24", "no such network: 10.0.0.2/24"},
		{"clear router rtr interface 0 10.0.0.1/16", "no such network: 10.0.0.1/16"},
		{"clear router rtr interface 3 all", "no such network index: 3"},
		// Bug: the index -1 removed each address of the router.
		{"clear router rtr interface -1", "no such network index: -1"},
		{"clear router rtr interface -1 10.0.0.1/24", "no such network index: -1"},
		// Bug: a wrong address removed the loopback address of the index.
		{"clear router rtr interface 7 11.0.0.2/32 lo", "no such network: 11.0.0.2/32"},
		{"clear router rtr interface 8 11.0.0.1/32 lo", "no such network: 11.0.0.1/32"},
		{"clear router rtr dhcp 10.0.0.2", "no such address: 10.0.0.2"},
		{"clear router rtr dhcp 10.0.0.1 static 00:11:22:33:44:55", "no such mac: 00:11:22:33:44:55"},
		{"clear router rtr dns 10.0.0.5", "no such ip: 10.0.0.5"},
		{"clear router rtr dnsmasq x", "no such dnsmasq config line: x"},
		{"clear router rtr ra 2001:db8:1::", "no such subnet: 2001:db8:1::"},
		{"clear router rtr route static 9.0.0.0/8", "no such static route: 9.0.0.0/8"},
		{"clear router rtr route static 9.0.0.0/8 out", "no such network in named static route: 9.0.0.0/8"},
		{"clear router rtr route static all none", "no such named static route: none"},
		{"clear router rtr route ospf 9", "no such area: 9"},
		{"clear router rtr route ospf 0 9", "no such interface: 9"},
		{"clear router rtr route ospf 9 export x", "no such area: 9"},
		{"clear router rtr route ospf 0 export x", "no such filter: x"},
		{"clear router rtr route bgp none", "no such bgp process: none"},
		{"clear router rtr route bgp none rrclient", "no such bgp process: none"},
		// Bug: an empty value cleared all entries.
		{`clear router ""`, "vm must not be empty"},
		{`clear router rtr interface ""`, "network must not be empty"},
		{`clear router rtr interface 0 ""`, "IPv4/MASK must not be empty"},
		{`clear router rtr dhcp ""`, "listen must not be empty"},
		{`clear router rtr dhcp 10.0.0.1 static ""`, "mac must not be empty"},
		{`clear router rtr dhcp 10.0.0.1 relay ""`, "server must not be empty"},
		{`clear router rtr dns ""`, "ip must not be empty"},
		{`clear router rtr dnsmasq ""`, "empty dnsmasq config line"},
		{`clear router rtr dnsmasq "" " "`, "empty dnsmasq config line"},
		{`clear router rtr ra ""`, "subnet must not be empty"},
		{`clear router rtr route static ""`, "network must not be empty"},
		{`clear router rtr route static 12.0.0.0/24 ""`, "staticroutename must not be empty"},
		{`clear router rtr route ospf ""`, "area must not be empty"},
		{`clear router rtr route ospf 0 ""`, "network must not be empty"},
		{`clear router rtr route ospf 0 export ""`, "Ipv4/Mask must not be empty"},
		{`clear router rtr route bgp ""`, "processname must not be empty"},
	} {
		if got := runCmdErr(t, ns, tc.cmd); got != tc.want {
			t.Errorf("%v: got %q, want %q", tc.cmd, got, tc.want)
		}
	}

	if d := cmp.Diff(before, rtrTSorted(rtrTLines(t, r))); d != "" {
		t.Errorf("the refused commands changed the config (-before +after):\n%s", d)
	}
	// the config does not show an OSPF area with no interface
	if d := cmp.Diff(summary, r.String()); d != "" {
		t.Errorf("the refused commands changed the summary (-before +after):\n%s", d)
	}
}

// Bug: "clear router <vm>" gave an error for each host that does not have the VM.
func TestClearRouterCluster(t *testing.T) {
	ns := nsTNew(t, "clear-router-cluster")
	net := meshTStart(t)
	ns.VMs.m[1] = vmTKVM(t, 1, "rtr", NetConfig{})
	meshTHost(t, net, ns, "kn1").VMs.m[1] = vmTKVM(t, 1, "far", NetConfig{})

	for _, tc := range []struct {
		cmd  string
		want []string
	}{
		{"router rtr gw 10.0.0.254", []string{hostname + "||"}},
		{"router far gw 10.0.0.254", []string{"kn1||"}},
		{"clear router rtr gw", []string{hostname + "||"}},
		{"clear router rtr", []string{hostname + "||"}},
		{"clear router far", []string{"kn1||"}},
		{"clear router none", []string{hostname + "||vm not found: none"}},
		{"clear router", []string{"kn1||", hostname + "||"}},
		// a host with the VM and no router
		{"clear router rtr", []string{hostname + "||no such router rtr"}},
	} {
		if diff := cmp.Diff(tc.want, meshTRows(runCmd(t, ns, tc.cmd))); diff != "" {
			t.Errorf("%v: responses (-want +got):\n%s", tc.cmd, diff)
		}
	}
}

// Each value of a command with a list of values gets to the config.
func TestRouterChoices(t *testing.T) {
	ns, vm := rtrTNamespace(t)
	for _, tc := range []struct{ args, want string }{
		{"gw 10.0.0.254", "log level error"}, // the default
		{"log level fatal", "log level fatal"},
		{"log level error", "log level error"},
		{"log level warn", "log level warn"},
		{"log level info", "log level info"},
		{"log level debug", "log level debug"},
		{"gw 2001:db8::1", "route add default gw 2001:db8::1"},
		{"fw default drop", "fw default drop"},
		{"fw default accept", "fw default accept"},
		{"fw accept in 0 10.0.0.1:0 10.0.0.2:65535 tcp", "fw accept in 0 10.0.0.1:0 10.0.0.2:65535 tcp"},
		{"fw drop out 1 0.0.0.0/0:80 tcp", "fw drop out 1 0.0.0.0/0:80 tcp"},
		// Bug: an IPv6 address was malformed
		{"fw drop out 1 2001:db8::5 tcp", "fw drop out 1 2001:db8::5 tcp"},
		{"fw drop out 1 2001:db8::/64 [2001:db8::5]:80 tcp", "fw drop out 1 2001:db8::/64 [2001:db8::5]:80 tcp"},
		{"fw chain web action accept [::/0]:99 [2001:db8::/64]:80 tcp", "fw chain web action accept [::/0]:99 [2001:db8::/64]:80 tcp"},
		{"fw chain forward default action drop", "fw chain forward default action drop"},
		{"route static 14.0.0.0/24 0 A-1_.:" + rtrTLabel63[:51], "bird static 14.0.0.0/24 null A-1_.:" + rtrTLabel63[:51]},
		{"route bgp " + rtrTLabel63[:60] + " rrclient", "bird bgp " + rtrTLabel63[:60] + " rrclient"},
		{"route ospf 0 lo", "bird ospf 0 lo"},
		{`route ospf 0 lo stub ""`, `bird ospf 0 lo "stub" ""`},
	} {
		runCmdOK(t, ns, "router rtr "+tc.args)
		if got := rtrTLines(t, ns.FindRouter(vm)); !slices.Contains(got, tc.want) {
			t.Errorf("%v: no line %q in %q", tc.args, tc.want, got)
		}
	}
}

// Bug: the named routes and the firewall chains had a random order.
func TestRouterSummary(t *testing.T) {
	const want = `IPs:
Network: 0: [10.0.0.1/24]
Network: 1: [dhcp 10.0.2.1/24]
Network: 2: [2001:db8::1/64]
Loopback IPs:
11.0.0.1/32
11.0.0.2/32

Listen address: 10.0.0.1
Low address:    10.0.0.2
High address:   10.0.0.9
Netmask:        255.255.255.0
Router:         10.0.0.1
DNS:            10.0.0.3
Static IPs:
     00:11:22:33:44:55 10.0.0.5
     00:11:22:33:44:66 10.0.0.6

Listen address: 10.0.1.1
Low address:
High address:
Relay to:       10.0.0.2
Router:
DNS:
Static IPs:

DNS:
10.0.0.5	h.example
10.0.0.5	i.example
10.0.0.6	j.example

Upstream DNS: 8.8.8.8
Custom dnsmasq config:
address=/x.example/10.0.0.6
txt-record=a,"b # c"

Default Gateway: 10.0.0.254
Router Advertisements:
2001:db8:1::
2001:db8::

Static Routes:
12.0.0.0/24	10.0.0.7
15.0.0.0/24	10.0.0.9

Named Static Routes:
other
	16.0.0.0/24	10.0.0.8
out
	13.0.0.0/24
	14.0.0.0/24	10.0.0.8

OSPF Area:	0
Interfaces:
	1
	2
OSPF Export Networks or Routes:
	10.0.0.0/24
	out

OSPF Area:	1
Interfaces:
	2

BGP Process Name:	b
BGP Local IP:	10.0.0.1
BGP Local As:	100
BGP Neighbor IP:	20.0.0.1
BGP Neighbor As:	200
BGP RouteReflector:	true
BGP Export Networks or Routes:
	all
	out

BGP Process Name:	c
BGP Local IP:	10.0.0.1
BGP Local As:	101
BGP Neighbor IP:	20.0.0.2
BGP Neighbor As:	201
BGP RouteReflector:	false

Firewall Rules:
  (iface 0) incoming: <any> --> 10.0.0.5:80 via tcp -> accept
  (iface 0) incoming: <any> --> <any> via <any> -> web
  (iface 1) outgoing: 10.0.0.0/24 --> 10.0.0.5 via udp -> reject
  (iface 1) outgoing: 10.0.0.0/24:99 --> 10.0.0.5 via udp -> drop
  (iface 2) outgoing: [2001:db8::/64]:99 --> [2001:db8:1::5]:80 via tcp -> accept
  (iface 2) outgoing: <any> --> <any> via <any> -> web
  Default Action: drop
Firewall Chains:
  Default Action (low): reject
  Default Action (mid): drop
  web: <any> --> 10.0.0.5:443 via tcp -> accept
  web: 10.0.0.9:1 --> 10.0.0.5:2 via tcp -> drop
  web: <any> --> 10.0.0.9 via tcp -> reject
  Default Action (web): accept
Log:
	one
	two
`

	trailing := regexp.MustCompile(` +\n`)

	ns, r := rtrTFull(t)
	r.vm.SetTag("minirouter_log", "one\ntwo")
	// a random order can be the sorted one by chance
	for range 200 {
		got := trailing.ReplaceAllString(runCmdOK(t, ns, "router rtr")[0].Response, "\n")
		if d := cmp.Diff(want, got); d != "" {
			t.Fatalf("summary (-want +got):\n%s", d)
		}
	}
}

// rtrTLabel63 is the longest label of a host name.
var rtrTLabel63 = strings.Repeat("a", 63)

// rtrTDnsmasqValues has values that go to the guest's dnsmasq config as the
// line conf, which is empty for a server that dnsmasq would look up in DNS.
var rtrTDnsmasqValues = []struct{ args, conf, want string }{
	{"ra 2001:db8::", "dhcp-range=2001:db8::,ra-names", ""},
	{"ra 2001:db8::,slaac", "dhcp-range=2001:db8::,slaac,ra-names", ""},
	{"ra 2001:db8::,static,off-link", "dhcp-range=2001:db8::,static,off-link,ra-names", ""},
	{"ra 2001:db8::,2001:db8::9,slaac", "dhcp-range=2001:db8::,2001:db8::9,slaac,ra-names", ""},
	{"ra ::,constructor:lo", "dhcp-range=::,constructor:lo,ra-names", ""},
	{"ra 2001:db8::,64", "dhcp-range=2001:db8::,64,ra-names", `invalid subnet: 2001:db8::,64: "64" is not a dnsmasq RA mode`},
	{"ra 2001:db8::,slaac,1h", "dhcp-range=2001:db8::,slaac,1h,ra-names", `invalid subnet: 2001:db8::,slaac,1h: "1h" is not a dnsmasq RA mode`},
	{"ra 2001:db8::,", "dhcp-range=2001:db8::,,ra-names", `invalid subnet: 2001:db8::,: "" is not a dnsmasq RA mode`},
	{"ra 2001:db8::,constructor:lo", "dhcp-range=2001:db8::,constructor:lo,ra-names", `invalid subnet: 2001:db8::,constructor:lo: "constructor:lo" is not a dnsmasq RA mode`},
	{"ra 2001:db8::,2001:db8:1::9", "dhcp-range=2001:db8::,2001:db8:1::9,ra-names", `invalid subnet: 2001:db8::,2001:db8:1::9: "2001:db8:1::9" is not a dnsmasq RA mode`},
	{"ra 2001:db8::,slaac,2001:db8::9", "dhcp-range=2001:db8::,slaac,2001:db8::9,ra-names", `invalid subnet: 2001:db8::,slaac,2001:db8::9: "2001:db8::9" is not a dnsmasq RA mode`},
	{"ra 10.0.0.0", "dhcp-range=10.0.0.0,ra-names", "invalid subnet: 10.0.0.0, want an IPv6 subnet without a prefix length"},
	{"ra 2001:db8::%lo", "dhcp-range=2001:db8::%lo,ra-names", "invalid subnet: 2001:db8::%lo, want an IPv6 subnet without a prefix length"},
	{"ra 2001:db8::/64", "dhcp-range=2001:db8::/64,ra-names", "invalid subnet: 2001:db8::/64, want an IPv6 subnet without a prefix length"},
	{"dhcp 10.0.0.1 router 10.0.0.1,10.0.0.2/24", "dhcp-option=option:router,10.0.0.1,10.0.0.2/24", ""},
	{"dhcp 10.0.0.1 router 10.0.0.1/x", "dhcp-option=option:router,10.0.0.1/x", "invalid router address: 10.0.0.1/x, want IPv4"},
	{"dhcp 10.0.0.1 router 2001:db8::1", "dhcp-option=option:router,2001:db8::1", "invalid router address: 2001:db8::1, want IPv4"},
	{"dhcp 10.0.0.1 router ::ffff:10.0.0.1", "dhcp-option=option:router,::ffff:10.0.0.1", "invalid router address: ::ffff:10.0.0.1, want IPv4"},
	{"dhcp 10.0.0.1 dns 10.0.0.3,10.0.0.4", "dhcp-option=option:dns-server,10.0.0.3,10.0.0.4", ""},
	{"dhcp 10.0.0.1 dns 10.0.0.3,2001:db8::1", "dhcp-option=option:dns-server,10.0.0.3,2001:db8::1", "invalid DNS server address: 10.0.0.3,2001:db8::1, want IPv4"},
	{"dhcp 10.0.0.1 range 10.0.0.2 10.0.0.9,1h", "dhcp-range=10.0.0.2,10.0.0.9,1h", ""},
	{"dhcp 10.0.0.1 range 10.0.0.2 static", "dhcp-range=10.0.0.2,static", ""},
	{"dhcp 10.0.0.1 range 10.0.0.2 proxy", "dhcp-range=10.0.0.2,proxy", ""},
	{"dhcp 10.0.0.1 range tag:red,10.0.0.2 10.0.0.9", "dhcp-range=set:10.0.0.1,tag:red,10.0.0.2,10.0.0.9", ""},
	{"dhcp 10.0.0.1 range 10.0.0.999 10.0.0.254", "dhcp-range=10.0.0.999,10.0.0.254", "invalid DHCP range: 10.0.0.999 is not an address"},
	{"dhcp 10.0.0.1 range 10.0.0.2, 10.0.0.9", "dhcp-range=10.0.0.2,,10.0.0.9", "invalid DHCP range:  is not an address"},
	{"dhcp 10.0.0.1 range 10.0.0.2 10.0.0.256,1h", "dhcp-range=10.0.0.2,10.0.0.256,1h", "invalid DHCP range: 10.0.0.256 is not an address or a dnsmasq mode"},
	{"dhcp 10.0.0.1 range 10.0.0.2 1h", "dhcp-range=10.0.0.2,1h", "invalid DHCP range: 1h is not an address or a dnsmasq mode"},
	{"dhcp 2001:db8::1 range fe80::2%lo fe80::9", "dhcp-range=fe80::2%lo,fe80::9", "invalid DHCP range: fe80::2%lo is not an address"},
	{"dhcp 2001:db8::1 range fe80::2 fe80::9%lo", "dhcp-range=fe80::2,fe80::9%lo", "invalid DHCP range: fe80::9%lo is not an address or a dnsmasq mode"},
	{"dhcp 2001:db8::1 range 2001:db8::2 slaac", "dhcp-range=2001:db8::2,slaac", ""},
	{"dhcp 2001:db8::1 range 2001:db8::2 64", "dhcp-range=2001:db8::2,64", ""},
	{"dhcp 2001:db8::1 range ::2 constructor:lo", "dhcp-range=::2,constructor:lo", ""},
	{"dhcp 2001:db8::1 range 2001:db8::2 1h", "dhcp-range=2001:db8::2,1h", ""},
	{"dhcp 2001:db8::1 range 2001:db8::2 ra-stateless,64", "dhcp-range=2001:db8::2,ra-stateless,64", ""},
	{"dhcp 2001:db8::1 range 2001:db8::2 constructor:lo", "dhcp-range=2001:db8::2,constructor:lo", "invalid DHCP range: constructor:lo is not an address or a dnsmasq mode"},
	{"dhcp 2001:db8::1 range 2001:db8::2 proxy", "dhcp-range=2001:db8::2,proxy", "invalid DHCP range: proxy is not an address or a dnsmasq mode"},
	{"dhcp 2001:db8::1 range 2001:db8::2 10.0.0.999", "dhcp-range=2001:db8::2,10.0.0.999", "invalid DHCP range: 10.0.0.999 is not an address or a dnsmasq mode"},
	{"dhcp 2001:db8::1 range 2001:db8::2 ,64", "dhcp-range=2001:db8::2,,64", "invalid DHCP range:  is not an address or a dnsmasq mode"},
	{"dhcp 2001:db8::1 range 2001:db8::2 2001:db8::x", "dhcp-range=2001:db8::2,2001:db8::x", "invalid DHCP range: 2001:db8::x is not an address or a dnsmasq mode"},
	{"dhcp 2001:db8::1 range 2001:db8::2 2001:db8::9", "dhcp-range=2001:db8::2,2001:db8::9", ""},
	{"dhcp 10.0.0.1 range 10.0.0.2 2001:db8::9,1h", "dhcp-range=10.0.0.2,2001:db8::9,1h", "DHCP range 10.0.0.2 to 2001:db8::9,1h must be all IPv4 or all IPv6"},
	{"dhcp 10.0.0.1 static 00:11:22:33:44:5A 10.0.0.5", "dhcp-host=set:10.0.0.1,00:11:22:33:44:5A,10.0.0.5", ""},
	{"dhcp 10.0.0.1 static 06-00:11:22:*:*:* 10.0.0.5,web,1h", "dhcp-host=set:10.0.0.1,06-00:11:22:*:*:*,10.0.0.5,web,1h", ""},
	{"dhcp 10.0.0.1 static id:01:02,tag:red 10.0.0.5/24", "dhcp-host=set:10.0.0.1,id:01:02,tag:red,10.0.0.5/24", ""},
	{"dhcp 10.0.0.1 static id:web ignore", "dhcp-host=set:10.0.0.1,id:web,ignore", ""},
	{"dhcp 10.0.0.1 static .web 10.0.0.5,", "dhcp-host=set:10.0.0.1,.web,10.0.0.5,", ""},
	{"dhcp 2001:db8::1 static web [2001:db8::5]", "dhcp-host=set:2001:db8::1,web,[2001:db8::5]", ""},
	{"dhcp 10.0.0.1 static x:y 10.0.0.5", "dhcp-host=set:10.0.0.1,x:y,10.0.0.5", "invalid MAC address: x:y"},
	{"dhcp 10.0.0.1 static 00:11:22:33:44:5g 10.0.0.5", "dhcp-host=set:10.0.0.1,00:11:22:33:44:5g,10.0.0.5", "invalid MAC address: 00:11:22:33:44:5g"},
	{"dhcp 10.0.0.1 static id:zz:1 10.0.0.5", "dhcp-host=set:10.0.0.1,id:zz:1,10.0.0.5", "invalid MAC address: id:zz:1"},
	{"dhcp 10.0.0.1 static * 10.0.0.5", "dhcp-host=set:10.0.0.1,*,10.0.0.5", "invalid MAC address: *"},
	{"dhcp 10.0.0.1 static web/x 10.0.0.5", "dhcp-host=set:10.0.0.1,web/x,10.0.0.5", "invalid MAC address: web/x"},
	{"dhcp 10.0.0.1 static 00:11:22:33:44:55 10.0.0.5:80", "dhcp-host=set:10.0.0.1,00:11:22:33:44:55,10.0.0.5:80", "invalid static DHCP address: 10.0.0.5:80"},
	{"dhcp 10.0.0.1 static 00:11:22:33:44:55 [10.0.0.5]", "dhcp-host=set:10.0.0.1,00:11:22:33:44:55,[10.0.0.5]", "invalid static DHCP address: [10.0.0.5]"},
	{"dhcp 10.0.0.1 static 00:11:22:33:44:55 [fe80::1%lo]", "dhcp-host=set:10.0.0.1,00:11:22:33:44:55,[fe80::1%lo]", "invalid static DHCP address: [fe80::1%lo]"},
	{"dhcp 10.0.0.1 static 00:11:22:33:44:55 10.0.0.0/24", "dhcp-host=set:10.0.0.1,00:11:22:33:44:55,10.0.0.0/24", ""},
	{"dhcp 10.0.0.1 static 00:11:22:33:44:55 [2001:db8::5/]", "dhcp-host=set:10.0.0.1,00:11:22:33:44:55,[2001:db8::5/]", ""},
	{"dhcp 10.0.0.1 static 00:11:22:33:44:55 [2001:db8::5/64]", "dhcp-host=set:10.0.0.1,00:11:22:33:44:55,[2001:db8::5/64]", ""},
	{"dhcp 10.0.0.1 static 00:11:22:33:44:55 [2001:db8::5/128]", "dhcp-host=set:10.0.0.1,00:11:22:33:44:55,[2001:db8::5/128]", ""},
	{"dhcp 10.0.0.1 static 00:11:22:33:44:55 [2001:db8::/120]", "dhcp-host=set:10.0.0.1,00:11:22:33:44:55,[2001:db8::/120]", ""},
	{"dhcp 10.0.0.1 static 00:11:22:33:44:55 [2001:db8:0:1::/32]", "dhcp-host=set:10.0.0.1,00:11:22:33:44:55,[2001:db8:0:1::/32]", ""},
	{"dhcp 10.0.0.1 static 00:11:22:33:44:55 10/8", "dhcp-host=set:10.0.0.1,00:11:22:33:44:55,10/8", "invalid static DHCP address: 10/8"},
	{"dhcp 10.0.0.1 static 00:11:22:33:44:55 [2001:db8::/129]", "dhcp-host=set:10.0.0.1,00:11:22:33:44:55,[2001:db8::/129]", "invalid static DHCP address: [2001:db8::/129]"},
	{"dhcp 10.0.0.1 static 00:11:22:33:44:55 [2001:db8::/99999999999]", "dhcp-host=set:10.0.0.1,00:11:22:33:44:55,[2001:db8::/99999999999]", "invalid static DHCP address: [2001:db8::/99999999999]"},
	{"dhcp 10.0.0.1 static 00:11:22:33:44:55 [2001:db8::5/+64]", "dhcp-host=set:10.0.0.1,00:11:22:33:44:55,[2001:db8::5/+64]", "invalid static DHCP address: [2001:db8::5/+64]"},
	{"dhcp 10.0.0.1 static 00:11:22:33:44:55 [2001:db8::5/127]", "dhcp-host=set:10.0.0.1,00:11:22:33:44:55,[2001:db8::5/127]", "invalid static DHCP address: [2001:db8::5/127]"},
	{"dhcp 10.0.0.1 static 00:11:22:33:44:55 [2001:db8::5/63]", "dhcp-host=set:10.0.0.1,00:11:22:33:44:55,[2001:db8::5/63]", "invalid static DHCP address: [2001:db8::5/63]"},
	{"dhcp 10.0.0.1 static 00:11:22:33:44:55 [2001:db8::5/32]", "dhcp-host=set:10.0.0.1,00:11:22:33:44:55,[2001:db8::5/32]", "invalid static DHCP address: [2001:db8::5/32]"},
	{"dhcp 10.0.0.1 static web." + rtrTLabel63 + " 10.0.0.5", "dhcp-host=set:10.0.0.1,web." + rtrTLabel63 + ",10.0.0.5", ""},
	{"dhcp 10.0.0.1 static web." + rtrTLabel63 + "a 10.0.0.5", "dhcp-host=set:10.0.0.1,web." + rtrTLabel63 + "a,10.0.0.5", "invalid MAC address: web." + rtrTLabel63 + "a"},
	{"dhcp 10.0.0.1 static id:" + rtrTLabel63 + "a 10.0.0.5", "dhcp-host=set:10.0.0.1,id:" + rtrTLabel63 + "a,10.0.0.5", ""},
	{"upstream 2001:db8::1", "server=2001:db8::1", ""},
	{"upstream 8.8.8.8@lo", "server=8.8.8.8@lo", ""},
	{"upstream /x.example/10.0.0.6", "server=/x.example/10.0.0.6", ""},
	{"upstream /x.example/", "server=/x.example/", ""},
	{"upstream 10.1", "server=10.1", ""},
	{"upstream 10.16777215", "server=10.16777215", ""},
	{"upstream foo", "", ""},
	{"upstream NS_1.x-y.example@lo", "", ""},
	{"upstream /x.example/foo", "", ""},
	{"upstream 10.0.0.0/24", "", "invalid upstream server: 10.0.0.0/24"},
	{"upstream 10.0.0.6:53", "", "invalid upstream server: 10.0.0.6:53"},
	{"upstream /x.example/10.0.0.6:53", "", "invalid upstream server: /x.example/10.0.0.6:53"},
	{"upstream /x.example/@lo", "", "invalid upstream server: /x.example/@lo"},
	{"upstream 10.0.0.6,10.0.0.7", "", "invalid upstream server: 10.0.0.6,10.0.0.7"},
	{"upstream @/", "", "invalid upstream server: @/"},
	{"upstream 10.0.0.256", "", "invalid upstream server: 10.0.0.256"},
	{"upstream 10.0.0.", "", "invalid upstream server: 10.0.0."},
	{"upstream 10.0.0.1.2", "", "invalid upstream server: 10.0.0.1.2"},
	{"upstream 08.0.0.1", "", "invalid upstream server: 08.0.0.1"},
	{"upstream 10.16777216", "", "invalid upstream server: 10.16777216"},
	{"upstream /x.example/10.0.0.256", "", "invalid upstream server: /x.example/10.0.0.256"},
	{"upstream /x.example", "", "invalid upstream server: /x.example"},
}

// Bug: dnsmasq refused its whole config for a wrong value, such as an address of the
// wrong family, so the router gave no DHCP and no DNS.
func TestRouterDnsmasqValues(t *testing.T) {
	ns, vm := rtrTNamespace(t)
	for _, tc := range rtrTDnsmasqValues {
		runCmdOK(t, ns, "clear router")
		if got := runCmd(t, ns, "router rtr "+tc.args)[0].Error; got != tc.want {
			t.Errorf("%v: got %q, want %q", tc.args, got, tc.want)
		}
		r := ns.FindRouter(vm)
		if tc.want != "" && len(r.rad)+len(r.dhcp)+len(r.upstream) != 0 {
			t.Errorf("%v: the refused command changed the router:\n%v", tc.args, r)
		}
		if tc.want == "" && strings.HasPrefix(tc.args, "upstream ") && !slices.Contains(rtrTLines(t, r), "dnsmasq "+tc.args) {
			t.Errorf("%v: the config does not have the server:\n%v", tc.args, r)
		}
	}
}

// net2TDHCP has DHCP settings of more than one command. conf is the line of the
// guest for them. An empty want is no error of the commit.
var net2TDHCP = []struct {
	args       []string
	conf, want string
}{
	{[]string{"10.0.0.1 static 00:11:22:33:44:55 10.0.0.5"}, "dhcp-range=set:10.0.0.1,10.0.0.1,static", ""},
	{[]string{"2001:db8::1 static web [2001:db8::5]"}, "dhcp-range=set:2001:db8::1,2001:db8::1,static", ""},
	{[]string{"lan range 10.0.0.2 10.0.0.9", "lan router 10.0.0.1"}, "dhcp-range=set:lan,10.0.0.2,10.0.0.9", ""},
	{[]string{"lan,tag:blue,tag:red range 10.0.0.2 10.0.0.9", "lan,tag:blue,tag:red router 10.0.0.1"},
		"dhcp-range=set:lan,tag:blue,tag:red,10.0.0.2,10.0.0.9\ndhcp-option = tag:lan,tag:blue,tag:red, option:router, 10.0.0.1", ""},
	{[]string{"lan,tag:blue router 10.0.0.1"}, "dhcp-range=set:lan,tag:blue,lan,tag:blue,static", "invalid DHCP listen address: lan,tag:blue: dnsmasq needs an IP address"},
	{[]string{"lan,tag:blue,b range 10.0.0.2 10.0.0.9"}, "dhcp-range=set:lan,tag:blue,b,10.0.0.2,10.0.0.9", "invalid DHCP listen address: lan,tag:blue,b: dnsmasq needs an IP address"},
	{[]string{"lan,set:two range 10.0.0.2 10.0.0.9"}, "dhcp-range=set:lan,set:two,10.0.0.2,10.0.0.9", "invalid DHCP listen address: lan,set:two: dnsmasq needs an IP address"},
	{[]string{"lan router 10.0.0.1"}, "dhcp-range=set:lan,lan,static", "invalid DHCP listen address: lan: dnsmasq needs an IP address"},
	{[]string{"10.0.0.1/24 dns 10.0.0.1"}, "dhcp-range=set:10.0.0.1/24,10.0.0.1/24,static", "invalid DHCP listen address: 10.0.0.1/24: dnsmasq needs an IP address"},
	{[]string{"fe80::1%lo static web [2001:db8::5]"}, "dhcp-range=set:fe80::1%lo,fe80::1%lo,static", "invalid DHCP listen address: fe80::1%lo: dnsmasq needs an IP address"},
	{[]string{"10.0.0.1,b range 10.0.0.2 10.0.0.9"}, "dhcp-range=set:10.0.0.1,b,10.0.0.2,10.0.0.9", "invalid DHCP listen address: 10.0.0.1,b: dnsmasq needs an IP address"},
	{[]string{"10.0.0.1 netmask 255.255.255.0"}, "dhcp-range=set:10.0.0.1,10.0.0.1,static,255.255.255.0", ""},
	{[]string{"10.0.0.1 netmask 255.255.255.0", "10.0.0.1 range tag:red,10.0.0.2 10.0.0.9"}, "dhcp-range=set:10.0.0.1,tag:red,10.0.0.2,10.0.0.9,255.255.255.0", ""},
	{[]string{"10.0.0.1 netmask 255.255.255.0", "10.0.0.1 range 2001:db8::2 2001:db8::9"}, "dhcp-range=set:10.0.0.1,2001:db8::2,2001:db8::9,255.255.255.0",
		"DHCP on 10.0.0.1 has an IPv4 netmask and the IPv6 range 2001:db8::2 to 2001:db8::9"},
	{[]string{"10.0.0.1 range tag:red,2001:db8::2 static", "10.0.0.1 netmask 255.255.255.0"}, "dhcp-range=set:10.0.0.1,tag:red,2001:db8::2,static,255.255.255.0",
		"DHCP on 10.0.0.1 has an IPv4 netmask and the IPv6 range tag:red,2001:db8::2 to static"},
	// the guest uses only the relay
	{[]string{"10.0.0.1 netmask 255.255.255.0", "10.0.0.1 range 2001:db8::2 2001:db8::9", "10.0.0.1 relay 10.0.1.1"}, "dhcp-relay=10.0.0.1,10.0.1.1", ""},
}

// Bug: dnsmasq refused its whole config for some DHCP settings, so the router gave
// no DHCP and no DNS.
func TestRouterCommitDHCP(t *testing.T) {
	ns, _ := rtrTNamespace(t)
	for _, tc := range net2TDHCP {
		runCmdOK(t, ns, "clear router")
		for _, args := range tc.args {
			runCmdOK(t, ns, "router rtr dhcp "+args)
		}
		if got := runCmd(t, ns, "router rtr commit")[0].Error; got != tc.want {
			t.Errorf("commit after %q: got %q, want %q", tc.args, got, tc.want)
		}
	}

	// the guest gets no line for a listen address with no settings
	runCmdOK(t, ns, "clear router")
	runCmdOK(t, ns, "router rtr dhcp lan range 10.0.0.2 10.0.0.9")
	runCmdOK(t, ns, "clear router rtr dhcp lan range")
	runCmdOK(t, ns, "router rtr commit")
}

// dnsmasq accepts the values that the router commands and a commit accept, and no
// others.
func TestRouterDnsmasqValuesOnDnsmasq(t *testing.T) {
	testenv.RequireCommands(t, "dnsmasq")

	confs := map[string]bool{} // each line, and true when minimega accepts it
	for _, tc := range rtrTDnsmasqValues {
		confs[tc.conf] = tc.want == ""
	}
	for _, tc := range net2TDHCP {
		confs[tc.conf] = tc.want == ""
	}
	delete(confs, "")

	for conf, ok := range confs {
		file := cliTWrite(t, t.TempDir(), "test.conf", conf+"\n")
		if out, err := exec.Command("dnsmasq", "--test", "-C", file).CombinedOutput(); (err == nil) != ok {
			t.Errorf("dnsmasq --test with %q: %v: %s", conf, err, out)
		}
	}
}

// Bug: some examples in the help were not commands.
func TestRouterHelpExamples(t *testing.T) {
	ns, vm := rtrTNamespace(t)

	n := 0
	for _, h := range slices.Concat(routerCLIHandlers, dnsmasqCLIHandlers) {
		for _, l := range strings.Split(h.HelpLong, "\n") {
			cmd, ok := strings.CutPrefix(l, "\t")
			if !ok || !strings.HasPrefix(cmd, "router ") && !strings.HasPrefix(cmd, "dnsmasq ") {
				continue
			}
			n++

			if _, err := minicli.Compile(cmd); err != nil {
				t.Errorf("%q: %v", cmd, err)
			} else if args := strings.Fields(cmd); args[0] == "router" {
				vm.Name = args[1]
				if got := runCmd(t, ns, cmd)[0].Error; got != "" {
					t.Errorf("%q: %v", cmd, got)
				}
			}
		}
	}
	if n == 0 {
		t.Error("the help has no examples")
	}
}
