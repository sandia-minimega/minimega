// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package meshtest

import (
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/internal/meshage"
)

type body struct {
	Text   string
	Data   []byte
	hidden int
}

// pointerBody is a type that the tests send only as a pointer.
type pointerBody struct {
	Text string
}

// received returns the messages in the queue of a node.
func received(n *Node) []*meshage.Message {
	var ret []*meshage.Message
	for {
		select {
		case m := <-n.Receive():
			ret = append(ret, m)
		default:
			return ret
		}
	}
}

func sources(n *Node) []string {
	ret := []string{}
	for _, m := range received(n) {
		ret = append(ret, m.Source)
	}
	return ret
}

func TestSet(t *testing.T) {
	tests := []struct {
		name    string
		to      []string
		sent    []string
		wantErr bool
	}{
		{"one node", []string{"b"}, []string{"b"}, false},
		{"two nodes", []string{"c", "b"}, []string{"c", "b"}, false},
		{"self is skipped", []string{"a", "b"}, []string{"b"}, false},
		{"unknown is skipped", []string{"x", "c"}, []string{"c"}, false},
		{"only unknown", []string{"x"}, []string{}, false},
		{"no recipient", nil, []string{}, false},
		{"only self", []string{"a"}, nil, true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			mesh := New()
			nodes := map[string]*Node{}
			for _, name := range []string{"a", "b", "c"} {
				nodes[name] = mesh.Join(name, nil)
			}

			sent, err := nodes["a"].Set(test.to, body{Text: "x"})
			if (err != nil) != test.wantErr {
				t.Fatalf("got error %v, want an error: %v", err, test.wantErr)
			}
			if diff := cmp.Diff(test.sent, sent); diff != "" {
				t.Errorf("recipients (-want +got):\n%s", diff)
			}
			for name, node := range nodes {
				want := []string{}
				if slices.Contains(test.sent, name) {
					want = []string{"a"}
				}
				if diff := cmp.Diff(want, sources(node)); diff != "" {
					t.Errorf("messages of %s (-want +got):\n%s", name, diff)
				}
			}
		})
	}
}

// TestSetLikeMeshage compares the errors and the recipients of Set with those
// of a real node with no peers.
func TestSetLikeMeshage(t *testing.T) {
	real := &meshage.Node{}
	fake := New().Join("", nil)

	for _, to := range [][]string{{""}, {"x"}, {"", "x"}, nil} {
		wantSent, wantErr := real.Set(to, body{})
		sent, err := fake.Set(to, body{})

		if (err == nil) != (wantErr == nil) || (err != nil && err.Error() != wantErr.Error()) {
			t.Errorf("Set(%q): got error %v, a real node gives %v", to, err, wantErr)
		}
		if diff := cmp.Diff(wantSent, sent); diff != "" {
			t.Errorf("Set(%q): recipients (-real +got):\n%s", to, diff)
		}
	}
}

func TestSetCopiesTheBody(t *testing.T) {
	mesh := New()
	a, b := mesh.Join("a", nil), mesh.Join("b", nil)

	data := []byte("before")
	if _, err := a.Set([]string{"b"}, body{Text: "x", Data: data, hidden: 7}); err != nil {
		t.Fatal(err)
	}
	copy(data, "AFTER!")

	msgs := received(b)
	if len(msgs) != 1 {
		t.Fatalf("got %d messages, want 1", len(msgs))
	}
	want := body{Text: "x", Data: []byte("before")}
	if diff := cmp.Diff(want, msgs[0].Body, cmp.AllowUnexported(body{})); diff != "" {
		t.Errorf("body (-want +got):\n%s", diff)
	}

	// the packages register the value type and send a pointer
	if _, err := a.Set([]string{"b"}, &pointerBody{Text: "y"}); err != nil {
		t.Fatal(err)
	}
	msgs = received(b)
	if len(msgs) != 1 {
		t.Fatalf("got %d messages for a pointer, want 1", len(msgs))
	}
	if got, ok := msgs[0].Body.(pointerBody); !ok || got.Text != "y" {
		t.Errorf("got the body %#v for a pointer, want the value", msgs[0].Body)
	}

	if _, err := a.Set([]string{"b"}, struct{ F func() }{func() {}}); err == nil {
		t.Error("a body that gob cannot carry gave no error")
	}
}

func TestBroadcastAndLeave(t *testing.T) {
	mesh := New()
	recv := make(chan *meshage.Message, 1)
	a, b, c := mesh.Join("a", nil), mesh.Join("b", nil), mesh.Join("c", nil)
	c.Deliver(recv)

	if diff := cmp.Diff(map[string][]string{"a": {"b", "c"}, "b": {"a", "c"}, "c": {"a", "b"}}, a.Mesh()); diff != "" {
		t.Errorf("mesh (-want +got):\n%s", diff)
	}

	sent, err := a.Broadcast(body{})
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff([]string{"b", "c"}, sent); diff != "" {
		t.Errorf("recipients (-want +got):\n%s", diff)
	}
	if len(received(a)) != 0 || len(received(b)) != 1 || len(recv) != 1 {
		t.Error("a broadcast did not reach each other node one time")
	}

	mesh.Leave("a")
	if got := slices.Sorted(maps.Keys(a.Mesh())); !slices.Equal(got, []string{"a"}) {
		t.Errorf("a node that left sees %q", got)
	}
	for _, set := range []func() ([]string, error){
		func() ([]string, error) { return a.Set([]string{"b"}, body{}) },
		func() ([]string, error) { return b.Set([]string{"a"}, body{}) },
	} {
		if sent, err := set(); err != nil || len(sent) != 0 {
			t.Errorf("a cut link sent to %q, error %v", sent, err)
		}
	}
}

func TestHook(t *testing.T) {
	mesh := New()
	a, b, c := mesh.Join("a", nil), mesh.Join("b", nil), mesh.Join("c", nil)
	mesh.SetHook(func(from, to string, _ interface{}) (bool, error) {
		if to == "c" {
			return true, errors.New("no ACK from " + to)
		}
		return false, nil
	})

	sent, err := a.Set([]string{"b", "c"}, body{})
	if err == nil || !strings.Contains(err.Error(), "no ACK from c") {
		t.Errorf("got error %v, want the error of the hook", err)
	}
	if diff := cmp.Diff([]string{"b", "c"}, sent); diff != "" {
		t.Errorf("recipients (-want +got):\n%s", diff)
	}
	if len(received(b)) != 0 || len(received(c)) != 0 {
		t.Error("the hook did not stop the messages")
	}

	mesh.SetHook(nil)
	if _, err := a.Set([]string{"b"}, body{}); err != nil || len(received(b)) != 1 {
		t.Errorf("no delivery after the hook went away: %v", err)
	}
}

func TestJoinTwice(t *testing.T) {
	mesh := New()
	mesh.Join("a", nil)

	defer func() {
		if recover() == nil {
			t.Error("a second node with the same name gave no panic")
		}
	}()
	mesh.Join("a", nil)
}

// A meshage.Node and a Node must fit the same interface.
var _ = []interface {
	Name() string
	Mesh() map[string][]string
	BroadcastRecipients() []string
	Set([]string, interface{}) ([]string, error)
	Broadcast(interface{}) ([]string, error)
}{(*meshage.Node)(nil), (*Node)(nil)}
