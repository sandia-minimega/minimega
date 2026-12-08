// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package minicli

import "testing"

// TestInputItemsString checks that a lexed input written back as a string
// lexes to the same items (issue #1685).
func TestInputItemsString(t *testing.T) {
	inputs := []string{
		`capture pcap filter ""`,
		`capture pcap filter "tcp port 80"`,
		`foo "a \"quoted\" word" 'it\'s' "back\\slash" "#hash" ''`,
		`capture pcap vm foo 0 foo.pcap filter="tcp port 80" snaplen=128`,
		"foo zero\u200bwidth \"no\u00a0break\" \"bell\a\vtab\"",
	}

	for _, v := range inputs {
		in, err := lexInput(v)
		if err != nil {
			t.Fatalf("lexInput(%q): %v", v, err)
		}

		again, err := lexInput(in.items.String())
		if err != nil {
			t.Fatalf("lexInput(%q): %v", in.items.String(), err)
		}

		if len(again.items) != len(in.items) {
			t.Fatalf("%q: got %d items from %q, want %d", v, len(again.items), in.items.String(), len(in.items))
		}

		for i := range in.items {
			if again.items[i] != in.items[i] {
				t.Errorf("%q: item %d is %q, want %q", v, i, again.items[i].Value, in.items[i].Value)
			}
		}
	}
}

// TestFieldsJoin checks that Fields splits what Join wrote into the same
// fields, and that Fields splits input as Compile does.
func TestFieldsJoin(t *testing.T) {
	tests := [][]string{
		{},
		{"one"},
		{"os=linux", "ip=10.0.0.0/24"},
		{"two words", "", "tab\there", "new\nline"},
		{`say "hi"`, `it's`, `back\slash`, "#hash"},
		{`os=linux "note=two words"`},
	}

	for _, want := range tests {
		joined := Join(want)

		got, err := Fields(joined)
		if err != nil {
			t.Fatalf("Fields(%q): %v", joined, err)
		}

		if len(got) != len(want) {
			t.Fatalf("Fields(%q) = %q, want %q", joined, got, want)
		}

		for i := range want {
			if got[i] != want[i] {
				t.Errorf("Fields(%q)[%d] = %q, want %q", joined, i, got[i], want[i])
			}
		}
	}

	got, err := Fields(`a "b c" 'd' # comment`)
	if err != nil {
		t.Fatal(err)
	}

	if want := []string{"a", "b c", "d"}; len(got) != len(want) || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Errorf(`Fields = %q, want %q`, got, want)
	}

	if _, err := Fields(`"open`); err == nil {
		t.Error("Fields with an open quote succeeded, want an error")
	}
}

// TestSetSession checks that nested commands get the session, as they get
// the namespace.
func TestSetSession(t *testing.T) {
	inner := &Command{}
	outer := &Command{Subcommand: &Command{Subcommand: inner}}

	outer.SetSession("socket-1")

	for c := outer; c != nil; c = c.Subcommand {
		if c.Session != "socket-1" {
			t.Errorf("Session = %q, want socket-1", c.Session)
		}
	}
}
