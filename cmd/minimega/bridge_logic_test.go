// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/internal/vlans"
)

// Bug: recoverHostTaps left the taps file open on each call.
func TestRecoverTapsClosesFile(t *testing.T) {
	setupClearVLANsBlacklist(t)
	path := cliTWrite(t, *f_base, "taps", "Bridge Tap VLAN Namespace\n")

	for range 5 {
		if err := recoverHostTaps(); err != nil {
			t.Fatal(err)
		}
	}

	fds, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}

	open := 0
	for _, fd := range fds {
		if dst, err := os.Readlink(filepath.Join("/proc/self/fd", fd.Name())); err == nil && dst == path {
			open++
		}
	}
	if open != 0 {
		t.Errorf("%d descriptors of %v are open, want 0", open, path)
	}
}

// netTHostTaps returns the VLAN of each host tap by "<bridge> <tap>".
func netTHostTaps() map[string]int {
	res := map[string]int{}
	for _, tap := range bridges.HostTaps() {
		res[tap.Bridge+" "+tap.Name] = tap.VLAN
	}
	return res
}

// Bug: the first bad row of the taps file ended the recovery and the daemon.
func TestRecoverTapsRows(t *testing.T) {
	nsTRegistry(t)
	o := vmTNewOVS(t)
	logged := cliTLog(t)
	for alias, vlan := range map[string]int{"lan": 101, "200": 301} {
		if err := vlans.AddAlias("ns", alias, vlan); err != nil {
			t.Fatal(err)
		}
	}

	// Bug: a VLAN with no alias, such as 300, did not resolve.
	cliTWrite(t, *f_base, "taps", "Bridge Tap VLAN Namespace\n"+
		"lo two\n"+
		"nobr nett0 ns//gone ns\n"+
		"other nett1 ns//lan ns\n"+
		"lo nett2 ns//lan ns\n"+
		"lo nett3 300 ns\n"+
		"lo nett4 ns//200 ns\n")
	o.calls(t)
	o.fail(t, "add-br other")
	if err := recoverHostTaps(); err != nil {
		t.Errorf("recoverHostTaps() = %v, want nil", err)
	}

	for _, want := range []string{
		`skipping row "lo two" of the taps file: expected three or four columns in taps file: got 2`,
		`skipping row "nobr nett0 ns//gone ns" of the taps file: unable to get VLAN ID for alias ns//gone on host tap nett0: unallocated`,
		`skipping row "other nett1 ns//lan ns" of the taps file: unable to get bridge other for host tap nett1: `,
	} {
		if n := logged(want); n != 1 {
			t.Errorf("%d messages with %q, want 1", n, want)
		}
	}
	if diff := cmp.Diff(map[string]int{"lo nett2": 101, "lo nett3": 300, "lo nett4": 301}, netTHostTaps()); diff != "" {
		t.Errorf("host taps (-want +got):\n%s", diff)
	}
	if got := o.calls(t); strings.Contains(got, "add-br nobr") {
		t.Errorf("a row with an unknown VLAN made its bridge: %q", got)
	}
}

func TestRecoverTapsErrors(t *testing.T) {
	setupClearVLANsBlacklist(t)
	path := cliTWrite(t, *f_base, "taps", "Bridge Tap VLAN Namespace\n"+strings.Repeat("x", 70000))
	wantErr(t, recoverHostTaps(), "unable to process taps file: bufio.Scanner: token too long")

	*f_base = path
	wantErr(t, recoverHostTaps(), "unable to open taps file: ")
}
