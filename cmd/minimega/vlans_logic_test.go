// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"pgregory.net/rapid"

	"github.com/sandia-minimega/minimega/v2/internal/vlans"
)

// netTAliases returns the sorted rows of the VLAN table, with the namespaces.
func netTAliases() [][]string {
	rows := vlans.Tabular("")
	slices.SortFunc(rows, slices.Compare[[]string])
	return rows
}

// Bug: an alias with a line break, a tab, or a space at its end came back wrong
// from the vlans file.
func TestVLANsFileRoundTrip(t *testing.T) {
	setupClearVLANsBlacklist(t)

	check := func(t rapid.TB, namespace string, aliases []string) {
		vlans.Default = vlans.NewVLANs()
		for _, alias := range aliases {
			if _, _, err := vlans.Allocate(namespace, alias); err != nil {
				t.Fatal(err)
			}
		}
		want := netTAliases()
		mustWrite(filepath.Join(*f_base, "vlans"), vlanInfo())

		vlans.Default = vlans.NewVLANs()
		if err := recoverVLANs(); err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff(want, netTAliases(), cmpopts.EquateEmpty()); diff != "" {
			t.Errorf("recovered aliases (-want +got):\n%s", diff)
		}
	}

	for _, alias := range []string{"a\nb", "t\tb", "a ", "it's", "a\r", "a\vb", "a\fb", `"a`, ""} {
		t.Run(alias, func(t *testing.T) { check(t, "ns", []string{alias, "plain"}) })
	}
	t.Run("any", func(t *testing.T) {
		rapid.Check(t, func(t *rapid.T) {
			check(t, rapid.SampledFrom([]string{"ns", "my ns", `"ns`}).Draw(t, "namespace"), rapid.SliceOf(rapid.String()).Draw(t, "aliases"))
		})
	})

	// an older version wrote each alias as it is
	t.Run("older version", func(t *testing.T) {
		vlans.Default = vlans.NewVLANs()
		cliTWrite(t, *f_base, "vlans", "Alias     VLAN\nns//a b   101\nns//it's  102\nns//\"q\"  103\n\"n//x     104\n")
		if err := recoverVLANs(); err != nil {
			t.Fatal(err)
		}
		want := [][]string{{`"n//x`, "104"}, {`ns//"q"`, "103"}, {"ns//a b", "101"}, {"ns//it's", "102"}}
		if diff := cmp.Diff(want, netTAliases()); diff != "" {
			t.Errorf("recovered aliases (-want +got):\n%s", diff)
		}
	})
}
