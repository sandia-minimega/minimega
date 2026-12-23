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

	"github.com/sandia-minimega/minimega/v2/internal/ron"
	"pgregory.net/rapid"
)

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
