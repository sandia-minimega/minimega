// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"testing"

	"github.com/google/go-cmp/cmp"
)

// A script with a namespace name that is not valid ended the daemon, or left a
// namespace with that name.
func TestReadInvalidNamespace(t *testing.T) {
	cliTFresh(t)
	ns := cliTNamespace(t, "read-invalid-ns")
	nameErr := "|" + validNameErr.Error()

	for _, tc := range []struct {
		name string
		want []string
	}{
		{"a b", []string{nameErr, nameErr}},
		{"a/b", []string{nameErr, nameErr}},
		{"a\u00a0b", []string{nameErr, "|f.mm:2 unexpected escaped character: u"}},
	} {
		got := cliTFlat(cliTRead(t, ns, "namespace \""+tc.name+"\"\necho one\n"))
		if diff := cmp.Diff(tc.want, got); diff != "" {
			t.Errorf("name %q: responses (-want +got):\n%s", tc.name, diff)
		}

		for _, n := range allNamespaces() {
			if n.Name == tc.name {
				t.Errorf("read created the namespace %q", tc.name)
			}
		}
	}
}
