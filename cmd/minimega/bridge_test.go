// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sandia-minimega/minimega/v2/internal/bridge"
	"github.com/sandia-minimega/minimega/v2/internal/vlans"
)

func TestHostTapRecoveryKeepsNamespace(t *testing.T) {
	original := vlans.Default
	defer func() { vlans.Default = original }()

	vlans.Default = vlans.NewVLANs()
	if err := vlans.AddAlias("", "other//lan", 101); err != nil {
		t.Fatal(err)
	}

	info := formatHostTaps([]bridge.Tap{
		{Bridge: "mega_bridge", Name: "mega_tap1", VLAN: 101, Namespace: "owner"},
	})

	lines := strings.Split(strings.TrimSpace(info), "\n")
	if len(lines) != 2 {
		t.Fatalf("got %q, want a header and one tap", info)
	}

	tests := []struct {
		line string
		want hostTapRecord
	}{
		{lines[1], hostTapRecord{"mega_bridge", "mega_tap1", "other//lan", "owner"}},
		{"mega_bridge mega_tap2 other//lan", hostTapRecord{"mega_bridge", "mega_tap2", "other//lan", "other"}},
		{"mega_bridge mega_tap3 lan", hostTapRecord{"mega_bridge", "mega_tap3", "lan", ""}},
	}

	for _, tc := range tests {
		got, err := parseHostTap(tc.line)
		if err != nil {
			t.Errorf("parseHostTap(%q): %v", tc.line, err)
		} else if got != tc.want {
			t.Errorf("parseHostTap(%q) = %+v, want %+v", tc.line, got, tc.want)
		}
	}

	if _, err := parseHostTap("mega_bridge mega_tap1"); err == nil {
		t.Error("parseHostTap accepted a line with two columns")
	}
}

// A host tap on an alias with a space ended minimega at the next recovery.
func TestHostTapRecoveryAliasWithSpaces(t *testing.T) {
	original := vlans.Default
	defer func() { vlans.Default = original }()

	vlans.Default = vlans.NewVLANs()
	aliases := []string{"my alias", "a  b", "x (102)", `say "hi"`, "it's", "#1", "tab\tbed", "a\u00a0b", "plain"}

	var taps []bridge.Tap
	var want []hostTapRecord
	for i, alias := range aliases {
		if err := vlans.AddAlias("ns", alias, 101+i); err != nil {
			t.Fatal(err)
		}
		// a tap with no namespace takes the namespace of its alias
		for j, owner := range []string{"owner", ""} {
			name := fmt.Sprintf("tap%d-%d", i, j)
			taps = append(taps, bridge.Tap{Bridge: "mega_bridge", Name: name, VLAN: 101 + i, Namespace: owner})
			want = append(want, hostTapRecord{"mega_bridge", name, "ns//" + alias, cmp.Or(owner, "ns")})
		}
	}
	// a VLAN with no alias
	taps = append(taps, bridge.Tap{Bridge: "mega_bridge", Name: "tap", VLAN: 300, Namespace: "owner"})
	want = append(want, hostTapRecord{"mega_bridge", "tap", "300", "owner"})

	lines := strings.Split(strings.TrimSuffix(formatHostTaps(taps), "\n"), "\n")[1:]
	if len(lines) != len(taps) {
		t.Fatalf("got %d lines, want %d: %q", len(lines), len(taps), lines)
	}
	for i, line := range lines {
		got, err := parseHostTap(line)
		if err != nil || got != want[i] {
			t.Errorf("parseHostTap(%q) = %+v, %v, want %+v", line, got, err, want[i])
		}
		if taps[i].VLAN == 300 {
			continue
		}
		if vlan, err := vlans.GetVLAN("", got.alias); err != nil || vlan != taps[i].VLAN {
			t.Errorf("VLAN of %q = %v, %v, want %v", got.alias, vlan, err, taps[i].VLAN)
		}
	}

	// an older version wrote quotes in an alias as they are
	for _, alias := range []string{"ns//it's", `ns//a"b"c`, `ns//"a`, `ns//a\b`, "ns//#1"} {
		want := hostTapRecord{"mega_bridge", "tap", alias, "owner"}
		if got, err := parseHostTap("mega_bridge tap  " + alias + " owner"); err != nil || got != want {
			t.Errorf("alias %q of an older version: %+v, %v, want %+v", alias, got, err, want)
		}
	}
}

// TestMirrorDeleteAllContinues checks that deleting all the mirrors of a
// namespace tries each mirror after an error.
func TestMirrorDeleteAllContinues(t *testing.T) {
	fakeHostTaps(t)
	ns := testTapNamespace()

	br, err := getBridge(DefaultBridge)
	if err != nil {
		t.Fatal(err)
	}

	var taps []string
	for range 2 {
		tap, err := tapCreate(ns, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := br.CreateMirror("", tap, ns.Name); err != nil {
			t.Fatal(err)
		}
		ns.Mirrors[tap] = true
		taps = append(taps, tap)
	}

	// the delete of each mirror fails
	t.Setenv("FAKE_TOOLS_FAIL", "remove bridge "+DefaultBridge+" mirrors")

	err = mirrorDelete(ns, Wildcard)
	for _, tap := range taps {
		if err == nil || !strings.Contains(err.Error(), tap) {
			t.Errorf("mirrorDelete(all) = %v, want an error for %v", err, tap)
		}
	}
}

// TestHostTapDeleteAllContinues checks that deleting all the host taps of a
// namespace tries each tap after an error and rewrites the taps file.
func TestHostTapDeleteAllContinues(t *testing.T) {
	fakeHostTaps(t)
	ns := testTapNamespace()

	br, err := getBridge(DefaultBridge)
	if err != nil {
		t.Fatal(err)
	}

	var taps []string
	for range 2 {
		tap, err := tapCreate(ns, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := br.CreateMirror("", tap, ns.Name); err != nil {
			t.Fatal(err)
		}
		taps = append(taps, tap)
	}

	stale := "Bridge Tap VLAN Namespace\nmega_bridge mm_test_gone1 lan owner\n"
	if err := os.WriteFile(filepath.Join(*f_base, "taps"), []byte(stale), 0o600); err != nil {
		t.Fatal(err)
	}

	// the mirror of each tap blocks its delete
	t.Setenv("FAKE_TOOLS_FAIL", "remove bridge "+DefaultBridge+" mirrors")

	err = hostTapDelete(ns, Wildcard)
	for _, tap := range taps {
		if err == nil || !strings.Contains(err.Error(), tap) {
			t.Errorf("hostTapDelete(all) = %v, want an error for %v", err, tap)
		}
	}

	if got := tapsFile(t); got != hostTapInfo() {
		t.Errorf("taps file = %q, want %q", got, hostTapInfo())
	}
}

// TestCleanKeep checks that the clean-up at start keeps the tap mirrors only
// with -recover, which takes them back.
func TestCleanKeep(t *testing.T) {
	if got := cleanKeep(false); len(got) != 0 {
		t.Errorf("cleanKeep(false) = %v, want nothing", got)
	}
	if got := cleanKeep(true); !slices.Equal(got, []string{bridge.MirrorKindTap}) {
		t.Errorf("cleanKeep(true) = %v, want %v", got, bridge.MirrorKindTap)
	}
}

// TestAdoptMirrors checks that a recovered tap mirror is a mirror of its
// namespace, so that mirror delete removes it.
func TestAdoptMirrors(t *testing.T) {
	nss := map[string]*Namespace{"exp": {Name: "exp", Mirrors: map[string]bool{}}}
	get := func(name string) *Namespace {
		if nss[name] == nil {
			nss[name] = &Namespace{Name: name, Mirrors: map[string]bool{}}
		}
		return nss[name]
	}

	adoptMirrors([]bridge.MirrorInfo{
		{Bridge: "mega_bridge", Mirror: "mirror-mega_tap2", Output: "mega_tap2", Namespace: "exp", Kind: bridge.MirrorKindTap},
		{Bridge: "mega_bridge", Mirror: "mirror-mega_tap3", Output: "mega_tap3", Namespace: "other", Kind: bridge.MirrorKindTap},
	}, get)

	if !nss["exp"].Mirrors["mega_tap2"] || !nss["other"].Mirrors["mega_tap3"] || len(nss["exp"].Mirrors) != 1 {
		t.Errorf("namespace mirrors: exp %v, other %v", nss["exp"].Mirrors, nss["other"].Mirrors)
	}
}
