// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bufio"
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/sandia-minimega/minimega/v2/internal/ron"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	"pgregory.net/rapid"
)

// rtrTAll has an argument list for each router command that changes the config.
const rtrTAll = `log level debug
rid 1.1.1.1
interface 0 10.0.0.1/24
interface 1 dhcp
interface 2 2001:db8::1/64
interface 7 11.0.0.1/32 lo
dhcp 10.0.0.1 range 10.0.0.2 10.0.0.9
dhcp 10.0.0.1 router 10.0.0.1
dhcp 10.0.0.1 dns 10.0.0.3
dhcp 10.0.0.1 static 00:11:22:33:44:55 10.0.0.5
dhcp 10.0.0.1 netmask 255.255.255.0
dhcp 10.0.1.1 relay 10.0.0.2
dns 10.0.0.5 h.example
dns 10.0.0.5 i.example
upstream 8.8.8.8
dnsmasq address=/x.example/10.0.0.6
dnsmasq "txt-record=a,\"b # c\""
gw 10.0.0.254
ra 2001:db8::
route static 12.0.0.0/24 10.0.0.7
route static 13.0.0.0/24 0 out
route static 14.0.0.0/24 10.0.0.8 out
route ospf 0 1
route ospf 0 1 cost 10
route ospf 0 1 password "\"a b\""
route ospf 0 export 10.0.0.0/24
route ospf 0 export out
route bgp b local 10.0.0.1 100
route bgp b neighbor 20.0.0.1 200
route bgp b rrclient
route bgp b export all x
route bgp b export filter out
fw default drop
fw accept in 0 10.0.0.5:80 tcp
fw reject out 1 10.0.0.0/24 10.0.0.5 udp
fw drop out 1 10.0.0.0/24:99 10.0.0.5 udp
fw chain web action accept 10.0.0.5:443 tcp
fw chain web action drop 10.0.0.9:1 10.0.0.5:2 tcp
fw chain web action reject 10.0.0.9 tcp
fw chain web default action accept
fw chain low default action reject
fw chain mid default action drop
fw chain web apply in 0
fw chain web apply out 2`

// rtrTNamespace returns a namespace with a cc server and the VM rtr, which has
// 3 interfaces.
func rtrTNamespace(t *testing.T) (*Namespace, *KvmVM) {
	t.Helper()

	vm := vmTKVM(t, 1, "rtr", NetConfig{}, NetConfig{}, NetConfig{})
	vm.UUID = "rtr-uuid"
	ns := vmcTNamespace(t, vm)

	cc, err := ron.NewServer(t.TempDir(), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cc.Destroy)
	ns.ccServer, ns.routers = cc, map[int]*Router{}

	return ns, vm
}

// rtrTFull is rtrTNamespace that also runs each command of rtrTAll.
func rtrTFull(t *testing.T) (*Namespace, *Router) {
	t.Helper()

	ns, vm := rtrTNamespace(t)
	for _, l := range strings.Split(rtrTAll, "\n") {
		runCmdOK(t, ns, "router rtr "+l)
	}

	return ns, ns.FindRouter(vm)
}

// rtrTLines returns the config of r as the scanner of the guest splits it.
func rtrTLines(t rapid.TB, r *Router) []string {
	t.Helper()

	var b bytes.Buffer
	if err := r.writeConfig(&b); err != nil {
		t.Fatal(err)
	}

	var lines []string
	s := bufio.NewScanner(&b)
	for s.Scan() {
		lines = append(lines, s.Text())
	}
	if err := s.Err(); err != nil {
		t.Fatal(err)
	}

	return lines
}

// Bug: the router commands used the routers of a namespace with no lock.
func TestRouterConcurrentCommands(t *testing.T) {
	const runs = 20

	ns, vm := rtrTNamespace(t)
	for i := range runs {
		ns.VMs.m[10+i] = vmTKVM(t, 10+i, fmt.Sprintf("r%d", i))
	}
	runCmdOK(t, ns, "router rtr gw 10.0.0.254")

	cliTParallel(runs,
		func(i int) { runCmdOK(t, ns, fmt.Sprintf("router rtr dns 10.0.0.%d h", i)) },
		func(i int) { runCmdOK(t, ns, fmt.Sprintf("router r%d gw 10.0.0.1", i)) },
		func(int) { runCmdOK(t, ns, "router rtr") })

	n := 0
	for _, l := range rtrTLines(t, ns.FindRouter(vm)) {
		if strings.HasPrefix(l, "dnsmasq dns ") {
			n++
		}
	}
	if n != runs {
		t.Errorf("rtr has %d DNS records, want %d", n, runs)
	}
	for i := range runs {
		if ns.FindRouter(ns.VMs.m[10+i]) == nil {
			t.Errorf("r%d has no router", i)
		}
	}

	cliTParallel(runs,
		func(i int) { runCmdOK(t, ns, fmt.Sprintf("router r%d gw 10.0.0.2", i)) },
		func(int) { runCmdOK(t, ns, "clear router") })
}

// Bug: a newline in an argument added a line to the config of the guest, which
// also reads the escape \n as a newline.
func TestRouterArgsSingleLine(t *testing.T) {
	ns, r := rtrTFull(t)

	seen := map[string]bool{}
	for _, l := range strings.Split(rtrTAll, "\n") {
		c := minicli.MustCompile("router rtr " + l)
		seen[c.Pattern()] = true

		for k, v := range c.StringArgs {
			if k == "vm" {
				continue
			}

			for add, rule := range map[string]string{
				"\nbird flush": "must be a single line",
				`\nbird flush`: "must not have a backslash",
			} {
				c := minicli.MustCompile("router rtr " + l)
				c.StringArgs[k] = v + add

				want := fmt.Sprintf("%v %v: %q", k, rule, v+add)
				if k == "option" || k == "value" {
					// writeConfig escapes these
					want = "<nil>"
				}
				if got := fmt.Sprint(cliRouter(ns, c, &minicli.Response{})); got != want {
					t.Errorf("%v: %q in %v: got %q, want %q", l, add, k, got, want)
				}
			}
		}
	}

	var missing []string
	for _, v := range routerCLIHandlers[0].PatternItems {
		if p := minicli.PatternItems(v).String(); !seen[p] {
			missing = append(missing, p)
		}
	}
	if d := cmp.Diff([]string{"router <vm>", "router <vm> commit"}, missing); d != "" {
		t.Errorf("commands that rtrTAll does not have (-want +got):\n%s", d)
	}

	n := 0
	for _, l := range rtrTLines(t, r) {
		if l == "bird flush" {
			n++
		}
	}
	if n != 1 {
		t.Errorf("the config has %d lines %q, want 1", n, "bird flush")
	}
}
