// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"pgregory.net/rapid"

	"github.com/sandia-minimega/minimega/v2/internal/testenv"
)

// checkBird fails when BIRD refuses a config of the router.
func checkBird(t rapid.TB) {
	t.Helper()

	birdConfig()
	for _, args := range [][]string{{"bird", "-p", "-c", BIRD_CONFIG}, {"bird6", "-p", "-c", BIRD6_CONFIG}} {
		if out, err := exec.Command(args[0], args[1:]...).CombinedOutput(); err != nil {
			t.Errorf("%v: %v: %s", args[0], err, out)
		}
	}
}

// BIRD accepts the config of each kind of route.
func TestBirdAccepts(t *testing.T) {
	testenv.RequireCommands(t, "bird", "bird6")

	for _, tc := range []struct{ name, lines string }{
		// Bug: BIRD refused its config when a route name or a BGP process had a "-"
		{"route name with a dash", "bird static 14.0.0.0/24 10.0.0.8 a-b\nbird static fd00:14::/64 fd00::8 a-b"},
		{"route name that is a number", "bird static 14.0.0.0/24 10.0.0.8 100"},
		{"longest route name", "bird static 14.0.0.0/24 10.0.0.8 " + strings.Repeat("x", 57)},
		{"BGP process with a dash", "bird bgp a-b local 10.0.0.1 100\nbird bgp a-b neighbor 20.0.0.1 200"},
		// Bug: bird6 refused its config when an OSPF area had an IPv4 prefix
		{"IPv4 prefix", "bird ospf 0 0\nbird ospf 0 filter 10.0.0.0/24"},
		{"IPv6 prefix", "bird ospf 0 0\nbird ospf 0 filter fd00:10::/64"},
		{"BGP filters", `bird static 14.0.0.0/24 null a-b
bird bgp b local 10.0.0.1 100
bird bgp b neighbor 20.0.0.1 100
bird bgp b rrclient
bird bgp b filter all
bird bgp b filter a-b`},
		{"OSPF export", "bird static fd00:14::/64 fd00::8 a-b\nbird ospf 0 0 \"cost\" \"10\"\nbird ospf 0 filter a-b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := newGuest(t)
			commands(t, tc.lines)
			checkBird(t)
			wantLog(t, logs, "")
		})
	}
}

func TestBirdCommandErrors(t *testing.T) {
	logs := newGuest(t)

	for _, tc := range []struct{ line, log string }{
		// Bug: a route with a next hop that is not an address was dropped with no error
		{"bird static 12.0.0.0/24 eth0 null", "static route 12.0.0.0/24: the next hop eth0 is not an IP address"},
		{"bird static 12.0.0.0/24 10.0.0.1/24 out", "static route 12.0.0.0/24: the next hop 10.0.0.1/24 is not an IP address"},
		// Bug: BIRD refused its whole config for one of these routes
		{"bird static 12.0.0.0/24 fd00::1 null", "static route 12.0.0.0/24: the next hop fd00::1 has the other IP version"},
		{"bird static 12.0.0.0/24 fd00::1 out", "static route 12.0.0.0/24: the next hop fd00::1 has the other IP version"},
		{"bird static 12.0.0.0/24 ::ffff:10.0.0.1 out", "static route 12.0.0.0/24: the next hop ::ffff:10.0.0.1 has the other IP version"},
		{"bird static fd00:12::/64 10.0.0.1 null", "static route fd00:12::/64: the next hop 10.0.0.1 has the other IP version"},
		{"bird static fd00:12::/64 10.0.0.1 out", "static route fd00:12::/64: the next hop 10.0.0.1 has the other IP version"},
		{"bird static 12.0.0.0/24 10.0.0.1 a/b", "static route 12.0.0.0/24: BIRD does not accept the name a/b"},
		{"bird static fd00:12::/64 fd00::1 a@b", "static route fd00:12::/64: BIRD does not accept the name a@b"},
		{"bird static fd00:12::/64 fd00::1 " + strings.Repeat("x", 58), "BIRD does not accept the name xxx"},
		{"bird ospf 0 7", "no such network"},
		{"bird ospf 0 eth0", `parsing "eth0": invalid syntax`},
		{"bird bgp b local 10.0.0.1 AS1", `parsing "AS1": invalid syntax`},
	} {
		command(t, tc.line)
		wantLog(t, logs, tc.log)
	}
	if len(birdData.Static)+len(birdData.NamedStatic)+len(birdData.Static6)+len(birdData.OSPF) != 0 {
		t.Errorf("a command that failed changed the routes: %+v", birdData)
	}

	BIRD6_CONFIG = filepath.Join(t.TempDir(), "gone", "bird6.conf")
	birdConfig()
	wantLog(t, logs, "bird6.conf: no such file or directory")
	BIRD_CONFIG = BIRD6_CONFIG
	birdConfig()
	wantLog(t, logs, "bird6.conf: no such file or directory")
	BIRD_CONFIG = "/dev/full"
	birdConfig()
	wantLog(t, logs, "write /dev/full: no space left on device")
	BIRD_CONFIG, BIRD6_CONFIG = filepath.Join(t.TempDir(), "bird.conf"), "/dev/full"
	birdConfig()
	wantLog(t, logs, "write /dev/full: no space left on device")
}
