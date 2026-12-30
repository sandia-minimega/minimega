// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"fmt"
	"net"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/internal/testenv"
)

// fwBuiltIn has the first lines of each table. The policy is the one of FORWARD.
const fwBuiltIn = `*filter
:INPUT ACCEPT [0:0]
:FORWARD %v [0:0]
:OUTPUT ACCEPT [0:0]
`

// fwFlush has the rules after "fw flush".
const fwFlush = `-A ESTABLISHED -p tcp -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT
-A ESTABLISHED -p udp -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT
-A ESTABLISHED -p %v -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT
-A ESTABLISHED -j RETURN
-A FORWARD -j ESTABLISHED
`

// fwTable returns the lines of the program that loads the whole table of an IP
// version.
func fwTable(version int, policy string, chains, rules []string) []string {
	program, icmp := "iptables-restore\n", "icmp"
	if version == 6 {
		program, icmp = "ip6tables-restore\n", "icmpv6"
	}

	res := strings.Split(program+fmt.Sprintf(fwBuiltIn, policy)+":ESTABLISHED - [0:0]", "\n")
	for _, c := range chains {
		res = append(res, ":"+c+" - [0:0]")
	}

	return slices.Concat(res, strings.Split(strings.TrimSpace(fmt.Sprintf(fwFlush, icmp)), "\n"), rules, []string{"COMMIT"})
}

// fwTables returns fwTable for IPv4, and then for IPv6 when the config has something
// for it.
func fwTables(policy string, chains, rules4, rules6 []string) []string {
	res := fwTable(4, policy, chains, rules4)
	if policy != "ACCEPT" || len(chains)+len(rules6) > 0 {
		res = append(res, fwTable(6, policy, chains, rules6)...)
	}

	return res
}

// The addresses and ports of "fw ..." and of "fw chain ..." have the same rules.
func TestFWRules(t *testing.T) {
	logs := newGuest(t)
	calls := fakePrograms(t, "iptables-restore", "ip6tables-restore")

	for _, tc := range []struct{ args, want, want6, log string }{
		{args: "10.0.0.5 tcp", want: "-p tcp -d 10.0.0.5"},
		{args: "10.0.0.5:80 tcp", want: "-p tcp -d 10.0.0.5 --dport 80"},
		{args: "10.0.0.0/24 10.0.0.5 udp", want: "-p udp -s 10.0.0.0/24 -d 10.0.0.5"},
		{args: "10.0.0.0/24:99 10.0.0.5:80 udp", want: "-p udp -s 10.0.0.0/24 --sport 99 -d 10.0.0.5 --dport 80"},
		{args: "10.0.0.5:http tcp", log: `converting destination port: strconv.Atoi: parsing "http": invalid syntax`},
		{args: "10.0.0.5:http 10.0.0.6 tcp", log: `converting source port: strconv.Atoi: parsing "http": invalid syntax`},
		{args: "1:2:3 tcp", log: "malformed destination"},
		{args: "1:2:3 10.0.0.5 tcp", log: "malformed source"},
		{args: `10.0.0.5:80 ""`, log: "must specify proto when specifying ports"},
		{args: `10.0.0.5:80 10.0.0.6 ""`, log: "must specify proto when specifying ports"},
		// Bug: a rule with an IPv6 address was malformed
		{args: "fd00::5 tcp", want6: "-p tcp -d fd00::5"},
		{args: "[fd00::5]:80 tcp", want6: "-p tcp -d fd00::5 --dport 80"},
		{args: "fd00::/64 fd00::5 udp", want6: "-p udp -s fd00::/64 -d fd00::5"},
		{args: "[::/0]:99 [fd00::5]:80 udp", want6: "-p udp -s ::/0 --sport 99 -d fd00::5 --dport 80"},
		{args: "fd00::5 icmp", want6: "-p icmpv6 -d fd00::5"},
		{args: "fd00::5 icmpv6", want6: "-p icmpv6 -d fd00::5"},
		{args: "[fd00::5]:http tcp", log: `converting destination port: strconv.Atoi: parsing "http": invalid syntax`},
		{args: `[fd00::5]:80 ""`, log: "must specify proto when specifying ports"},
		{args: "[fd00::5] tcp", log: "malformed destination"},
		{args: "[10.0.0.5]:80 tcp", log: "malformed destination"},
		{args: "fe80::1%eth0 tcp", log: "malformed destination"},
		{args: "10.0.0.5 fd00::5 tcp", log: "source and destination must both be IPv4 or both be IPv6"},
		{args: "fd00::5 0.0.0.0/0:80 tcp", log: "source and destination must both be IPv4 or both be IPv6"},
		{args: `"10.0.0.5\nCOMMIT" tcp`, log: `malformed dst: "10.0.0.5\nCOMMIT"`},
		{args: `"10.0.0.5\"" tcp`, log: `malformed dst: "10.0.0.5\""`},
		{args: `"10.0.0.5'" tcp`, log: `malformed dst: "10.0.0.5'"`},
		{args: `"10.0.0.5\\" tcp`, log: `malformed dst: "10.0.0.5\\"`},
		{args: `10.0.0.5 "tcp -j ACCEPT"`, log: `malformed proto: "tcp -j ACCEPT"`},
	} {
		for _, action := range []string{"accept", "drop", "reject"} {
			for _, form := range []struct {
				line, rule string
				chains     []string
			}{
				{line: "fw " + action + " in 1 ", rule: "FORWARD -i eth1"},
				{line: "fw " + action + " out lo ", rule: "FORWARD -o lo"},
				{line: "fw chain web action " + action + " ", rule: "web", chains: []string{"web"}},
			} {
				rule := func(match string) []string {
					if match == "" {
						return nil
					}
					return []string{"-A " + form.rule + " " + match + " -j " + strings.ToUpper(action)}
				}
				if strings.HasPrefix(tc.log, "malformed dst") || strings.HasPrefix(tc.log, "malformed proto") {
					form.chains = nil // the whole command is wrong
				}

				command(t, "fw flush")
				command(t, form.line+tc.args)
				wantLog(t, logs, tc.log)
				fwCommit()
				if d := cmp.Diff(fwTables("ACCEPT", form.chains, rule(tc.want), rule(tc.want6)), calls()); d != "" {
					t.Errorf("%v: programs (-want +got):\n%s", form.line+tc.args, d)
				}
				wantLog(t, logs, "")
			}
		}
	}
}

// Bug: "fw default drop" and the default action of a chain did not cover IPv6.
func TestFWCommands(t *testing.T) {
	logs := newGuest(t)
	calls := fakePrograms(t, "iptables-restore", "ip6tables-restore")

	for _, tc := range []struct {
		line   string
		policy string // the default is ACCEPT
		chains []string
		rules  []string
		log    string
	}{
		{line: "fw flush"},
		{line: "fw default accept"},
		{line: "fw default drop", policy: "DROP"},
		{line: "fw chain web default action accept", chains: []string{"web"}, rules: []string{"-A web -j ACCEPT"}},
		{line: "fw chain web default action drop", chains: []string{"web"}, rules: []string{"-A web -j DROP"}},
		{line: "fw chain web default action reject", chains: []string{"web"}, rules: []string{"-A web -j REJECT"}},
		{line: "fw chain web apply in 0", chains: []string{"web"}, rules: []string{"-A FORWARD -i eth0 -j web"}},
		{line: "fw chain web apply out lo", chains: []string{"web"}, rules: []string{"-A FORWARD -o lo -j web"}},
		{line: "fw chain web apply out 7", chains: []string{"web"}, log: "getting interface name for index: no such network"},
		{line: "fw chain web apply out x", chains: []string{"web"}, log: `converting interface index: strconv.Atoi: parsing "x"`},
		{line: "fw accept in 7 10.0.0.5 tcp", log: "getting interface name for index: no such network"},
		{line: "fw accept in x 10.0.0.5 tcp", log: `converting interface index: strconv.Atoi: parsing "x"`},
		// an older minimega sends these, and a jump to ACCEPT opens the firewall
		{line: "fw chain ACCEPT apply in 0", log: "fw chain name ACCEPT is reserved: iptables has an action with this name"},
		{line: "fw chain DROP apply in 0", log: "fw chain name DROP is reserved: iptables has an action with this name"},
		{line: "fw chain REJECT default action drop", log: "fw chain name REJECT is reserved: iptables has an action with this name"},
		{line: "fw chain RETURN apply out lo", log: "fw chain name RETURN is reserved: iptables has an action with this name"},
		{line: "fw chain QUEUE action accept 10.0.0.5 tcp", log: "fw chain name QUEUE is reserved: iptables has an action with this name"},
		// an older minimega accepts these names
		{line: "fw chain FORWARD default action drop", rules: []string{"-A FORWARD -j DROP"}},
		{line: "fw chain ESTABLISHED default action drop", rules: []string{"-A ESTABLISHED -j DROP"}},
	} {
		if tc.policy == "" {
			tc.policy = "ACCEPT"
		}
		command(t, "fw flush")
		command(t, tc.line)
		wantLog(t, logs, tc.log)
		fwCommit()
		if d := cmp.Diff(fwTables(tc.policy, tc.chains, tc.rules, tc.rules), calls()); d != "" {
			t.Errorf("%v: programs (-want +got):\n%s", tc.line, d)
		}
		wantLog(t, logs, "")
	}
}

// fwConfig has each kind of rule.
const fwConfig = `fw flush
fw default drop
fw chain web action accept 10.0.0.5:443 tcp
fw chain web action drop 10.0.0.9:1 10.0.0.5:2 tcp
fw chain web default action reject
fw accept in 0 10.0.0.5:80 tcp
fw chain web apply in 0
fw drop out 1 10.0.0.0/24:99 10.0.0.5 udp
fw chain web action accept [fd00::5]:443 tcp
fw drop out 1 [fd00::/64]:99 fd00::5 udp
`

// Bug: each commit accepted all traffic, and then added the rules one by one.
func TestFWCommit(t *testing.T) {
	logs := newGuest(t)
	calls := fakePrograms(t, "iptables", "iptables-restore", "ip6tables-restore")
	path, closed := serve(t)

	want := fwTables("DROP", []string{"web"}, []string{
		"-A web -p tcp -d 10.0.0.5 --dport 443 -j ACCEPT",
		"-A web -p tcp -s 10.0.0.9 --sport 1 -d 10.0.0.5 --dport 2 -j DROP",
		"-A web -j REJECT",
		"-A FORWARD -i eth0 -p tcp -d 10.0.0.5 --dport 80 -j ACCEPT",
		"-A FORWARD -i eth0 -j web",
		"-A FORWARD -o eth1 -p udp -s 10.0.0.0/24 --sport 99 -d 10.0.0.5 -j DROP",
	}, []string{
		"-A web -j REJECT",
		"-A FORWARD -i eth0 -j web",
		"-A web -p tcp -d fd00::5 --dport 443 -j ACCEPT",
		"-A FORWARD -o eth1 -p udp -s fd00::/64 --sport 99 -d fd00::5 -j DROP",
	})
	for _, tc := range []struct {
		what, config string
		want         []string
	}{
		{"the config", fwConfig, want},
		{"the same config", fwConfig, want},
		{"a config with no firewall", "bird flush\n", nil},
	} {
		sendConfig(t, path, tc.config)
		polltest.Within(t, tc.what, func() { <-closed })
		if d := cmp.Diff(tc.want, calls()); d != "" {
			t.Errorf("%v: programs (-want +got):\n%s", tc.what, d)
		}
		wantLog(t, logs, "")
	}
}

// A line that iptables rejects does not stop the other lines.
//
// Bug: while the lines loaded, the router accepted traffic that a chain drops.
func TestFWRefusedLine(t *testing.T) {
	logs := newGuest(t)
	calls := fakePrograms(t, "iptables-restore", "ip6tables-restore")

	for _, policy := range []string{"accept", "drop"} {
		commands(t, "fw flush\nfw default "+policy+"\nfw chain web default action drop\nfw accept in 0 10.0.0.5 nosuch\nfw chain web apply in 0")
		policy = strings.ToUpper(policy)
		want4 := fwTable(4, policy, []string{"web"}, []string{
			"-A web -j DROP", "-A FORWARD -i eth0 -p nosuch -d 10.0.0.5 -j ACCEPT", "-A FORWARD -i eth0 -j web",
		})
		want6 := fwTable(6, policy, []string{"web"}, []string{"-A web -j DROP", "-A FORWARD -i eth0 -j web"})

		t.Setenv("FAKE_FAIL", "* nosuch *")
		fwCommit()
		wantLog(t, logs, "adding iptables rule (-A FORWARD -i eth0 -p nosuch -d 10.0.0.5 -j ACCEPT) exit status 1: it failed")

		// the first program has the whole table, the next one an empty table, and
		// the last one the policy of the config
		want := slices.Concat(want4, strings.Split("iptables-restore\n"+fmt.Sprintf(fwBuiltIn, "DROP")+"COMMIT", "\n"))
		for _, l := range append(want4[5:len(want4)-1:len(want4)-1], ":FORWARD "+policy+" [0:0]") {
			want = append(want, "iptables-restore --noflush", "*filter", l, "COMMIT")
		}
		if d := cmp.Diff(append(want, want6...), calls()); d != "" {
			t.Errorf("%v: programs (-want +got):\n%s", policy, d)
		}
	}
}

// A guest with no ip6tables, or with no IPv6 in its kernel, loads the rules for
// IPv4. It logs one error, unless the config has nothing for IPv6.
func TestFWNoIPv6(t *testing.T) {
	logs := newGuest(t)
	calls := fakePrograms(t, "iptables-restore", "ip6tables", "ip6tables-restore")

	const refused4, refused6 = "loading the IPv4 firewall: exit status 1: it failed", "loading the IPv6 firewall: exit status 1: it failed"
	for _, tc := range []struct {
		lines, fail string
		want        []string
	}{
		{"fw flush\nfw default accept\nfw drop in 0 10.0.0.5 tcp", "ip6tables*", nil},
		{"fw flush\nfw default drop", "ip6tables*", []string{refused6}},
		{"fw flush\nfw chain web default action drop", "ip6tables*", []string{refused6}},
		{"fw flush\nfw drop in 0 fd00::5 tcp", "ip6tables*", []string{refused6}},
		{"fw flush\nfw default accept", "*", []string{refused4}},
		{"fw flush\nfw default drop", "*", []string{refused4, refused6}},
	} {
		t.Setenv("FAKE_FAIL", tc.fail)
		commands(t, tc.lines)
		fwCommit()

		got := logs.take()
		if n := strings.Count(got, "ERROR"); n != len(tc.want) {
			t.Errorf("%q: %d errors, want %d: %v", tc.lines, n, len(tc.want), got)
		}
		for _, l := range tc.want {
			if !strings.Contains(got, l) {
				t.Errorf("%q: log = %q, want %q", tc.lines, got, l)
			}
		}
		got4, got6 := calls(), len(tc.want) > 0 && tc.want[len(tc.want)-1] == refused6
		if !slices.Contains(got4, "iptables-restore") || slices.Contains(got4, "ip6tables-restore") != got6 {
			t.Errorf("%q: programs = %q", tc.lines, got4)
		}
	}
}

// Bug: each commit replaced the user's IPv6 table. A config with no IPv6 rules
// removes only the table of an earlier commit or minirouter.
func TestFWKeepsIPv6(t *testing.T) {
	testenv.RequirePrivileged(t, "ip6tables", "ip6tables-restore", "iptables-restore")
	testenv.NetNS(t)
	logs := newGuest(t)

	const user = "-P INPUT DROP\n-P FORWARD ACCEPT\n-P OUTPUT ACCEPT\n-N mine\n-A FORWARD -j mine"
	for _, tc := range []struct{ what, lines, want string }{
		{"no rules", "fw flush\nfw default accept", user},
		{"rules for IPv4", "fw flush\nfw default accept\nfw drop in 0 10.0.0.5 tcp", user},
		{"a rule for IPv6", "fw flush\nfw drop in 0 fd00::5 tcp", ""},
		{"the rule is gone", "fw flush\nfw default accept", "-P INPUT ACCEPT\n-P FORWARD ACCEPT\n-P OUTPUT ACCEPT"},
	} {
		if tc.want == user {
			for _, args := range []string{"-F", "-X", "-P INPUT DROP", "-N mine", "-A FORWARD -j mine"} {
				program(t, append([]string{"ip6tables"}, strings.Fields(args)...)...)
			}
			tc.want = program(t, "ip6tables", "-S")
		}
		commands(t, tc.lines)
		fwCommit()
		wantLog(t, logs, "")
		if got := program(t, "ip6tables", "-S"); tc.want != "" && got != tc.want {
			t.Errorf("%v: IPv6 rules =\n%v\nwant\n%v", tc.what, got, tc.want)
		}
		// a new minirouter does not know what an earlier one loaded
		fwData = newFirewall()
	}
}

// The kernel has the rules of a config, and the rules of the next one replace
// them.
func TestFWKernel(t *testing.T) {
	testenv.RequirePrivileged(t, "ip6tables", "ip6tables-restore", "iptables", "iptables-restore")
	testenv.NetNS(t)
	logs := newGuest(t)

	const flush = `-P INPUT ACCEPT
-P FORWARD %v
-P OUTPUT ACCEPT
-N ESTABLISHED
-A FORWARD -j ESTABLISHED
-A ESTABLISHED -p tcp -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT
-A ESTABLISHED -p udp -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT
-A ESTABLISHED -p %v -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT
-A ESTABLISHED -j RETURN
%v`
	const rules4 = `-N web
-A FORWARD -d 10.0.0.5/32 -i eth0 -p tcp -m tcp --dport 80 -j ACCEPT
-A FORWARD -i eth0 -j web
-A FORWARD -s 10.0.0.0/24 -d 10.0.0.5/32 -o eth1 -p udp -m udp --sport 99 -j DROP
-A web -d 10.0.0.5/32 -p tcp -m tcp --dport 443 -j ACCEPT
-A web -s 10.0.0.9/32 -d 10.0.0.5/32 -p tcp -m tcp --sport 1 --dport 2 -j DROP
-A web -j REJECT --reject-with icmp-port-unreachable`
	const rules6 = `-N web
-A FORWARD -i eth0 -j web
-A FORWARD -s fd00::/64 -d fd00::5/128 -o eth1 -p udp -m udp --sport 99 -j DROP
-A web -j REJECT --reject-with icmp6-port-unreachable
-A web -d fd00::5/128 -p tcp -m tcp --dport 443 -j ACCEPT`

	for _, tc := range []struct{ lines, policy, rules4, rules6, log string }{
		{fwConfig, "DROP", rules4, rules6, ""},
		// iptables refuses the chain name and the protocol, and loads the rest
		{fwConfig + "fw chain " + strings.Repeat("x", 40) + " action drop 10.0.0.5 tcp\nfw accept in 0 10.0.0.5 nosuch", "DROP", rules4, rules6, "nosuch"},
		{strings.Replace(fwConfig, "default drop", "default accept", 1) + "fw accept in 0 10.0.0.5 nosuch\nfw accept in 0 fd00::5 nosuch", "ACCEPT", rules4, rules6, "nosuch"},
		{"fw flush\nfw default accept", "ACCEPT", "", "", ""},
	} {
		commands(t, tc.lines)
		fwCommit()
		wantLog(t, logs, tc.log)

		for name, want := range map[string]string{
			"iptables":  fmt.Sprintf(flush, tc.policy, "icmp", tc.rules4),
			"ip6tables": fmt.Sprintf(flush, tc.policy, "ipv6-icmp", tc.rules6),
		} {
			if name == "ip6tables" && tc.rules6 == "" {
				want = "-P INPUT ACCEPT\n-P FORWARD ACCEPT\n-P OUTPUT ACCEPT"
			}
			// the name of the protocol depends on the version of ip6tables
			out := strings.ReplaceAll(program(t, name, "-S"), "-p icmpv6 ", "-p ipv6-icmp ")
			want, got := strings.Split(strings.TrimSpace(want), "\n"), strings.Split(out, "\n")
			slices.SortStableFunc(want, fwByChain)
			slices.SortStableFunc(got, fwByChain)
			if d := cmp.Diff(want, got); d != "" {
				t.Errorf("%v: rules (-want +got):\n%s", name, d)
			}
		}
	}
}

// fwByChain compares the lines of "iptables -S" by their command and their chain,
// because the chains have no fixed order.
func fwByChain(a, b string) int {
	return slices.Compare(strings.Fields(a)[:2], strings.Fields(b)[:2])
}

// Bug: a router that drops by default forwarded all IPv6 traffic. Neighbor
// discovery must still work.
func TestFWForward(t *testing.T) {
	testenv.RequirePrivileged(t, "ip", "ip6tables-restore", "iptables-restore")
	logs := newGuest(t)

	// a client, the router, and a server
	enter := linkedSpaces(t)
	enter(1)
	commands(t, "ip add 0 10.0.1.1/24\nip add 0 fd00:1::1/64\nip add 1 10.0.2.1/24\nip add 1 fd00:2::1/64")
	// these files are the ones of the network namespace of the thread
	for _, name := range []string{"ipv4/ip_forward", "ipv6/conf/all/forwarding"} {
		if err := os.WriteFile("/proc/sys/net/"+name, []byte("1"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	const config = `fw flush
fw default %v
fw accept in 0 10.0.2.5:80 tcp
fw accept in 0 [fd00:2::5]:80 tcp
`
	commands(t, fmt.Sprintf(config, "drop"))
	fwCommit()

	for i, side := range map[int]string{0: "1", 2: "2"} {
		enter(i)
		clear(IPs)
		commands(t, "ip add 0 10.0."+side+".5/24\nip add 0 fd00:"+side+"::5/64\nroute add default gw 10.0."+side+".1")
		program(t, "ip", "-6", "route", "add", "default", "via", "fd00:"+side+"::1")
	}
	enter(2)
	var servers []net.Listener
	for _, addr := range []string{"10.0.2.5:80", "10.0.2.5:81", "[fd00:2::5]:80", "[fd00:2::5]:81"} {
		var l net.Listener
		// the kernel first checks that no other host has the IPv6 address
		polltest.Until(t, "the server listens on "+addr, func() (ok bool) {
			var err error
			l, err = net.Listen("tcp", addr)
			return err == nil
		})
		defer l.Close()
		servers = append(servers, l)
	}

	connects := func(l net.Listener, wait time.Duration) bool {
		c, err := net.DialTimeout("tcp", l.Addr().String(), wait)
		if err == nil {
			c.Close()
		}
		return err == nil
	}
	wantConnects := func(l net.Listener) {
		t.Helper()
		polltest.UntilWithin(t, fmt.Sprintf("the client connects to %v", l.Addr()), mainWait, func() bool { return connects(l, time.Second) })
	}

	enter(0)
	for i, l := range servers {
		if i%2 == 0 {
			wantConnects(l)
		} else if connects(l, 100*time.Millisecond) {
			t.Errorf("the router forwarded a connection to %v", l.Addr())
		}
	}

	enter(1)
	commands(t, fmt.Sprintf(config, "accept"))
	fwCommit()
	enter(0)
	for _, l := range servers {
		wantConnects(l)
	}
	wantLog(t, logs, "")
}
