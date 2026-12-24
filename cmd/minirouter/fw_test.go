// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/internal/testenv"
)

// The addresses and ports of "fw ..." and of "fw chain ..." have the same rules.
func TestFWRules(t *testing.T) {
	logs := newGuest(t)
	calls := fakePrograms(t, "iptables")

	for _, tc := range []struct{ args, want, log string }{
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
	} {
		for _, action := range []string{"accept", "drop", "reject"} {
			for _, form := range []struct {
				line, rule string
				first      []string
			}{
				{line: "fw " + action + " in 1 ", rule: "FORWARD -i eth1"},
				{line: "fw " + action + " out lo ", rule: "FORWARD -o lo"},
				{line: "fw chain web action " + action + " ", rule: "web", first: []string{"iptables -N web"}},
			} {
				want := form.first
				if tc.want != "" {
					want = append(slices.Clone(want), "iptables -A "+form.rule+" "+tc.want+" -j "+strings.ToUpper(action))
				}
				command(t, form.line+tc.args)
				if d := cmp.Diff(want, calls()); d != "" {
					t.Errorf("%v: programs (-want +got):\n%s", form.line+tc.args, d)
				}
				wantLog(t, logs, tc.log)
			}
		}
	}
}

func TestFWCommands(t *testing.T) {
	logs := newGuest(t)
	calls := fakePrograms(t, "iptables")

	for _, tc := range []struct {
		line, fail, output string
		want               []string
		log                string
	}{
		{line: "fw default accept", want: []string{"-P FORWARD ACCEPT"}},
		{line: "fw default drop", want: []string{"-P FORWARD DROP"}},
		{line: "fw default accept", fail: "*", want: []string{"-P FORWARD ACCEPT"}, log: "defaulting FORWARD to ACCEPT exit status 1: no"},
		{line: "fw default drop", fail: "*", want: []string{"-P FORWARD DROP"}, log: "defaulting FORWARD to DROP exit status 1: no"},
		{line: "fw chain web default action accept", want: []string{"-N web", "-A web -j ACCEPT"}},
		{line: "fw chain web default action drop", want: []string{"-N web", "-A web -j DROP"}},
		{line: "fw chain web default action reject", want: []string{"-N web", "-A web -j REJECT"}},
		{line: "fw chain web default action accept", fail: "* -A *", want: []string{"-N web", "-A web -j ACCEPT"}, log: "defaulting web chain to ACCEPT exit status 1: no"},
		{line: "fw chain web default action drop", fail: "* -A *", want: []string{"-N web", "-A web -j DROP"}, log: "defaulting web chain to DROP exit status 1: no"},
		{line: "fw chain web default action reject", fail: "* -A *", want: []string{"-N web", "-A web -j REJECT"}, log: "defaulting web chain to REJECT exit status 1: no"},
		{line: "fw chain web apply in 0", want: []string{"-N web", "-A FORWARD -i eth0 -j web"}},
		{line: "fw chain web apply out lo", want: []string{"-N web", "-A FORWARD -o lo -j web"}},
		{line: "fw chain web apply out 7", want: []string{"-N web"}, log: "getting interface name for index: no such network"},
		{line: "fw chain web apply out x", want: []string{"-N web"}, log: `converting interface index: strconv.Atoi: parsing "x"`},
		{line: "fw accept in 7 10.0.0.5 tcp", log: "getting interface name for index: no such network"},
		{line: "fw accept in x 10.0.0.5 tcp", log: `converting interface index: strconv.Atoi: parsing "x"`},
		{line: "fw accept in 0 10.0.0.5 nosuch", fail: "*", want: []string{"-A FORWARD -i eth0 -p nosuch -d 10.0.0.5 -j ACCEPT"},
			log: "adding iptables rule (FORWARD -i eth0 -p nosuch -d 10.0.0.5 -j ACCEPT) exit status 1: no"},
		// the chain can exist, because each rule of a chain creates it
		{line: "fw chain web apply in 0", fail: "* -N *", output: "Chain already exists.", want: []string{"-N web", "-A FORWARD -i eth0 -j web"}},
		{line: "fw chain web apply in 0", fail: "* -N *", want: []string{"-N web"}, log: "creating web chain exit status 1: no"},
	} {
		if tc.output == "" {
			tc.output = "no"
		}
		t.Setenv("FAKE_FAIL", tc.fail)
		t.Setenv("FAKE_OUTPUT", tc.output)
		command(t, tc.line)

		var want []string
		for _, args := range tc.want {
			want = append(want, "iptables "+args)
		}
		if d := cmp.Diff(want, calls()); d != "" {
			t.Errorf("%v: programs (-want +got):\n%s", tc.line, d)
		}
		wantLog(t, logs, tc.log)
	}
}

// fwFlush is what "fw flush" runs.
const fwFlush = `iptables -F
iptables -X
iptables -P INPUT ACCEPT
iptables -P FORWARD ACCEPT
iptables -P OUTPUT ACCEPT
iptables -N ESTABLISHED
iptables -A ESTABLISHED -p tcp -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT
iptables -A ESTABLISHED -p udp -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT
iptables -A ESTABLISHED -p icmp -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT
iptables -A ESTABLISHED -j RETURN
iptables -A FORWARD -j ESTABLISHED`

// A flush stops at the first step that fails, and names it.
func TestFWFlush(t *testing.T) {
	logs := newGuest(t)
	calls := fakePrograms(t, "iptables")
	steps := strings.Split(fwFlush, "\n")

	command(t, "fw flush")
	if d := cmp.Diff(steps, calls()); d != "" {
		t.Errorf("programs (-want +got):\n%s", d)
	}
	wantLog(t, logs, "")

	for i, what := range []string{
		"flushing rules", "deleting custom chains",
		"defaulting INPUT to ACCEPT", "defaulting FORWARD to ACCEPT", "defaulting OUTPUT to ACCEPT",
		"creating custom ESTABLISHED chain", "creating custom ESTABLISHED chain", "creating custom ESTABLISHED chain",
		"creating custom ESTABLISHED chain", "creating custom ESTABLISHED chain", "creating custom ESTABLISHED chain",
	} {
		os.Setenv("FAKE_FAIL", steps[i])
		command(t, "fw flush")
		if d := cmp.Diff(steps[:i+1], calls()); d != "" {
			t.Errorf("%q fails: programs (-want +got):\n%s", steps[i], d)
		}
		wantLog(t, logs, what+" exit status 1: it failed")
	}
}

// The kernel has the rules of a config, and the rules of the next one replace
// them.
func TestFWKernel(t *testing.T) {
	testenv.RequirePrivileged(t, "iptables")
	testenv.NetNS(t)
	logs := newGuest(t)

	const flush = `-P INPUT ACCEPT
-P FORWARD %v
-P OUTPUT ACCEPT
-N ESTABLISHED
-A FORWARD -j ESTABLISHED
-A ESTABLISHED -p tcp -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT
-A ESTABLISHED -p udp -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT
-A ESTABLISHED -p icmp -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT
-A ESTABLISHED -j RETURN`

	for _, tc := range []struct{ lines, policy, rules string }{
		{`fw flush
fw default drop
fw chain web action accept 10.0.0.5:443 tcp
fw chain web action drop 10.0.0.9:1 10.0.0.5:2 tcp
fw chain web default action reject
fw accept in 0 10.0.0.5:80 tcp
fw chain web apply in 0
fw drop out 1 10.0.0.0/24:99 10.0.0.5 udp`, "DROP", `-N web
-A FORWARD -d 10.0.0.5/32 -i eth0 -p tcp -m tcp --dport 80 -j ACCEPT
-A FORWARD -i eth0 -j web
-A FORWARD -s 10.0.0.0/24 -d 10.0.0.5/32 -o eth1 -p udp -m udp --sport 99 -j DROP
-A web -d 10.0.0.5/32 -p tcp -m tcp --dport 443 -j ACCEPT
-A web -s 10.0.0.9/32 -d 10.0.0.5/32 -p tcp -m tcp --sport 1 --dport 2 -j DROP
-A web -j REJECT --reject-with icmp-port-unreachable`},
		{"fw flush\nfw default accept", "ACCEPT", ""},
	} {
		commands(t, tc.lines)
		wantLog(t, logs, "")

		want := strings.Split(strings.TrimSpace(strings.Replace(flush, "%v", tc.policy, 1)+"\n"+tc.rules), "\n")
		got := strings.Split(program(t, "iptables", "-S"), "\n")
		slices.Sort(want)
		slices.Sort(got)
		if d := cmp.Diff(want, got); d != "" {
			t.Errorf("rules (-want +got):\n%s", d)
		}
	}
}
