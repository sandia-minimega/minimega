// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"maps"
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"pgregory.net/rapid"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
)

func TestParseHosts(t *testing.T) {
	for _, tt := range []struct {
		args []string
		want []string // sorted
	}{
		{nil, nil},
		{[]string{"10.0.0.1"}, []string{"10.0.0.1"}},
		{[]string{"10.0.0.8/30"}, []string{"10.0.0.10", "10.0.0.9"}},
		{[]string{"b.example,10.0.0.1", "fd00:0::1", "b.example"}, []string{"10.0.0.1", "b.example", "fd00::1"}},
		// these subnets had no hosts
		{[]string{"10.0.0.8/31"}, []string{"10.0.0.8", "10.0.0.9"}},
		{[]string{"10.0.0.8/32,fd00::1/128"}, []string{"10.0.0.8", "fd00::1"}},
		{[]string{"fd00::/127"}, []string{"fd00::", "fd00::1"}},
	} {
		got, err := parseHosts(tt.args)
		if err != nil {
			t.Errorf("%q: %v", tt.args, err)
		}
		if diff := cmp.Diff(tt.want, slices.Sorted(maps.Keys(got))); diff != "" {
			t.Errorf("%q (-want +got):\n%s", tt.args, diff)
		}
	}

	for _, arg := range []string{"", ",", "10.0.0.1,", "a b", "-a", "a:80", "10.0.0.0/33", "a/b", "é"} {
		if got, err := parseHosts([]string{arg}); err == nil {
			t.Errorf("%q: %v, want an error", arg, got)
		}
	}
}

// The addresses of a large subnet used all memory, and /0 had no end.
func TestParseHostsLargeSubnet(t *testing.T) {
	for _, arg := range []string{"0.0.0.0/0", "10.0.0.0/7", "::/0", "fd00::/64", "fd00::/103"} {
		polltest.Within(t, arg, func() {
			if _, err := parseHosts([]string{arg}); err == nil {
				t.Errorf("%v: no error", arg)
			}
		})
	}
}

// A subnet gives each address that it contains one time, without its first and
// its last address when it has more than 2.
func TestEnumerateCIDR(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		size := rapid.SampledFrom([]int{4, 16}).Draw(t, "size")
		addr, _ := netip.AddrFromSlice(rapid.SliceOfN(rapid.Byte(), size, size).Draw(t, "addr"))
		hostBits := rapid.IntRange(0, 10).Draw(t, "host bits")
		if addr.Is4In6() {
			t.Skip("net.ParseCIDR has no such subnet")
		}
		prefix := netip.PrefixFrom(addr, addr.BitLen()-hostBits)

		got, err := enumerateCIDR(prefix.String())
		if err != nil {
			t.Fatal(err)
		}

		want := 1 << hostBits
		if hostBits > 1 {
			want -= 2
		}
		seen := make(map[string]bool)
		for _, s := range got {
			if ip := netip.MustParseAddr(s); !prefix.Contains(ip) || hostBits > 1 && ip == prefix.Masked().Addr() {
				t.Fatalf("%v gives %v", prefix, ip)
			}
			seen[s] = true
		}
		if len(got) != want || len(seen) != want {
			t.Fatalf("%v gives %v addresses, %v different ones, want %v", prefix, len(got), len(seen), want)
		}
	})
}

// Each target is an address or a name that a client can put before a port.
func FuzzParseHosts(f *testing.F) {
	for _, arg := range []string{"10.0.0.0/30", "a.b,::1", "10.0.0.1/", "0.0.0.0/0", "fe80::1%eth0", "a_b", ",,"} {
		f.Add(arg)
	}

	f.Fuzz(func(t *testing.T, arg string) {
		for _, s := range strings.Split(arg, ",") {
			if _, ipnet, err := net.ParseCIDR(s); err == nil {
				if ones, bits := ipnet.Mask.Size(); bits-ones > 12 && bits-ones <= maxHostBits {
					t.Skip("many addresses")
				}
			}
		}
		got, err := parseHosts([]string{arg})
		if err != nil {
			return
		}
		if len(got) == 0 {
			t.Errorf("%q has no hosts", arg)
		}
		for host := range got {
			h, port, err := net.SplitHostPort(net.JoinHostPort(host, "80"))
			if err != nil || h != host || port != "80" {
				t.Errorf("%q gives the host %q: %v", arg, host, err)
			}
		}
	})
}
