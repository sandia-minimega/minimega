// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"pgregory.net/rapid"

	"github.com/sandia-minimega/minimega/v2/internal/vlans"
)

var diskTNICs = map[string]bool{"e1000": true, "virtio-net-pci": true}

// A saved configuration has quotes only on a network that needs them, and a
// configuration of an older version, with no quotes, reads as before.
func TestNetConfigsSavedForm(t *testing.T) {
	vmcTNamespace(t)
	cliTMesh(t)

	old := vlans.Default
	t.Cleanup(func() { vlans.Default = old })
	vlans.Default = vlans.NewVLANs()

	const qemu = "vm config qemu no-such-qemu\n"

	for _, tc := range []struct {
		line    string
		aliases []string
		same    bool // the writer gives the same line
	}{
		{"vm config networks lan br0,wan,00:11:22:33:44:55", []string{"lan", "wan"}, true},
		{`vm config networks "my lan" lan "br0,a  b,qinq"`, []string{"my lan", "lan", "a  b"}, true},
		{`vm config networks "say \"hi\"" "it's"`, []string{`say "hi"`, "it's"}, true},
		{`vm config networks it's a"b"c d\e #1`, []string{"it's", `a"b"c`, `d\e`, "#1"}, false},
		{`vm config networks "a lan`, []string{`"a`, "lan"}, false},
		{"vm config networks", nil, false},
	} {
		// the reader does not allocate a VLAN
		for _, alias := range tc.aliases {
			if _, err := lookupVLAN("vmc-test", alias); err != nil {
				t.Fatal(err)
			}
		}
		c := vmcTRead(t, []byte(qemu+tc.line+"\n"))

		var got []string
		for _, n := range c.Networks {
			got = append(got, n.Alias)
		}
		if d := cmp.Diff(tc.aliases, got); d != "" {
			t.Errorf("%s: aliases (-want +got):\n%s", tc.line, d)
		}

		var b strings.Builder
		if err := c.Networks.WriteConfig(&b); err != nil {
			t.Fatal(err)
		}
		if tc.same && b.String() != tc.line+"\n" {
			t.Errorf("written = %q, want %q", b.String(), tc.line+"\n")
		}
	}
}

func TestNetConfigForms(t *testing.T) {
	for _, bridge := range []string{DefaultBridge, "br0"} {
		for _, mac := range []string{"", "de:ad:be:ef:ca:fe"} {
			for _, driver := range []string{DefaultKVMDriver, "virtio-net-pci"} {
				for _, qinq := range []bool{false, true} {
					want := NetConfig{Alias: "foo", Bridge: bridge, MAC: mac, Driver: driver, QinQ: qinq}
					spec := want.String()

					got, err := ParseNetConfig(spec, diskTNICs)
					if err != nil {
						t.Errorf("%q: %v", spec, err)
						continue
					}
					if d := cmp.Diff(want, *got); d != "" {
						t.Errorf("%q (-want +got):\n%s", spec, d)
					}
				}
			}
		}
	}

	full := NetConfig{Alias: "foo", Bridge: "br0", MAC: "de:ad:be:ef:ca:fe", Driver: "virtio-net-pci", QinQ: true}
	if got, want := full.String(), "br0,foo,de:ad:be:ef:ca:fe,virtio-net-pci,qinq"; got != want {
		t.Errorf("String() = %q, want %q", got, want)
	}

	short := NetConfig{Alias: "foo", Bridge: DefaultBridge, Driver: DefaultKVMDriver}
	if got, want := short.String(), "foo"; got != want {
		t.Errorf("String() = %q, want %q", got, want)
	}

	upper, err := ParseNetConfig("foo,DE:AD:BE:EF:CA:FE", diskTNICs)
	if err != nil {
		t.Fatal(err)
	}
	if want := "de:ad:be:ef:ca:fe"; upper.MAC != want {
		t.Errorf("MAC = %q, want %q", upper.MAC, want)
	}
}

func TestBondConfigForms(t *testing.T) {
	check := func(want BondConfig) {
		t.Helper()

		spec := want.String()
		got, err := ParseBondConfig(spec)
		if err != nil {
			t.Errorf("%q: %v", spec, err)
			return
		}
		if d := cmp.Diff(want, *got, cmpopts.IgnoreUnexported(BondConfig{})); d != "" {
			t.Errorf("%q (-want +got):\n%s", spec, d)
		}
	}

	for _, interfaces := range [][]int{{0}, {3, 1}, {0, 1, 2}} {
		for _, mode := range bondModes {
			for _, lacp := range lacpModes {
				if mode == "balance-tcp" && lacp == "off" {
					continue // not a valid pair
				}
				for _, fallback := range []bool{false, true} {
					for _, qinq := range []bool{false, true} {
						for _, name := range []string{"", "b0"} {
							check(BondConfig{Name: name, Mode: mode, LACP: lacp, Fallback: fallback, QinQ: qinq, Interfaces: interfaces})
						}
					}
				}
			}
		}
	}

	full := BondConfig{Name: "b0", Mode: "balance-tcp", LACP: "passive", QinQ: true, Interfaces: []int{3, 1}}
	if got, want := full.String(), "3,1,balance-tcp,passive,no-lacp-fallback,qinq,b0"; got != want {
		t.Errorf("String() = %q, want %q", got, want)
	}

	// the text has the default LACP mode only for a name that looks like one
	for name, want := range map[string]string{
		"":     "0,1,active-backup",
		"b0":   "0,1,active-backup,b0",
		"qinq": "0,1,active-backup,qinq,qinq",
		"OFF":  "0,1,active-backup,active,OFF",
	} {
		short := BondConfig{Name: name, Mode: "active-backup", LACP: defaultLACP, Fallback: true, QinQ: name == "qinq", Interfaces: []int{0, 1}}
		if got := short.String(); got != want {
			t.Errorf("String() = %q, want %q", got, want)
		}
	}

	for _, tc := range []struct{ spec, want string }{
		{"0,1", "malformed bondspec"},
		{"0,1,foo", "malformed bondspec"},
		{"a,1,active-backup", "invalid interface index a"},
		{"active-backup,active,qinq", "malformed bondspec"},
		{"0,0,active-backup", "interface index 0 appears twice in bondspec"},
		{"1,0,01,active-backup", "interface index 1 appears twice in bondspec"},
		{"0,1,balance-tcp,off", "LACP mode must be set to active or passive for balance-tcp bond mode"},
		{"0,1,Balance-TCP,OFF,qinq,b0", "LACP mode must be set to active or passive for balance-tcp bond mode"},
		{"0,1,active-backup,no-lacp-fallback", "no-lacp-fallback must follow the LACP mode in bondspec"},
		{"0,1,active-backup,No-LACP-Fallback,qinq", "no-lacp-fallback must follow the LACP mode in bondspec"},
		{"0,1,active-backup,active,qinq,no-lacp-fallback", "no-lacp-fallback must follow the LACP mode in bondspec"},
	} {
		t.Run(tc.spec, func(t *testing.T) {
			_, err := ParseBondConfig(tc.spec)
			wantErr(t, err, tc.want)
		})
	}
}

// Bug: the saved form of a bond lost a name such as off or mega_bond_wan, and a
// name such as off changed the LACP mode.
func TestBondConfigsSavedForm(t *testing.T) {
	nets := make(NetConfigs, 4)
	for i := range nets {
		nets[i] = NetConfig{Alias: "lan", VLAN: 100, Bridge: "br"}
	}

	options := slices.Concat(bondModes, lacpModes, []string{"", "OFF", "Active", "qinq", "QinQ", "no-lacp-fallback", "off,b0",
		"mega_bond", "mega_bond_wan", "mega_bond3", "mega_bond3a", "0", "b0"})
	name := rapid.OneOf(rapid.SampledFrom(options), rapid.StringMatching(`[a-zA-Z0-9_.:= "'#-]{0,15}`))

	rapid.Check(t, func(rt *rapid.T) {
		var bonds, want BondConfigs
		for i := range rapid.IntRange(1, 3).Draw(rt, "bonds") {
			b := BondConfig{
				Name:       name.Draw(rt, fmt.Sprint("name", i)),
				Mode:       rapid.SampledFrom(bondModes).Draw(rt, fmt.Sprint("mode", i)),
				LACP:       rapid.SampledFrom(lacpModes).Draw(rt, fmt.Sprint("lacp", i)),
				Fallback:   rapid.Bool().Draw(rt, fmt.Sprint("fallback", i)),
				QinQ:       rapid.Bool().Draw(rt, fmt.Sprint("qinq", i)),
				Interfaces: rapid.SliceOfNDistinct(rapid.IntRange(0, len(nets)-1), 1, len(nets), rapid.ID).Draw(rt, fmt.Sprint("ifaces", i)),
				Bridge:     "br",
				VLAN:       100,
			}
			// minimega refuses these bonds
			if checkBondName(b.Name) != nil || b.Mode == "balance-tcp" && b.LACP == "off" {
				continue
			}
			bonds = append(bonds, b)

			// a new launch generates the name again
			if b.Name == "mega_bond3" {
				b.Name = ""
			}
			want = append(want, b)
		}

		var text strings.Builder
		if err := bonds.WriteConfig(&text); err != nil {
			rt.Fatal(err)
		}
		got := BaseConfig{Networks: nets}
		if err := got.ReadFieldConfig(strings.NewReader(text.String()), "bonds", "", nil); err != nil {
			rt.Fatalf("%q: %v", text.String(), err)
		}
		if d := cmp.Diff(want, got.Bonds, cmpopts.IgnoreUnexported(BondConfig{}), cmpopts.IgnoreFields(BondConfig{}, "Raw"), cmpopts.EquateEmpty()); d != "" {
			rt.Fatalf("%q (-want +got):\n%s", text.String(), d)
		}
	})
}

func FuzzParseNetConfig(f *testing.F) {
	for _, s := range []string{
		"foo",
		"",
		",",
		"br,foo,00:11:22:33:44:55,virtio-net-pci,qinq",
		"foo,AA-BB-CC-DD-EE-FF,e1000,QinQ",
		"x,e1000,e1000",
		"br,qinq,e1000",
	} {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, s string) {
		c, err := ParseNetConfig(s, diskTNICs)
		if err != nil {
			return
		}
		if c.Bridge == "" || c.Driver == "" || c.MAC != "" && !isMAC(c.MAC) {
			t.Fatalf("%q: %#v", s, c)
		}

		// String is ambiguous for an alias that looks like another field
		if isMAC(c.Alias) || diskTNICs[c.Alias] || strings.EqualFold(c.Alias, "qinq") {
			return
		}

		again, err := ParseNetConfig(c.String(), diskTNICs)
		if err != nil {
			t.Fatalf("%q -> %q: %v", s, c, err)
		}
		if d := cmp.Diff(c, again); d != "" {
			t.Fatalf("%q -> %q (-first +second):\n%s", s, c, d)
		}
	})
}

func FuzzParseBondConfig(f *testing.F) {
	for _, s := range []string{
		"0,1,active-backup",
		"1,balance-slb,off,no-lacp-fallback,qinq,b0",
		"0,1,active-backup,",
		"active-backup,active,qinq",
		"0,1,balance-tcp,OFF,off",
		"0,1,active-backup,active,OFF",
		"0,1,balance-tcp,mega_bond_wan",
		"1,active-backup,no-lacp-fallback",
		"-1,0,active-backup",
	} {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, s string) {
		c, err := ParseBondConfig(s)
		if err != nil {
			return
		}
		if !slices.Contains(bondModes, c.Mode) || !slices.Contains(lacpModes, c.LACP) {
			t.Fatalf("%q: %#v", s, c)
		}
		if slices.ContainsFunc(c.Interfaces, func(i int) bool { return i < 0 }) {
			t.Fatalf("%q has a negative interface index: %v", s, c.Interfaces)
		}

		if len(c.Interfaces) == 0 {
			t.Fatalf("%q has no interfaces", s)
		}

		// String has no generated name
		if isGeneratedBond(c.Name) {
			return
		}

		again, err := ParseBondConfig(c.String())
		if err != nil {
			t.Fatalf("%q -> %q: %v", s, c, err)
		}
		if d := cmp.Diff(c, again, cmpopts.IgnoreUnexported(BondConfig{})); d != "" {
			t.Fatalf("%q -> %q (-first +second):\n%s", s, c, d)
		}
	})
}
