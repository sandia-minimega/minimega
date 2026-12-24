// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package meshage

import (
	"sort"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/sandia-minimega/minimega/v2/internal/polltest"
)

// meshNodes returns a pumped test node for each name.
func meshNodes(t *testing.T, names ...string) []*Node {
	t.Helper()

	var nodes []*Node
	for _, name := range names {
		n := testNode(t, name)
		pump(t, n)
		nodes = append(nodes, n)
	}

	return nodes
}

func sorted(s []string) []string {
	sort.Strings(s)

	return s
}

func TestSetOverTwoHops(t *testing.T) {
	quiet(t)

	a, b, c := testNode(t, "a"), testNode(t, "b"), testNode(t, "c")
	snooped := make(chan *Message, 16)
	b.Snoop = func(m *Message) { snooped <- m }
	for _, n := range []*Node{a, b, c} {
		pump(t, n)
	}
	connect(t, a, b)
	connect(t, b, c)
	settleMesh(t, a, b, c)

	got, err := a.Set([]string{"c"}, "hello")
	if err != nil {
		t.Fatalf("Set() error = %v", err)
	}
	if diff := cmp.Diff([]string{"c"}, got); diff != "" {
		t.Errorf("Set() (-want +got):\n%s", diff)
	}

	want := &Message{Source: "a", Instance: a.instance, CurrentRoute: []string{"a", "b", "c"}, Command: MESSAGE, Body: "hello"}
	if diff := cmp.Diff(want, recv(t, c.receive), cmpopts.EquateEmpty()); diff != "" {
		t.Errorf("message at c (-want +got):\n%s", diff)
	}
	if m := recv(t, snooped); m == nil || m.Source != "a" {
		t.Errorf("Snoop of b got %v, want the message from a", m)
	}
}

func TestSetToSeveralNodes(t *testing.T) {
	quiet(t)

	nodes := meshNodes(t, "a", "b", "c")
	a, b, c := nodes[0], nodes[1], nodes[2]
	connect(t, a, b)
	connect(t, b, c)
	settleMesh(t, nodes...)

	got, err := a.Set([]string{"b", "c"}, "x")
	if err != nil {
		t.Fatalf("Set() error = %v", err)
	}
	if diff := cmp.Diff([]string{"b", "c"}, sorted(got)); diff != "" {
		t.Errorf("Set() (-want +got):\n%s", diff)
	}

	for _, n := range []*Node{b, c} {
		if m := recv(t, n.receive); m == nil || m.Body != "x" {
			t.Errorf("%v got %v, want body x", n.name, m)
		}
	}
}

func TestBroadcastReachesEveryNode(t *testing.T) {
	quiet(t)

	nodes := meshNodes(t, "a", "b", "c")
	a, b, c := nodes[0], nodes[1], nodes[2]
	connect(t, a, b)
	connect(t, b, c)
	settleMesh(t, nodes...)

	got, err := a.Broadcast("all")
	if err != nil {
		t.Fatalf("Broadcast() error = %v", err)
	}
	if diff := cmp.Diff([]string{"b", "c"}, sorted(got)); diff != "" {
		t.Errorf("Broadcast() (-want +got):\n%s", diff)
	}

	mb := recv(t, b.receive)
	if mb == nil {
		t.Fatal("b got no message")
	}
	if diff := cmp.Diff([]string{"a", "b"}, mb.CurrentRoute); diff != "" {
		t.Errorf("route at b (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff([]string{"c"}, mb.Recipients); diff != "" {
		t.Errorf("recipients at b (-want +got):\n%s", diff)
	}

	mc := recv(t, c.receive)
	if mc == nil {
		t.Fatal("c got no message")
	}
	if diff := cmp.Diff([]string{"a", "b", "c"}, mc.CurrentRoute); diff != "" {
		t.Errorf("route at c (-want +got):\n%s", diff)
	}
}

func TestMeshForms(t *testing.T) {
	quiet(t)

	nodes := meshNodes(t, "a", "b", "c", "d")
	a, b, c, d := nodes[0], nodes[1], nodes[2], nodes[3]
	connect(t, a, b)
	connect(t, a, c)
	connect(t, b, d)
	connect(t, c, d)
	settleMesh(t, nodes...)

	diamond := mesh{"a": {"b", "c"}, "b": {"a", "d"}, "c": {"a", "d"}, "d": {"b", "c"}}
	for _, n := range nodes {
		if diff := cmp.Diff(diamond, sortedMesh(n.Mesh())); diff != "" {
			t.Errorf("Mesh() of %v (-want +got):\n%s", n.name, diff)
		}
	}

	if _, err := a.Set([]string{"d"}, "x"); err != nil {
		t.Fatalf("Set() error = %v", err)
	}
	m := recv(t, d.receive)
	if m == nil {
		t.Fatal("d got no message")
	}
	if len(m.CurrentRoute) != 3 || (m.CurrentRoute[1] != "b" && m.CurrentRoute[1] != "c") {
		t.Errorf("route = %v, want a, b or c, d", m.CurrentRoute)
	}
}

func TestRouteChangesAfterHangup(t *testing.T) {
	quiet(t)

	nodes := meshNodes(t, "a", "b", "c")
	a, b, c := nodes[0], nodes[1], nodes[2]
	connect(t, a, b)
	connect(t, b, c)
	connect(t, a, c)
	settleMesh(t, nodes...)

	if _, err := a.Set([]string{"c"}, "direct"); err != nil {
		t.Fatalf("Set() error = %v", err)
	}
	if m := recv(t, c.receive); m == nil || !cmp.Equal([]string{"a", "c"}, m.CurrentRoute) {
		t.Fatalf("first message at c = %v, want route a, c", m)
	}

	if err := a.Hangup("c"); err != nil {
		t.Fatalf("Hangup() error = %v", err)
	}
	polltest.Until(t, "a and c to drop each other", func() bool {
		return !a.hasClient("c") && !c.hasClient("a")
	})
	settleMesh(t, nodes...)

	if _, err := a.Set([]string{"c"}, "around"); err != nil {
		t.Fatalf("Set() error = %v", err)
	}
	m := recv(t, c.receive)
	if m == nil {
		t.Fatal("c got no second message")
	}
	if diff := cmp.Diff([]string{"a", "b", "c"}, m.CurrentRoute); diff != "" {
		t.Errorf("second route (-want +got):\n%s", diff)
	}
}

func TestLostPeerLeavesMesh(t *testing.T) {
	quiet(t)

	nodes := meshNodes(t, "a", "b")
	a, b := nodes[0], nodes[1]
	connect(t, a, b)
	settleMesh(t, nodes...)

	if err := b.Hangup("a"); err != nil {
		t.Fatalf("Hangup() error = %v", err)
	}
	polltest.Until(t, "a to drop b", func() bool { return !a.hasClient("b") })
	forceMSA(a)
	polltest.Until(t, "a to have no broadcast recipient", func() bool {
		return len(a.BroadcastRecipients()) == 0
	})

	got, err := a.Set([]string{"b"}, "x")
	if err != nil || got == nil || len(got) != 0 {
		t.Errorf("Set([b]) = %#v, %v; want an empty slice and nil", got, err)
	}
	if diff := cmp.Diff(map[string][]string{"a": nil}, a.Mesh()); diff != "" {
		t.Errorf("Mesh() (-want +got):\n%s", diff)
	}
}
