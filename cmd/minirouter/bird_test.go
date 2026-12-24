// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"pgregory.net/rapid"

	"github.com/sandia-minimega/minimega/v2/internal/testenv"
)

// configLines returns the lines of a config with no indent, no blank lines,
// and no comments.
func configLines(t testing.TB, name string) []string {
	t.Helper()

	b, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}

	var res []string
	for _, l := range strings.Split(string(b), "\n") {
		l, _, _ = strings.Cut(l, "#")
		if l = strings.Join(strings.Fields(l), " "); l != "" {
			res = append(res, l)
		}
	}

	return res
}

// birdHead is the start of each BIRD config.
const birdHead = `router id %v;
protocol kernel {
scan time 60;
import none;
export all;
}
protocol device {
scan time 60;
}`

// Both configs of a router that has each kind of route.
func TestBirdConfig(t *testing.T) {
	logs := newGuest(t)
	commands(t, `bird static 12.0.0.0/24 10.0.0.7 null
bird static fd00:12::/64 fd00::7 null
bird static 13.0.0.0/24 null null
bird static 14.0.0.0/24 10.0.0.8 out
bird static fd00:14::/64 fd00::8 out
bird ospf 0 1 "cost" "10"
bird ospf 0 lo
bird ospf 0 filter 10.0.0.0/24
bird ospf 0 filter fd00:10::/64
bird ospf 0 filter out
bird bgp b local 10.0.0.1 100
bird bgp b neighbor 20.0.0.1 100
bird bgp b rrclient
bird bgp b filter all
bird bgp b filter out
bird bgp c local 10.0.0.1 100
bird bgp c neighbor 30.0.0.1 300
bird routerid 1.1.1.1`)
	birdConfig()
	wantLog(t, logs, "")

	const ospf = `protocol ospf {
import all;
export filter {
if proto = "static_out" then
accept;
};
area 0 {
networks {
%v;
};
interface "eth1" {
cost 10;
};
interface "lo" {
};
};
}`
	for name, want := range map[string]string{
		BIRD_CONFIG: birdHead + `
protocol static {
check link;
route 12.0.0.0/24 via 10.0.0.7;
}
protocol static 'static_null'{
import all;
route 13.0.0.0/24 reject;
}
protocol static 'static_out'{
import all;
route 14.0.0.0/24 via 10.0.0.8;
}
` + fmt.Sprintf(ospf, "10.0.0.0/24") + `
protocol bgp 'b' {
import all;
local 10.0.0.1 as 100;
neighbor 20.0.0.1 as 100;
rr client;
export filter {
if source = RTS_BGP || proto = "static_out" then
accept;
else reject;
};
}
protocol bgp 'c' {
import all;
local 10.0.0.1 as 100;
neighbor 30.0.0.1 as 300;
}`,
		BIRD6_CONFIG: birdHead + `
protocol static {
check link;
route fd00:12::/64 via fd00::7;
}
protocol static 'static_out'{
import all;
route fd00:14::/64 via fd00::8;
}
` + fmt.Sprintf(ospf, "fd00:10::/64"),
	} {
		want = strings.Replace(want, "%v", "1.1.1.1", 1)
		if d := cmp.Diff(strings.Split(want, "\n"), configLines(t, name)); d != "" {
			t.Errorf("%v (-want +got):\n%s", filepath.Base(name), d)
		}
	}

	// a flush removes all, and the router has its own ID again
	command(t, "bird flush")
	birdConfig()
	for _, name := range []string{BIRD_CONFIG, BIRD6_CONFIG} {
		if d := cmp.Diff(strings.Split(fmt.Sprintf(birdHead, "9.9.9.9"), "\n"), configLines(t, name)); d != "" {
			t.Errorf("%v after the flush (-want +got):\n%s", filepath.Base(name), d)
		}
	}
}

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
		{"IPv6 reject route", "bird static fd00:14::/64 null out\nbird static fd00:15::/64 null null"},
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

// BIRD accepts any mix of routes and prefixes of both IP versions, with names of
// the characters that birdName has.
func TestBirdAcceptsRandom(t *testing.T) {
	testenv.RequireCommands(t, "bird", "bird6")
	newGuest(t)

	name := rapid.StringMatching(`[A-Za-z0-9_.:-]{1,20}`)
	bits := func(t *rapid.T, ipv6 bool) string {
		if ipv6 {
			return fmt.Sprintf("fd00:%x::/64", rapid.IntRange(1, 0xffff).Draw(t, "net"))
		}
		return fmt.Sprintf("%v/24", net.IPv4(10, rapid.Byte().Draw(t, "b"), rapid.Byte().Draw(t, "c"), 0))
	}
	rapid.Check(t, func(t *rapid.T) {
		command(t, "bird flush")
		for range rapid.IntRange(1, 6).Draw(t, "routes") {
			ipv6 := rapid.Bool().Draw(t, "ipv6")
			nh := map[bool]string{false: "192.168.0.1", true: "fd01::1"}[ipv6]
			command(t, fmt.Sprintf("bird static %v %v %v", bits(t, ipv6), nh, name.Draw(t, "route name")))
			area := rapid.IntRange(0, 2).Draw(t, "area")
			command(t, fmt.Sprintf("bird ospf %v %v", area, rapid.IntRange(0, 1).Draw(t, "interface")))
			command(t, fmt.Sprintf("bird ospf %v filter %v", area, bits(t, rapid.Bool().Draw(t, "ipv6 prefix"))))
			command(t, fmt.Sprintf("bird ospf %v filter %v", area, name.Draw(t, "export")))
		}
		// BIRD has names of its own, such as kernel1, and keywords
		bgp := "p-" + name.Draw(t, "bgp process")
		command(t, fmt.Sprintf("bird bgp %v local 10.0.0.1 100", bgp))
		command(t, fmt.Sprintf("bird bgp %v neighbor 20.0.0.1 200", bgp))
		command(t, fmt.Sprintf("bird bgp %v filter %v", bgp, name.Draw(t, "bgp export")))

		checkBird(t)
	})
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
	if len(birdData.Static)+len(birdData.NamedStatic)+len(birdData.Static6)+len(birdData.NamedStatic6)+len(birdData.OSPF) != 0 {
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

// Each commit replaces the two programs, and they get the names of their files.
func TestBirdCommit(t *testing.T) {
	logs := newGuest(t)
	calls := fakePrograms(t, "bird", "bird6")
	want := []string{
		"bird -f -s /bird.sock -P /bird.pid -c " + BIRD_CONFIG,
		"bird6 -f -s /bird6.sock -P /bird6.pid -c " + BIRD6_CONFIG,
	}

	command(t, "bird commit")
	old := []*daemon{birdDaemon, bird6Daemon}
	waitCalls(t, calls, want)
	command(t, "bird static 12.0.0.0/24 10.0.0.7 null")
	command(t, "bird commit")
	waitCalls(t, calls, want)
	for _, d := range old {
		<-d.ended
	}
	if !slices.Contains(configLines(t, BIRD_CONFIG), "route 12.0.0.0/24 via 10.0.0.7;") {
		t.Error("the second commit did not write the route")
	}
	wantLog(t, logs, "")
}

func TestGetRouterID(t *testing.T) {
	if a, b := getRouterID(), getRouterID(); !isIPv4(a) || a == b {
		t.Errorf("router IDs %q and %q, want two IPv4 addresses", a, b)
	}
}
