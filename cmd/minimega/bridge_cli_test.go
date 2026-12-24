package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gopacket/gopacket/pcap"
	"github.com/sandia-minimega/minimega/v2/internal/testenv"
	"github.com/sandia-minimega/minimega/v2/internal/vlans"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	"github.com/vishvananda/netlink"
)

// `tap create ... ip` must report the ip failure to the user even though the
// tap clean-up succeeds.
func TestTapCreateIPFailureIsReported(t *testing.T) {
	testenv.RequirePrivileged(t)

	// creating the bridge starts a packet capture on it, which needs
	// CAP_NET_RAW (unprivileged CI runners do not have it)
	h, err := pcap.OpenLive("lo", 1600, true, time.Second)
	if err != nil {
		t.Fatalf("cannot capture on lo: %v", err)
	}
	h.Close()

	// the tap comes up through netlink (CAP_NET_ADMIN), and the fake ovs-vsctl
	// creates no internal port, so a dummy link takes its place
	tapLink := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "mmtap0"}}
	if err := netlink.LinkAdd(tapLink); err != nil {
		t.Fatalf("cannot add a link: %v", err)
	}
	t.Cleanup(func() { netlink.LinkDel(tapLink) })

	originalVLANs, originalBase := vlans.Default, *f_base
	defer func() { vlans.Default, *f_base = originalVLANs, originalBase }()
	vlans.Default = vlans.NewVLANs()
	*f_base = t.TempDir()

	// fake ovs-vsctl (always works) and ip (fails only for `addr add`)
	bin := t.TempDir()
	for name, body := range map[string]string{
		"ovs-vsctl": "exit 0",
		"ovs-ofctl": "exit 0",
		"ip":        `[ "$1" = addr ] && { echo bad address; exit 1; }; exit 0`,
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))

	// the command leaves the bridge registered; destroy it, with the fake
	// tools still on PATH, so that its snooper goroutine ends
	t.Cleanup(func() {
		if err := bridges.DestroyBridge("lo"); err != nil {
			t.Errorf("destroy the bridge: %v", err)
		}
	})

	ns := &Namespace{Name: "ns", Taps: map[string]bool{}}
	c := &minicli.Command{
		BoolArgs: map[string]bool{"create": true},
		StringArgs: map[string]string{
			"bridge": "lo", "tap": "mmtap0", "vlan": "100", "ip": "999.1.1.1/24",
		},
	}
	resp := &minicli.Response{}

	err = cliTapCreate(ns, c, resp)
	if err == nil || !strings.Contains(err.Error(), "ip error") {
		t.Fatalf("expected ip error, got %v", err)
	}
	if ns.Taps["mmtap0"] {
		t.Error("failed tap recorded in namespace")
	}
	// Bug: the taps file kept the row of the tap that is gone
	if got := netTFile(t, "taps"); got != hostTapInfo() || strings.Contains(got, "mmtap0") {
		t.Errorf("taps file %q, want no row of the failed tap", got)
	}
}

// The bonds of a bridge were in a different order in each call.
func TestBridgeBondsSorted(t *testing.T) {
	testenv.RequirePrivileged(t, "ovs-vsctl")

	originalBase := *f_base
	*f_base = t.TempDir()
	t.Cleanup(func() { *f_base = originalBase })

	const name = "mmbonds_br"
	t.Cleanup(func() {
		if _, ok := bridges.Lookup(name); !ok {
			return
		}
		if err := bridges.DestroyBridge(name); err != nil {
			t.Errorf("destroy %v: %v", name, err)
		}
	})

	br, err := bridges.Get(name)
	if err != nil {
		t.Fatal(err)
	}

	var bonds []string
	for i := range 9 {
		bond := fmt.Sprintf("mega_bond%d", i)
		if err := br.RecoverBond(bond, map[string]int{}); err != nil {
			t.Fatal(err)
		}
		bonds = append(bonds, bond+" ()")
	}
	want := fmt.Sprintf("%v", bonds)

	c := &minicli.Command{StringArgs: map[string]string{"bridge": name}}
	for range 10 {
		resp := &minicli.Response{}
		if err := cliBridge(&Namespace{Name: "ns"}, c, resp); err != nil {
			t.Fatal(err)
		}

		var got string
		for _, row := range resp.Tabular {
			if row[0] == name {
				got = row[5]
			}
		}
		if got != want {
			t.Fatalf("bonds of %v: %v, want %v", name, got, want)
		}
	}
}
