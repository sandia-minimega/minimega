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
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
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
		writeState("vlans", vlanInfo)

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

// netTLines returns the sorted lines of s. The rows of a state file have no order.
func netTLines(s string) []string {
	lines := strings.Split(s, "\n")
	slices.Sort(lines)
	return lines
}

// Bug: two commands wrote a state file at the same time, so that it missed the
// newest row or mixed two texts.
func TestStateFilesInParallel(t *testing.T) {
	setupClearVLANsBlacklist(t)
	ns := &Namespace{Name: "ns"}

	for i := range 100 {
		cliTParallel(8, func(n int) {
			// with a source, the command does not tell the mesh
			c := &minicli.Command{Source: ns.Name, StringArgs: map[string]string{
				"alias": fmt.Sprintf("lan%d", 8*i+n), "vlan": fmt.Sprint(8*i + n),
			}}
			if err := cliVLANsAdd(ns, c, &minicli.Response{}); err != nil {
				t.Error(err)
			}
		})

		if diff := cmp.Diff(netTLines(vlanInfo()), netTLines(netTFile(t, "vlans"))); diff != "" {
			t.Fatalf("vlans file after round %d (-want +got):\n%s", i, diff)
		}
	}
}

func TestVLANRangeCommand(t *testing.T) {
	def, ns := &Namespace{Name: DefaultNamespace}, &Namespace{Name: "ns"}
	setupClearVLANsBlacklist(t, def, ns)

	for _, tc := range []struct {
		ns        *Namespace
		args, err string
		want      [][]string // the rows after the command
	}{
		{def, "", "", [][]string{{"101", "4096", "101"}}},
		{ns, "", "", [][]string{}},
		{ns, " 200 210", "", [][]string{{"200", "210", "200"}}},
		{def, " 300 400", "", [][]string{{"300", "400", "300"}}},
		{ns, " x 210", "expected integer values for min/max", [][]string{{"200", "210", "200"}}},
		{ns, " 200 x", "expected integer values for min/max", [][]string{{"200", "210", "200"}}},
		// Bug: the error had the wrong direction
		{ns, " 130 120", "expected min < max", [][]string{{"200", "210", "200"}}},
		{ns, " 130 130", "expected min < max", [][]string{{"200", "210", "200"}}},
	} {
		if got := runCmd(t, tc.ns, "vlans range"+tc.args)[0].Error; got != tc.err {
			t.Errorf("vlans range%v in %v: error %q, want %q", tc.args, tc.ns, got, tc.err)
		}
		if diff := cmp.Diff(tc.want, runCmdOK(t, tc.ns, "vlans range")[0].Tabular); diff != "" {
			t.Errorf("ranges of %v after vlans range%v (-want +got):\n%s", tc.ns, tc.args, diff)
		}
	}
}

// Bug: "clear vlans all" dropped the range of -vlanrange and left the vlans file.
func TestClearVLANsAll(t *testing.T) {
	def, ns := &Namespace{Name: DefaultNamespace}, &Namespace{Name: "ns"}
	setupClearVLANsBlacklist(t, def, ns)
	if err := vlans.SetStartRange(500, 510); err != nil {
		t.Fatal(err)
	}
	if err := vlans.AddAlias(ns.Name, "lan", 101); err != nil {
		t.Fatal(err)
	}
	writeState("vlans", vlanInfo)
	runCmdOK(t, ns, "vlans blacklist 102")
	runCmdOK(t, ns, "vlans range 200 210")
	runCmdOK(t, def, "vlans range 300 310")

	runCmdOK(t, ns, "clear vlans all")
	if diff := cmp.Diff(map[string]vlans.Range{"": {Min: 500, Max: 510, Next: 500}}, vlans.GetRanges()); diff != "" {
		t.Errorf("ranges (-want +got):\n%s", diff)
	}
	if aliases, black := netTAliases(), vlans.GetBlacklist(); len(aliases) != 0 || len(black) != 0 {
		t.Errorf("aliases %v and blacklist %v, want none", aliases, black)
	}
	if got := netTFile(t, "vlans"); got != "" {
		t.Errorf("vlans file %q, want no alias", got)
	}
}

// Bug: "clear vlans all" replaced the VLAN table with no lock.
func TestClearVLANsAllRace(t *testing.T) {
	setupClearVLANsBlacklist(t)
	ns := &Namespace{Name: "ns"}
	c := minicli.MustCompile("clear vlans all")

	nsTRace(
		func(int) {
			if err := cliClearVLANs(ns, c, &minicli.Response{}); err != nil {
				t.Error(err)
			}
		},
		func(int) { vlans.GetBlacklist() },
	)
}

// Bug: "clear vlans" in the default namespace kept its range.
func TestClearVLANsDefaultRange(t *testing.T) {
	def, ns := &Namespace{Name: DefaultNamespace}, &Namespace{Name: "ns"}
	setupClearVLANsBlacklist(t, def, ns)
	runCmdOK(t, def, "vlans range 300 310")

	for _, tc := range []struct {
		ns   *Namespace
		cmd  string
		want []string
	}{
		{def, "clear vlans x", []string{"300", "310", "300"}},
		{ns, "clear vlans", []string{"300", "310", "300"}},
		{def, "clear vlans", []string{"101", "4096", "101"}},
	} {
		runCmdOK(t, tc.ns, tc.cmd)
		if diff := cmp.Diff([][]string{tc.want}, runCmdOK(t, def, "vlans range")[0].Tabular); diff != "" {
			t.Errorf("default range after %q in %v (-want +got):\n%s", tc.cmd, tc.ns, diff)
		}
	}
}
