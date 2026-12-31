// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"slices"
	"strings"
	"testing"
)

const statusReply = "status\r\n" +
	"\r\n" +
	"   Outlet   Outlet                    Outlet     Control\r\n" +
	"   ID       Name                      Status     State\r\n" +
	"\r\n" +
	"   .AA1     TowerA_Outlet1            On         On\r\n" +
	"   .AA2     TowerA_Outlet2            Off        Off\r\n" +
	"   .AA3     TowerA_Outlet3            On         On\r\n" +
	"   .AA4     TowerA_Outlet4\r\n" +
	"   .AA6     TowerA_Outlet6            Off\r\n" +
	"\r\n" +
	"   Command successful\r\n" +
	"\r\n"

func TestParseStatus(t *testing.T) {
	status, missing := parseStatus([]byte(statusReply), map[string]string{
		"n10": ".AA1", "n6": ".AA6", "n2": ".AA2",
		// in reverse: a loop over a small map starts at a random entry, but it keeps the order
		"n5": ".AA5",
		// Bug: a line with no status was a panic.
		"n4": ".AA4",
		"n3": ".AA5",
	})
	if want := []string{"n2: Off", "n6: Off", "n10: On"}; !slices.Equal(status, want) {
		t.Errorf("status = %q, want %q", status, want)
	}
	if want := []string{"n3", "n4", "n5"}; !slices.Equal(missing, want) {
		t.Errorf("missing = %q, want %q", missing, want)
	}
}

// Each node has a status or is missing, and the order of the nodes is by number.
func FuzzParseStatus(f *testing.F) {
	f.Add([]byte(statusReply), ".AA1", ".AA4")
	f.Fuzz(func(t *testing.T, reply []byte, a, b string) {
		status, missing := parseStatus(reply, map[string]string{"n10": a, "n9": b})
		var got []string
		for _, s := range status {
			node, _, _ := strings.Cut(s, ": ")
			got = append(got, node)
		}
		if !slices.IsSortedFunc(missing, func(a, b string) int { return findNum(a) - findNum(b) }) {
			t.Errorf("missing = %q", missing)
		}
		slices.Sort(got)
		if got = append(got, missing...); len(got) != 2 || !slices.Contains(got, "n9") || !slices.Contains(got, "n10") {
			t.Errorf("status = %q, missing = %q, want each node one time", status, missing)
		}
	})
}
