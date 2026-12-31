// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"strings"
	"testing"

	"pgregory.net/rapid"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
)

// Generate never returned for a message that repeats its words, or for a file
// with no words.
func TestGenerateEnds(t *testing.T) {
	for message, want := range map[string]string{
		"":                              "",
		" ":                             "",
		"yo":                            "yo",
		"ha ha ha":                      strings.TrimSpace(strings.Repeat("ha ", maxMessage/3)),
		strings.Repeat("x", maxMessage): "",
	} {
		c := NewChain()
		c.Build([]string{message, message})

		var got string
		polltest.Within(t, "Generate", func() { got = c.Generate() })
		if message == "ha ha ha" {
			// the end is random
			want = want[:min(len(got), len(want))]
		}
		if got != want {
			t.Errorf("Generate from %.20q = %.20q, want %.20q", message, got, want)
		}
	}
}

// Each 3 words of a message, with its start and its end, are in the source.
func TestGenerateFollowsSource(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		word := rapid.SampledFrom([]string{"a", "b", "c", "d"})
		message := rapid.Custom(func(t *rapid.T) string {
			return strings.Join(rapid.SliceOfN(word, 1, 6).Draw(t, "words"), " ")
		})
		source := rapid.SliceOfN(message, 1, 5).Draw(t, "source")

		c := NewChain()
		c.Build(source)
		got := c.Generate()

		words := strings.Fields("| " + got + " |")
		if len(got) > maxMessage-10 {
			words = words[:len(words)-1] // a cut message has no end
		}
		text := "| " + strings.Join(source, " | ") + " |"
		for i := 2; i < len(words); i++ {
			if part := strings.Join(words[i-2:i+1], " "); !strings.Contains(text, part) {
				t.Fatalf("%q has %q, which is not in %q", got, part, source)
			}
		}
	})
}
