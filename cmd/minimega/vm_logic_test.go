// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/internal/vlans"
)

// vmTVLANs gives the test its own VLAN table.
func vmTVLANs(t *testing.T) {
	t.Helper()

	old := vlans.Default
	vlans.Default = vlans.NewVLANs()
	t.Cleanup(func() { vlans.Default = old })
}

// Bug: a saved configuration with a disconnected interface did not load, or it
// loaded with the old VLAN of a container.
func TestSavedDisconnectedNetwork(t *testing.T) {
	cliTMesh(t)
	vmcTNamespace(t)
	vmTVLANs(t)

	const mac = "00:00:00:00:00:0a"
	for _, tc := range []struct {
		name string
		net  NetConfig
	}{
		{"nothing else", NetConfig{Driver: DefaultKVMDriver}},
		{"MAC", NetConfig{Driver: DefaultKVMDriver, MAC: mac}},
		{"MAC and QinQ", NetConfig{Driver: DefaultKVMDriver, MAC: mac, QinQ: true}},
		{"old alias", NetConfig{Driver: DefaultKVMDriver, MAC: mac, Alias: "old"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := NewVMConfig()
			c.QemuPath = vmcTFakeQEMU(t)
			tc.net.VLAN = DisconnectedVLAN
			c.Networks = NetConfigs{tc.net, {Alias: "100", VLAN: 100, Bridge: DefaultBridge, Driver: DefaultKVMDriver, MAC: mac}}

			want := slices.Clone(c.Networks)
			want[0].Alias = ""

			got := NewVMConfig()
			written := vmcTWrite(t, c)
			if err := got.ReadConfig(strings.NewReader(string(written)), "vmc-test"); err != nil {
				t.Fatalf("%v\nread from:\n%s", err, written)
			}
			if d := cmp.Diff(want, got.Networks, vmcTIgnoreRaw); d != "" {
				t.Errorf("networks (-want +got):\n%s", d)
			}
		})
	}
}

// Bug: "vm net connect" to a VLAN with no alias saved the alias BLACKLISTED,
// which is a different VLAN when it is read.
func TestVLANAlias(t *testing.T) {
	cliTMesh(t)
	vmcTNamespace(t)
	vmTVLANs(t)

	for alias, vlan := range map[string]int{"vmc-test//lan1": 101, "other//lan1": 102} {
		if err := vlans.Default.AddAlias("", alias, vlan); err != nil {
			t.Fatal(err)
		}
	}

	for _, tc := range []struct{ in, want string }{
		{"lan1", "lan1"}, {"other//lan1", "other//lan1"}, {"101", "lan1"}, {"103", "103"}, {"new", "new"}, {vlans.BlacklistedVLAN, vlans.BlacklistedVLAN},
	} {
		vlan, err := lookupVLAN("vmc-test", tc.in)
		if err != nil {
			t.Fatal(err)
		}
		alias := vlanAlias("vmc-test", vlan)
		if alias != tc.want {
			t.Errorf("alias of VLAN %q (%v) = %q, want %q", tc.in, vlan, alias, tc.want)
		}
		if got, err := lookupVLAN("vmc-test", alias); got != vlan || err != nil {
			t.Errorf("%q reads as VLAN %v, error %v, want %v", alias, got, err, vlan)
		}
	}
}
