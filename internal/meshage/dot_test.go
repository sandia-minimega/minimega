// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package meshage

import (
	"sort"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

func TestDotEmpty(t *testing.T) {
	n := testNode(t, "a")

	want := "graph \"a\" {\nsize=\"8,11\";\noverlap=false;\nLegend [shape=box, shape=plaintext, label=\"total=0\"];\n}"
	if got := n.Dot(); got != want {
		t.Errorf("Dot() = %q, want %q", got, want)
	}
}

// Bug: the names had no quotes, and graphviz refuses a name such as compute-1.
func TestDotListsEachEdgeOnce(t *testing.T) {
	n := testNode(t, "a-1")
	n.effectiveNetwork = mesh{"a-1": {"b.lan", "c"}, "b.lan": {"a-1", "c"}, "c": {"a-1", "b.lan"}}

	lines := strings.Split(n.Dot(), "\n")

	header := []string{
		`graph "a-1" {`,
		"size=\"8,11\";",
		"overlap=false;",
		"Legend [shape=box, shape=plaintext, label=\"total=3\"];",
	}
	if len(lines) < len(header)+1 {
		t.Fatalf("Dot() has %v lines: %q", len(lines), lines)
	}
	if diff := cmp.Diff(header, lines[:len(header)]); diff != "" {
		t.Errorf("header (-want +got):\n%s", diff)
	}
	if last := lines[len(lines)-1]; last != "}" {
		t.Errorf("last line = %q, want }", last)
	}

	var nodes, edges []string
	empty := 0
	for _, line := range lines[len(header) : len(lines)-1] {
		switch {
		case line == "":
			empty++
		case strings.Contains(line, " -- "):
			ends := strings.Split(line, " -- ")
			sort.Strings(ends)
			edges = append(edges, strings.Join(ends, " -- "))
		default:
			nodes = append(nodes, line)
		}
	}
	sort.Strings(nodes)
	sort.Strings(edges)

	wantNodes := []string{
		`"a-1" [style=filled, color=red];`,
		`"b.lan" [style=filled, color=green];`,
		`"c" [style=filled, color=green];`,
	}
	if diff := cmp.Diff(wantNodes, nodes); diff != "" {
		t.Errorf("node lines (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff([]string{`"a-1" -- "b.lan"`, `"a-1" -- "c"`, `"b.lan" -- "c"`}, edges); diff != "" {
		t.Errorf("edges (-want +got):\n%s", diff)
	}
	if empty != 3 {
		t.Errorf("%v empty lines, want 3", empty)
	}
}
