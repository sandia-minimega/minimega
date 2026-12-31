// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gopacket/gopacket/pcap"

	"github.com/sandia-minimega/minimega/v2/internal/bridge"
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
}

// fakeHostTool logs its invocation and fails when it matches $FAKE_TOOLS_FAIL.
const fakeHostTool = `#!/bin/sh
cmd="${0##*/} $*"
echo "$cmd" >> "$FAKE_TOOLS_LOG"
if [ -n "$FAKE_TOOLS_FAIL" ]; then
	case "$cmd" in *"$FAKE_TOOLS_FAIL"*) echo "fake failure: $cmd"; exit 1 ;; esac
fi
`

// fakeHostTaps replaces ip, dhclient, and Open vSwitch with stand-ins, points
// minimega at unprivileged bridges, and returns the stand-ins' call log.
func fakeHostTaps(t *testing.T) func() string {
	t.Helper()

	dir := t.TempDir()
	for _, name := range []string{"ip", "dhclient", "ovs-vsctl", "ovs-ofctl"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(fakeHostTool), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	log := filepath.Join(dir, "calls")
	t.Setenv("PATH", dir)
	t.Setenv("FAKE_TOOLS_LOG", log)
	t.Setenv("FAKE_TOOLS_FAIL", "")
	t.Cleanup(bridge.SetUpInterface(ipUpInterface))

	var (
		originalBridges = bridges
		originalVLANs   = vlans.Default
		originalBase    = *f_base
	)

	t.Cleanup(func() {
		bridges = originalBridges
		vlans.Default = originalVLANs
		*f_base = originalBase
	})

	bridges = bridge.NewBridges(DefaultBridge, "mmtest_tap%v", "mmtest_bond%v")
	bridges.NoSnoop = true
	vlans.Default = vlans.NewVLANs()
	*f_base = t.TempDir()

	return func() string {
		t.Helper()

		data, err := os.ReadFile(log)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return string(data)
	}
}

// ipUpInterface activates an interface with the ip command, which the tests
// replace with a stand-in, instead of netlink.
func ipUpInterface(name string, promisc bool) error {
	args := []string{"link", "set", name, "up"}
	if promisc {
		args = append(args, "promisc", "on")
	}

	if out, err := exec.Command("ip", args...).CombinedOutput(); err != nil {
		return fmt.Errorf("up interface failed: %v: %s", err, out)
	}

	return nil
}

func testTapNamespace() *Namespace {
	return &Namespace{
		Name:    "test",
		Taps:    make(map[string]bool),
		Mirrors: make(map[string]bool),
	}
}

// tapCreate runs "tap create" on VLAN 10 with the given extra arguments.
func tapCreate(ns *Namespace, stringArgs map[string]string, boolArgs map[string]bool) (string, error) {
	c := &minicli.Command{
		StringArgs: map[string]string{"vlan": "10"},
		BoolArgs:   map[string]bool{"create": true},
	}
	for k, v := range stringArgs {
		c.StringArgs[k] = v
	}
	for k, v := range boolArgs {
		c.BoolArgs[k] = v
	}

	resp := &minicli.Response{}
	err := cliTap(ns, c, resp)

	return resp.Response, err
}

// tapsFile returns the taps listed in the state file used for recovery.
func tapsFile(t *testing.T) string {
	t.Helper()

	data, err := os.ReadFile(filepath.Join(*f_base, "taps"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(data)
}

func TestTapCreate(t *testing.T) {
	tests := []struct {
		name       string
		stringArgs map[string]string
		boolArgs   map[string]bool
		wantTap    string
		wantCall   string
	}{
		{name: "plain", wantTap: "mmtest_tap0"},
		{
			name:       "named",
			stringArgs: map[string]string{"tap": "mmtest_named"},
			wantTap:    "mmtest_named",
		},
		{
			name:       "ip",
			stringArgs: map[string]string{"ip": "10.0.0.1/24"},
			wantTap:    "mmtest_tap0",
			wantCall:   "ip addr add dev mmtest_tap0 10.0.0.1/24",
		},
		{
			name:     "dhcp",
			boolArgs: map[string]bool{"dhcp": true},
			wantTap:  "mmtest_tap0",
			wantCall: "dhclient mmtest_tap0",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls := fakeHostTaps(t)
			ns := testTapNamespace()

			tap, err := tapCreate(ns, tt.stringArgs, tt.boolArgs)
			if err != nil {
				t.Fatal(err)
			}
			if tap != tt.wantTap {
				t.Errorf("got tap %q, want %q", tap, tt.wantTap)
			}
			if !ns.Taps[tap] {
				t.Errorf("tap %v not recorded in the namespace", tap)
			}
			if !strings.Contains(calls(), tt.wantCall+"\n") {
				t.Errorf("missing call %q in:\n%s", tt.wantCall, calls())
			}
			if !strings.Contains(tapsFile(t), tap) {
				t.Errorf("tap %v missing from the taps file:\n%s", tap, tapsFile(t))
			}

			resp := &minicli.Response{}
			if err := cliTap(ns, &minicli.Command{}, resp); err != nil {
				t.Fatal(err)
			}
			if len(resp.Tabular) != 1 || resp.Tabular[0][0] != DefaultBridge || resp.Tabular[0][1] != tap {
				t.Errorf("got tap list %v, want only %v on %v", resp.Tabular, tap, DefaultBridge)
			}
		})
	}
}

// A tap whose address cannot be configured used to be deleted while the
// command reported success (sandia-minimega/minimega#1270).
func TestTapCreateConfigFailure(t *testing.T) {
	tests := []struct {
		name       string
		stringArgs map[string]string
		boolArgs   map[string]bool
		fail       string
		wantErr    string
	}{
		{
			name:       "ip",
			stringArgs: map[string]string{"ip": "10.0.0.1/24"},
			fail:       "ip addr add",
			wantErr:    "ip error",
		},
		{
			name:     "dhcp",
			boolArgs: map[string]bool{"dhcp": true},
			fail:     "dhclient",
			wantErr:  "dhcp error",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls := fakeHostTaps(t)
			ns := testTapNamespace()
			t.Setenv("FAKE_TOOLS_FAIL", tt.fail)

			tap, err := tapCreate(ns, tt.stringArgs, tt.boolArgs)
			if err == nil {
				t.Fatalf("tap create reported success with tap %q", tap)
			}
			for _, want := range []string{tt.wantErr, "fake failure"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not contain %q", err, want)
				}
			}

			if len(ns.Taps) != 0 {
				t.Errorf("failed tap recorded in the namespace: %v", ns.Taps)
			}
			if taps := bridges.HostTaps(); len(taps) != 0 {
				t.Errorf("got host taps %+v, want none", taps)
			}
			if got := tapsFile(t); got != "" {
				t.Errorf("failed tap left in the taps file:\n%s", got)
			}

			t.Setenv("FAKE_TOOLS_FAIL", "")
			if err := bridges.ReapTaps(); err != nil {
				t.Fatal(err)
			}
			if want := "del-port " + DefaultBridge + " mmtest_tap0\n"; !strings.Contains(calls(), want) {
				t.Errorf("missing call %q in:\n%s", want, calls())
			}
		})
	}
}

func TestTapCreateRejectsReservedNames(t *testing.T) {
	fakeHostTaps(t)
	ns := testTapNamespace()

	if _, err := tapCreate(ns, map[string]string{"tap": Wildcard}, nil); err == nil {
		t.Error("reserved tap name accepted")
	}
	if _, err := tapCreate(ns, map[string]string{"bridge": Wildcard}, nil); err == nil {
		t.Error("reserved bridge name accepted")
	}
	if taps := bridges.HostTaps(); len(taps) != 0 {
		t.Errorf("got host taps %+v, want none", taps)
	}
}

func TestTapDelete(t *testing.T) {
	fakeHostTaps(t)
	ns, other := testTapNamespace(), testTapNamespace()
	other.Name = "other"
	kept, err := tapCreate(other, nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	var taps []string
	for i := 0; i < 3; i++ {
		tap, err := tapCreate(ns, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		taps = append(taps, tap)
	}

	if err := hostTapDelete(other, taps[0]); err == nil {
		t.Error("deleted a tap that belongs to another namespace")
	}
	if err := hostTapDelete(ns, "mmtest_missing"); err == nil {
		t.Error("deleted a tap that does not exist")
	}

	c := &minicli.Command{
		StringArgs: map[string]string{"tap": taps[0]},
		BoolArgs:   map[string]bool{"delete": true},
	}
	if err := cliTap(ns, c, &minicli.Response{}); err != nil {
		t.Fatal(err)
	}
	if ns.Taps[taps[0]] || len(ns.Taps) != 2 {
		t.Errorf("got namespace taps %v after deleting %v", ns.Taps, taps[0])
	}
	if got := tapsFile(t); strings.Contains(got, taps[0]) || !strings.Contains(got, taps[1]) {
		t.Errorf("unexpected taps file after deleting %v:\n%s", taps[0], got)
	}

	// deleting all taps keeps the taps of the other namespaces
	if err := hostTapDelete(ns, Wildcard); err != nil {
		t.Fatal(err)
	}
	if len(ns.Taps) != 0 {
		t.Errorf("got namespace taps %v after deleting all", ns.Taps)
	}
	if left := bridges.HostTaps(); len(left) != 1 || left[0].Name != kept || !other.Taps[kept] {
		t.Errorf("got host taps %+v after deleting all, want %v of the other namespace", left, kept)
	}

	// deleting the last tap also has to empty the file used for recovery
	if err := hostTapDelete(other, Wildcard); err != nil {
		t.Fatal(err)
	}
	if left := bridges.HostTaps(); len(left) != 0 {
		t.Errorf("got host taps %+v after deleting all", left)
	}
	if got := tapsFile(t); got != "" {
		t.Errorf("taps file not emptied after deleting all:\n%s", got)
	}
}

// Destroying a bridge takes its taps and mirrors with it, which must not stop
// a namespace from cleaning up afterwards.
func TestTapDeleteAfterBridgeDestroy(t *testing.T) {
	fakeHostTaps(t)
	ns := testTapNamespace()

	tap, err := tapCreate(ns, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	kept, err := tapCreate(ns, map[string]string{"bridge": "mmtest_bridge2"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	ns.Mirrors[tap] = true

	if err := bridges.DestroyBridge(DefaultBridge); err != nil {
		t.Fatal(err)
	}

	if err := mirrorDelete(ns, Wildcard); err != nil {
		t.Errorf("clearing mirrors: %v", err)
	}
	if len(ns.Mirrors) != 0 {
		t.Errorf("got namespace mirrors %v, want none", ns.Mirrors)
	}

	if err := hostTapDelete(ns, Wildcard); err != nil {
		t.Errorf("deleting taps: %v", err)
	}
	if len(ns.Taps) != 0 {
		t.Errorf("got namespace taps %v, want none", ns.Taps)
	}
	if _, err := bridges.FindTap(kept); err == nil {
		t.Errorf("tap %v on the surviving bridge was not deleted", kept)
	}
}

// Removing the output tap of a mirror also removes the mirror. After an error
// the mirror stays on its bridge, and clearing the mirrors tries again.
func TestMirrorDeleteAfterTapRemove(t *testing.T) {
	tests := []struct {
		name    string
		fail    string
		wantErr bool
	}{
		{name: "deleted"},
		{name: "delete fails", fail: "remove bridge " + DefaultBridge + " mirrors", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls := fakeHostTaps(t)
			ns := testTapNamespace()

			tap, err := tapCreate(ns, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			br, err := getBridge(DefaultBridge)
			if err != nil {
				t.Fatal(err)
			}
			if err := br.CreateMirror("", tap, ns.Name); err != nil {
				t.Fatal(err)
			}
			ns.Mirrors[tap] = true

			t.Setenv("FAKE_TOOLS_FAIL", tt.fail)
			if err := br.RemoveTap(tap); err != nil {
				t.Fatal(err)
			}
			err = mirrorDelete(ns, Wildcard)

			if want := "get mirror mirror-" + tap + " "; !strings.Contains(calls(), want) {
				t.Errorf("missing call %q in:\n%s", want, calls())
			}
			_, onBridge := bridges.FindMirror(tap)

			if tt.wantErr {
				if err == nil {
					t.Error("clearing mirrors reported success")
				}
				if !ns.Mirrors[tap] {
					t.Errorf("mirror %v dropped from the namespace after a failed delete", tap)
				}
				if !onBridge {
					t.Errorf("mirror %v dropped from the bridge after a failed delete", tap)
				}
				return
			}

			if err != nil {
				t.Errorf("clearing mirrors: %v", err)
			}
			if len(ns.Mirrors) != 0 {
				t.Errorf("got namespace mirrors %v, want none", ns.Mirrors)
			}
			if onBridge {
				t.Errorf("mirror %v left on the bridge", tap)
			}
		})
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
