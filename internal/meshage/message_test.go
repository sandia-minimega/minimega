// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package meshage

import (
	"sort"
	"testing"

	"github.com/google/go-cmp/cmp"
)

func TestMessageString(t *testing.T) {
	const prefix = "\n     Source:        a\n     Recipients:    [b c]\n     Current Route: [a]\n     ID:            7\n"

	tests := []struct {
		name    string
		command int
		want    string
	}{
		{name: "ACK", command: ACK, want: prefix + "     Command:       ACK\n"},
		{name: "MSA", command: MSA, want: prefix + "     Command:       MSA\n"},
		{name: "MESSAGE", command: MESSAGE, want: prefix + "     Command:       message\n"},
		{name: "unknown", command: 9, want: prefix},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := Message{Source: "a", Recipients: []string{"b", "c"}, CurrentRoute: []string{"a"}, ID: 7, Command: tt.command}

			if diff := cmp.Diff(tt.want, m.String()); diff != "" {
				t.Errorf("String() (-want +got):\n%s", diff)
			}
		})
	}
}

func TestGetRoutes(t *testing.T) {
	n := testNode(t, "a")
	n.routes = map[string]string{"b": "b", "c": "b", "d": "d"}

	tests := []struct {
		name       string
		recipients []string
		want       map[string][]string
		err        string
	}{
		{name: "several", recipients: []string{"b", "c", "d"}, want: map[string][]string{"b": {"b", "c"}, "d": {"d"}}},
		{name: "only self", recipients: []string{"a"}, err: "cannot mesh send yourself"},
		{name: "self and other", recipients: []string{"a", "b"}, want: map[string][]string{"b": {"b"}}},
		{name: "no route", recipients: []string{"x"}, want: map[string][]string{}},
		{name: "nil", want: map[string][]string{}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := n.getRoutes(&Message{Recipients: tt.recipients})

			if tt.err != "" {
				if err == nil || err.Error() != tt.err {
					t.Fatalf("getRoutes() error = %v, want %v", err, tt.err)
				}
				if got != nil {
					t.Errorf("getRoutes() = %v, want nil", got)
				}

				return
			}
			if err != nil {
				t.Fatalf("getRoutes() error = %v", err)
			}
			if got == nil {
				t.Fatal("getRoutes() = nil, want a map")
			}
			if diff := cmp.Diff(tt.want, got); diff != "" {
				t.Errorf("getRoutes() (-want +got):\n%s", diff)
			}
		})
	}
}

func TestSendWithoutPeers(t *testing.T) {
	n := testNode(t, "a")

	got, err := n.Set([]string{"b"}, "x")
	if err != nil || got == nil || len(got) != 0 {
		t.Errorf("Set([b]) = %#v, %v; want an empty slice and nil", got, err)
	}

	got, err = n.Set([]string{"a"}, "x")
	if got != nil || err == nil || err.Error() != "cannot mesh send yourself" {
		t.Errorf("Set([a]) = %#v, %v; want nil and cannot mesh send yourself", got, err)
	}

	got, err = n.Broadcast("x")
	if err != nil || got == nil || len(got) != 0 {
		t.Errorf("Broadcast() = %#v, %v; want an empty slice and nil", got, err)
	}
}

func TestSendReportsHopErrors(t *testing.T) {
	n := testNode(t, "a")
	n.routes = map[string]string{"b": "b"}

	got, err := n.Set([]string{"b"}, "x")

	if diff := cmp.Diff([]string{"b"}, got); diff != "" {
		t.Errorf("recipients (-want +got):\n%s", diff)
	}
	if err == nil || err.Error() != "no such client b\n" {
		t.Errorf("error = %q, want %q", err, "no such client b\n")
	}
}

func TestZeroNode(t *testing.T) {
	n := &Node{}

	if got := n.Name(); got != "" {
		t.Errorf("Name() = %q, want empty", got)
	}
	if diff := cmp.Diff(mesh{"": nil}, n.Mesh()); diff != "" {
		t.Errorf("Mesh() (-want +got):\n%s", diff)
	}

	got, err := n.Broadcast("x")
	if err != nil || got == nil || len(got) != 0 {
		t.Errorf("Broadcast() = %#v, %v; want an empty slice and nil", got, err)
	}

	got, err = n.Set([]string{"b"}, "x")
	if err != nil || got == nil || len(got) != 0 {
		t.Errorf("Set([b]) = %#v, %v; want an empty slice and nil", got, err)
	}
}

func TestBroadcastRecipients(t *testing.T) {
	t.Run("effective network", func(t *testing.T) {
		n := testNode(t, "a")
		n.effectiveNetwork = mesh{"a": {"b"}, "b": {"a", "c"}, "c": {"b"}}

		got := n.BroadcastRecipients()
		sort.Strings(got)

		if diff := cmp.Diff([]string{"b", "c"}, got); diff != "" {
			t.Errorf("BroadcastRecipients() (-want +got):\n%s", diff)
		}
	})

	t.Run("regenerates", func(t *testing.T) {
		n := testNode(t, "a")
		n.network = mesh{"a": {"b"}, "b": {"a"}}
		n.updateNetwork = true

		if diff := cmp.Diff([]string{"b"}, n.BroadcastRecipients()); diff != "" {
			t.Errorf("BroadcastRecipients() (-want +got):\n%s", diff)
		}
	})
}

func TestDispatch(t *testing.T) {
	quiet(t)

	msa := func() *Message {
		return &Message{Command: MSA, Source: "x", Instance: 9, ID: 1, Body: []string{"y"}, CurrentRoute: []string{"x"}}
	}
	message := func(recipients ...string) *Message {
		return &Message{Command: MESSAGE, Source: "x", Instance: 9, Recipients: recipients, CurrentRoute: []string{"x"}, Body: "hi"}
	}

	tests := []struct {
		name        string
		seq         uint64 // sequences[9] before
		m           *Message
		wantSeq     uint64
		wantNetwork bool
		receive     *Message // the message that receive gets
		snoop       bool
	}{
		{name: "new MSA", m: msa(), wantSeq: 1, wantNetwork: true},
		{name: "duplicate MSA", seq: 1, m: msa(), wantSeq: 1},
		{name: "lollipop reset", seq: 20, m: msa(), wantSeq: 1, wantNetwork: true},
		{name: "lollipop at its length", seq: LOLLIPOP_LENGTH, m: msa(), wantSeq: LOLLIPOP_LENGTH},
		{name: "lollipop past its length", seq: LOLLIPOP_LENGTH + 1, m: msa(), wantSeq: 1, wantNetwork: true},
		{name: "old MSA", seq: 10, m: msa(), wantSeq: 10},
		{
			name:    "message here",
			m:       message("a"),
			receive: &Message{Command: MESSAGE, Source: "x", Instance: 9, CurrentRoute: []string{"x", "a"}, Body: "hi"},
		},
		{
			name:    "message here and on",
			m:       message("a", "z"),
			receive: &Message{Command: MESSAGE, Source: "x", Instance: 9, Recipients: []string{"z"}, CurrentRoute: []string{"x", "a"}, Body: "hi"},
		},
		{name: "message passing through", m: message("z"), snoop: true},
		{name: "unknown command", m: &Message{Command: 9, Source: "x"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			n := testNode(t, "a")
			if tt.seq != 0 {
				n.sequences[9] = tt.seq
			}
			snooped := make(chan *Message, 4)
			n.Snoop = func(m *Message) { snooped <- m }

			n.dispatch(tt.m)
			waitGoroutines(t)

			n.sequenceLock.Lock()
			seq := n.sequences[9]
			n.sequenceLock.Unlock()
			if seq != tt.wantSeq {
				t.Errorf("sequences[9] = %v, want %v", seq, tt.wantSeq)
			}

			n.meshLock.Lock()
			got, stored := n.network["x"]
			n.meshLock.Unlock()
			if stored != tt.wantNetwork {
				t.Errorf("network[x] = %v (stored %v), want stored %v", got, stored, tt.wantNetwork)
			}
			if tt.wantNetwork {
				if diff := cmp.Diff([]string{"y"}, got); diff != "" {
					t.Errorf("network[x] (-want +got):\n%s", diff)
				}
			}

			select {
			case m := <-n.receive:
				if tt.receive == nil {
					t.Errorf("receive got %v, want nothing", m)
				} else if diff := cmp.Diff(tt.receive, m); diff != "" {
					t.Errorf("received message (-want +got):\n%s", diff)
				}
			default:
				if tt.receive != nil {
					t.Error("receive got nothing")
				}
			}

			select {
			case m := <-snooped:
				if !tt.snoop {
					t.Errorf("Snoop got %v, want no call", m)
				} else if m != tt.m {
					t.Errorf("Snoop got %v, want the dispatched message", m)
				}
			default:
				if tt.snoop {
					t.Error("Snoop was not called")
				}
			}
		})
	}
}
