// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"pgregory.net/rapid"
)

// fakeSysClassNet builds a /sys/class/net with one directory per interface,
// writing its type file unless the type is "". The type "file" gives a file.
func fakeSysClassNet(t testing.TB, ifaces map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, typ := range ifaces {
		if typ == "file" {
			if err := os.WriteFile(filepath.Join(dir, name), nil, 0o644); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := os.Mkdir(filepath.Join(dir, name), 0o755); err != nil {
			t.Fatal(err)
		}
		if typ == "" {
			continue
		}
		if err := os.WriteFile(filepath.Join(dir, name, "type"), []byte(typ+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestListEths(t *testing.T) {
	tests := []struct {
		name   string
		ifaces map[string]string
		want   []string
	}{
		{
			// issue #1387: a container launched after ip_gre was loaded
			name: "container with GRE fallback devices",
			ifaces: map[string]string{
				"lo": "772", "veth0": "1", "veth1": "1",
				"gre0": "778", "gretap0": "1", "erspan0": "1",
			},
			want: []string{"veth0", "veth1"},
		},
		{
			name: "every kernel fallback tunnel",
			ifaces: map[string]string{
				"lo": "772", "eth0": "1",
				"gre0": "778", "gretap0": "1", "erspan0": "1", "tunl0": "768", "sit0": "776",
				"ip6tnl0": "769", "ip6gre0": "823", "ip_vti0": "768", "ip6_vti0": "769",
			},
			want: []string{"eth0"},
		},
		{
			name: "non-Ethernet device with an unknown name",
			ifaces: map[string]string{
				"eth0": "1", "wg0": "65534", "eth1": "1",
			},
			want: []string{"eth0", "eth1"},
		},
		{
			name: "numeric order, not lexical",
			ifaces: map[string]string{
				"eth0": "1", "eth1": "1", "eth2": "1", "eth10": "1", "eth11": "1",
			},
			want: []string{"eth0", "eth1", "eth2", "eth10", "eth11"},
		},
		{
			name: "predictable names",
			ifaces: map[string]string{
				"ens10": "1", "ens3": "1", "ens4": "1",
			},
			want: []string{"ens3", "ens4", "ens10"},
		},
		{
			name: "unreadable type is kept",
			ifaces: map[string]string{
				"eth0": "", "eth1": "1",
			},
			want: []string{"eth0", "eth1"},
		},
		{
			// Bug: this file, which the bonding module adds, was an interface
			name: "file of the bonding module",
			ifaces: map[string]string{
				"eth0": "1", "bonding_masters": "file",
			},
			want: []string{"eth0"},
		},
		{
			name:   "only loopback",
			ifaces: map[string]string{"lo": "772"},
			want:   nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := listEths(fakeSysClassNet(t, tt.ifaces))
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("listEths() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestListEthsMissingDir(t *testing.T) {
	if _, err := listEths(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Error("listEths() of a missing directory returned no error")
	}
}

func TestFindEth(t *testing.T) {
	old := sysClassNet
	t.Cleanup(func() { sysClassNet = old })
	sysClassNet = fakeSysClassNet(t, map[string]string{
		"lo": "772", "erspan0": "1", "eth0": "1", "eth1": "1", "gre0": "778", "gretap0": "1",
	})

	for idx, want := range []string{"eth0", "eth1"} {
		got, err := findEth(idx)
		if err != nil {
			t.Fatalf("findEth(%d): %v", idx, err)
		}
		if got != want {
			t.Errorf("findEth(%d) = %q, want %q", idx, got, want)
		}
	}

	for _, idx := range []int{2, -1} {
		if got, err := findEth(idx); err == nil {
			t.Errorf("findEth(%d) = %q, want an error", idx, got)
		}
	}
}

func TestFindEthMissingDir(t *testing.T) {
	old := sysClassNet
	t.Cleanup(func() { sysClassNet = old })
	sysClassNet = filepath.Join(t.TempDir(), "missing")

	if got, err := findEth(0); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("findEth(0) = %q, %v, want %v", got, err, os.ErrNotExist)
	}
}

func TestIsIPv4IsIPv6(t *testing.T) {
	tests := []struct {
		s          string
		ipv4, ipv6 bool
	}{
		{"10.0.0.1", true, false},
		{"0.0.0.0", true, false},
		{"::ffff:10.0.0.1", true, false},
		{"fd00::1", false, true},
		{"::", false, true},
		{"10.0.0.1/24", false, false},
		{"fd00::/64", false, false},
		{"not-an-ip", false, false},
		{"", false, false},
	}
	for _, tt := range tests {
		if got := isIPv4(tt.s); got != tt.ipv4 {
			t.Errorf("isIPv4(%q) = %v, want %v", tt.s, got, tt.ipv4)
		}
		if got := isIPv6(tt.s); got != tt.ipv6 {
			t.Errorf("isIPv6(%q) = %v, want %v", tt.s, got, tt.ipv6)
		}
	}
}

func TestEthLess(t *testing.T) {
	tests := []struct {
		a, b string
		want bool
	}{
		{"eth0", "eth1", true},
		{"eth1", "eth0", false},
		{"eth2", "eth10", true},
		{"veth0", "eth1", true},
		// equal suffixes fall back to the name, so the order is total
		{"eth0", "veth0", true},
		{"veth0", "eth0", false},
		// names without a suffix sort last
		{"eth9", "bond", true},
		{"bond", "eth9", false},
		{"br", "bond", false},
		{"eth0", "eth0", false},
	}
	for _, tt := range tests {
		if got := ethLess(tt.a, tt.b); got != tt.want {
			t.Errorf("ethLess(%q, %q) = %v, want %v", tt.a, tt.b, got, tt.want)
		}
	}
}

// The order of any names is strict and total, so an index always names the same
// interface.
func TestEthLessOrder(t *testing.T) {
	name := rapid.StringMatching(`[a-z]{0,2}[0-9]{0,2}(99999999999999999999)?`)

	rapid.Check(t, func(t *rapid.T) {
		a, b, c := name.Draw(t, "a"), name.Draw(t, "b"), name.Draw(t, "c")
		if ethLess(a, b) == ethLess(b, a) && a != b || a == b && ethLess(a, b) {
			t.Errorf("no order for %q and %q", a, b)
		}
		if ethLess(a, b) && ethLess(b, c) && !ethLess(a, c) {
			t.Errorf("%q < %q < %q, but not %q < %q", a, b, c, a, c)
		}
	})
}

func TestEthIndex(t *testing.T) {
	tests := []struct {
		name string
		idx  int
		ok   bool
	}{
		{"eth0", 0, true},
		{"veth12", 12, true},
		{"ip6tnl0", 0, true},
		{"enp0s3", 3, true},
		{"bond", 0, false},
		{"", 0, false},
	}
	for _, tt := range tests {
		idx, ok := ethIndex(tt.name)
		if idx != tt.idx || ok != tt.ok {
			t.Errorf("ethIndex(%q) = %d, %v, want %d, %v", tt.name, idx, ok, tt.idx, tt.ok)
		}
	}
}
