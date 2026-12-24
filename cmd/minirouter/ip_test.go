// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"testing"

	"github.com/google/go-cmp/cmp"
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
