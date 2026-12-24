// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package minicli

import (
	"runtime"
	"strings"
	"testing"
	"unicode"

	"github.com/google/go-cmp/cmp"
	"pgregory.net/rapid"
)

// argGen draws the text of an argument, often with characters that the lexer treats in a special way.
var argGen = rapid.OneOf(rapid.String(), rapid.StringOf(rapid.SampledFrom([]rune(" \t\r\n\\\"'#ab\u00a0"))))

// drawItem writes v as one input item, in pieces that are bare, single quoted, or double quoted.
func drawItem(t *rapid.T, v string) string {
	if v == "" {
		return rapid.SampledFrom([]string{`""`, `''`}).Draw(t, "empty")
	}

	quotes := rapid.SampledFrom([]string{"", `"`, `'`})

	var sb strings.Builder

	quote := ""
	for _, r := range v {
		if q := quotes.Draw(t, "quote"); q != quote {
			sb.WriteString(quote + q)
			quote = q
		}

		s := string(r)
		switch {
		case r == '\\' || s == quote || quote == "" && strings.ContainsRune(`"'#`, r):
			s = `\` + s
		case r == '\n':
			s = `\n`
		case r == '\r':
			s = `\r`
		case r == '\t':
			s = `\t`
		case quote == "" && unicode.IsSpace(r):
			s = `"` + s + `"`
		}

		sb.WriteString(s)
	}

	return sb.String() + quote
}

// Exact property: items lex to themselves, both from any mix of quotes, spaces,
// and an optional comment, and from their own String (issue #1685).
func TestInputRoundTrip(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		want := inputItems{}
		mixed := ""

		for _, v := range rapid.SliceOfN(argGen, 0, 5).Draw(t, "items") {
			want = append(want, inputItem{v})
			mixed += rapid.SampledFrom([]string{" ", "\t", "  "}).Draw(t, "space") + drawItem(t, v)
		}

		mixed += rapid.SampledFrom([]string{"", " ", "# c 'x", ` # \q`}).Draw(t, "end")

		for _, line := range []string{mixed, want.String()} {
			in, err := lexInput(line)
			if err != nil {
				t.Fatalf("lexInput(%q): %v", line, err)
			}

			if diff := cmp.Diff(want, in.items); diff != "" {
				t.Fatalf("items of %q (-want +got):\n%s", line, diff)
			}
		}
	})
}

// The lexer copied the word for each character, so a long word took quadratic time.
func TestLexLongWord(t *testing.T) {
	word := strings.Repeat("0123456789abcdef", 1<<12)
	line := word + ` "` + word + `"`

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	in, err := lexInput(line)
	runtime.ReadMemStats(&after)
	if err != nil {
		t.Fatal(err)
	}

	// a copy for each character allocates more than 30000 times the length
	if got, limit := after.TotalAlloc-before.TotalAlloc, uint64(100*len(line)); got > limit {
		t.Errorf("lexInput of %d bytes allocates %d bytes, want at most %d", len(line), got, limit)
	}

	// The words are too long to print
	if len(in.items) != 2 || in.items[0].Value != word || in.items[1].Value != word {
		t.Errorf("lexInput of a word of %d bytes, bare and quoted, gives other items", len(word))
	}
}

func FuzzLexInput(f *testing.F) {
	for _, s := range []string{
		`capture pcap filter ""`,
		`capture pcap filter "tcp port 80"`,
		`foo "a \"quoted\" word" 'it\'s' "back\\slash" "#hash" ''`,
		`capture pcap vm foo 0 foo.pcap filter="tcp port 80" snaplen=128`,
		"foo zero\u200bwidth \"no\u00a0break\" \"bell\a\vtab\"",
		`a"b c"d`, `x \`, `"x`, `\q`, "\xff#c",
	} {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, line string) {
		in, err := lexInput(line)
		if err != nil {
			return
		}

		written := in.items.String()

		again, err := lexInput(written)
		if err != nil {
			t.Fatalf("lexInput(%q), written from %q: %v", written, line, err)
		}

		if diff := cmp.Diff(in.items, again.items); diff != "" {
			t.Fatalf("items of %q and of %q (-want +got):\n%s", line, written, diff)
		}
	})
}
