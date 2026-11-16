// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"
	"reflect"
	"testing"
)

// TestIOMCompleteKeepsMeshMatches checks that a local search error, such as a
// dangling symbolic link, does not hide the matches of the other nodes.
func TestIOMCompleteKeepsMeshMatches(t *testing.T) {
	info := func(glob string) ([]string, error) {
		if glob != "foo*" {
			t.Fatalf("info(%q), want info(%q)", glob, "foo*")
		}

		return []string{"foo.txt"}, errors.New("stat foo-link: no such file or directory")
	}

	want := []string{IOM_HELPER_MATCH + "foo.txt"}
	if got := iomComplete(IOM_HELPER_MATCH+"foo", info); !reflect.DeepEqual(got, want) {
		t.Fatalf("iomComplete = %q, want %q", got, want)
	}
}
