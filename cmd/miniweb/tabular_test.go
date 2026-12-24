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
		got := runTabular(&Command{Command: "vm info", Columns: tc.columns})
		if diff := cmp.Diff(tc.want, got); diff != "" {
			t.Errorf("columns %q (-want +got):\n%v", tc.columns, diff)
		}
	}
}
