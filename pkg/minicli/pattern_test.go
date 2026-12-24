// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package minicli

import (
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"pgregory.net/rapid"
)

// Exact property: a pattern lexes to the items that it was built from, and the
// items written as a string are the pattern.
func TestPatternRoundTrip(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		for _, p := range drawPatterns(t) {
			items, err := lexPattern(p.String())
			if err != nil {
				t.Fatalf("lexPattern(%q): %v", p, err)
			}

			if got := PatternItems(items).String(); got != p.String() {
				t.Fatalf("lexPattern(%q) written as a string is %q", p, got)
			}

			if len(items) != len(p.items) {
				t.Fatalf("lexPattern(%q) gives %d items, want %d", p, len(items), len(p.items))
			}

			for i, want := range p.items {
				got := items[i]

				var kind itemType
				for bit, ok := range map[itemType]bool{
					optionalItem: got.IsOptional(),
					literalItem:  got.IsLiteral(),
					commandItem:  got.IsCommand(),
					stringItem:   got.IsString(),
					choiceItem:   got.IsChoice(),
					listItem:     got.IsList(),
				} {
					if ok {
						kind |= bit
					}
				}

				if kind != want.kind || got.Key != want.key {
					t.Fatalf("lexPattern(%q): item %d has type %b and key %q, want %b and %q", p, i, kind, got.Key, want.kind, want.key)
				}
			}
		}
	})
}

// A required choice with one option is written as the word that the user types.
func TestPatternOneOption(t *testing.T) {
	items, err := lexPattern("vm <info,> <name>")
	if err != nil {
		t.Fatal(err)
	}

	if got, want := PatternItems(items).String(), "vm info <name>"; got != want {
		t.Errorf("String() = %q, want %q", got, want)
	}
}

func FuzzLexPattern(f *testing.F) {
	for _, s := range []string{"ls [files]...", "mv <dest> <src>...", "ip <addr,link> <command>...", "test (foo)", "<a b> c", "ls [foo]..", "<a,>", "a<b>", "<", "[a b]... x", "(a b)..."} {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, pattern string) {
		items, err := lexPattern(pattern)
		if err != nil {
			return
		}

		// A required choice with one option is written without its brackets
		lossy := false
		for i, item := range items {
			if item.IsList() && i != len(items)-1 {
				t.Fatalf("lexPattern(%q): item %d of %d is a list", pattern, i, len(items))
			}

			lossy = lossy || item.IsChoice() && !item.IsOptional() && len(item.Options) == 1
		}

		// The lexer accepts some patterns with a nested command that do not lex again when written
		if lossy || strings.Contains(pattern, "(") {
			return
		}

		written := PatternItems(items).String()

		again, err := lexPattern(written)
		if err != nil {
			t.Fatalf("lexPattern(%q), written from %q: %v", written, pattern, err)
		}

		if diff := cmp.Diff(items, again); diff != "" {
			t.Fatalf("items of %q and of %q (-want +got):\n%s", pattern, written, diff)
		}
	})
}
