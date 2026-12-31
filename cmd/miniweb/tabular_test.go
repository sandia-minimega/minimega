// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	"github.com/sandia-minimega/minimega/v2/pkg/miniclient"
)

// A row that is shorter than the header ended the request with a panic.
func TestTabular(t *testing.T) {
	header := []string{"id", "name", "type"}
	fakeMinimega(t, func(string) []miniclient.Response {
		return []miniclient.Response{
			{Resp: minicli.Responses{{Host: "h1", Error: "boom"}, {Host: "h2", Header: header, Tabular: [][]string{{"1", "a", "kvm"}}}}, More: true},
			{Resp: minicli.Responses{{Host: "h3", Header: header, Tabular: [][]string{{"2"}}}}},
		}
	})

	for _, tc := range []struct {
		columns []string
		want    []map[string]string
	}{
		{nil, []map[string]string{{"host": "h2", "id": "1", "name": "a", "type": "kvm"}, {"host": "h3", "id": "2"}}},
		{[]string{"host", "type"}, []map[string]string{{"host": "h2", "type": "kvm"}, {"host": "h3"}}},
	} {
		got, err := tabular(&Command{Command: "vm info", Columns: tc.columns})
		if err != nil {
			t.Errorf("columns %q: %v", tc.columns, err)
		}
		if diff := cmp.Diff(tc.want, got); diff != "" {
			t.Errorf("columns %q (-want +got):\n%v", tc.columns, diff)
		}
	}
}

func TestSortVMs(t *testing.T) {
	row := func(host, id, name string) map[string]string {
		return map[string]string{"host": host, "id": id, "name": name}
	}
	vms := []map[string]string{row("b", "1", "x"), row("a", "10", "x"), row("a", "", "z"), row("a", "", "y"), row("a", "9", "x")}

	sortVMs(vms)

	// the ID is a number, and rows with no ID are in the order of their names
	var got []string
	for _, vm := range vms {
		got = append(got, vm["host"]+vm["id"]+vm["name"])
	}
	if diff := cmp.Diff([]string{"a9x", "a10x", "ay", "az", "b1x"}, got); diff != "" {
		t.Errorf("order (-want +got):\n%v", diff)
	}
}
