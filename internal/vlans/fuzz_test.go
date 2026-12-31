// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package vlans

import (
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

// FuzzParseVLAN does what lookupVLAN does with the text of a user, then gives the printed alias to
// AddAlias. It does not write or split a line of the vlans file, as the recovery does.
func FuzzParseVLAN(f *testing.F) {
	for _, s := range []string{
		"lan", "foo//lan", "101", "foo//101", "-1", "4096", "4095", "0", "+7",
		"///", "a///b", "99999999999999999999", "",
	} {
		f.Add("minimega", s)
	}

	f.Fuzz(func(t *testing.T, namespace, s string) {
		v := NewVLANs()

		vlan, err := v.ParseVLAN(namespace, s)
		if err == nil {
			if vlan < 0 || vlan > 4095 {
				t.Fatalf("ParseVLAN(%q, %q) = %v, want 0 to 4095", namespace, s, vlan)
			}
			if diff := cmp.Diff([]int{vlan}, v.GetBlacklist()); diff != "" {
				t.Fatalf("GetBlacklist() after ParseVLAN(%q, %q) mismatch (-want +got):\n%s", namespace, s, diff)
			}
			return
		}
		if err != ErrUnallocated {
			return
		}

		want, created, err := v.Allocate(namespace, s)
		if err != nil || !created {
			t.Fatalf("Allocate(%q, %q) = %v, %v, %v, want a new VLAN", namespace, s, want, created, err)
		}
		if got, err := v.ParseVLAN(namespace, s); err != nil || got != want {
			t.Fatalf("ParseVLAN(%q, %q) after Allocate = %v, %v, want %v, nil", namespace, s, got, err, want)
		}

		// the text <namespace>//<alias> is ambiguous for such a namespace
		if ns := ParseAlias(namespace, s).Namespace; strings.Contains(ns, "//") || strings.HasSuffix(ns, "/") {
			return
		}

		rows := v.Tabular("")
		if len(rows) != 1 {
			t.Fatalf("Tabular(%q) = %q, want one row", "", rows)
		}

		recovered := NewVLANs()
		if err := recovered.AddAlias("", rows[0][0], want); err != nil {
			t.Fatalf("AddAlias(%q, %q, %v) = %v, want nil", "", rows[0][0], want, err)
		}
		if got, err := recovered.GetVLAN(namespace, s); err != nil || got != want {
			t.Fatalf("GetVLAN(%q, %q) after recovery = %v, %v, want %v, nil", namespace, s, got, err, want)
		}
	})
}
