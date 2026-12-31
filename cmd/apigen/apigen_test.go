// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
)

func TestMarkdownEscape(t *testing.T) {
	input := "Stored in <filepath>/<vm id>.\n#: playback comment\nIndented # text\n\n    capture pcap snaplen <size>\n\tcapture pcap filter <bpf>"
	want := `Stored in &lt;filepath&gt;/&lt;vm id&gt;.
\#: playback comment
Indented # text

    capture pcap snaplen <size>
	capture pcap filter <bpf>`

	if got := markdownEscape(input); got != want {
		t.Fatalf("markdownEscape() = %q, want %q", got, want)
	}
}

// Each reference page has the help of each handler exactly once, but the
// minirouter page omits the builtins.
func TestAPITemplates(t *testing.T) {
	script, err := os.ReadFile("../../scripts/doc.bash")
	if err != nil {
		t.Fatal(err)
	}
	pages := regexp.MustCompile(`-template \S+/(\w+\.template) \\\n\s*-sections (\S+)`).FindAllSubmatch(script, -1)
	if len(pages) != 2 {
		t.Fatalf("scripts/doc.bash makes %d pages, want 2", len(pages))
	}

	for _, page := range pages {
		name, sections := string(page[1]), strings.Split(string(page[2]), ",")
		t.Run(name, func(t *testing.T) {
			var handlers []*minicli.Handler
			for _, s := range append(sections, "other", "clear vm", "other") {
				handlers = append(handlers, &minicli.Handler{
					SharedPrefix: s, Patterns: []string{s + " <arg>"}, HelpLong: "Help for <" + s + ">.",
				})
			}

			date := time.Date(2026, 9, 2, 0, 0, 0, 0, time.UTC)
			got, err := generate(handlers, sections, filepath.Join("../../doc/content_templates", name), date)
			if err != nil {
				t.Fatal(err)
			}
			want := map[string]int{
				"Last updated 2 September 2026.\n": 1,
				"### `other`\n\n```text\nother <arg>\nother <arg>\n```\n\nHelp for &lt;other&gt;.\nHelp for &lt;other&gt;.\n": 1,
			}
			for _, s := range append(sections, "clear vm") {
				text := "### `" + s + "`\n\n```text\n" + s + " <arg>\n```\n\nHelp for &lt;" + s + "&gt;.\n"
				want[text] = 1
				if s == "." && name == "minirouter_api.template" {
					want[text] = 0
				}
			}
			for text, n := range want {
				if got := strings.Count(got, text); got != n {
					t.Errorf("%d times in the page, want %d:\n%s", got, n, text)
				}
			}
		})
	}
}

// testTemplate prints the prefixes of each section.
const testTemplate = `{{.Date}}
{{range $name, $handlers := .Sections}}[{{$name}}]{{range $handlers}} {{.SharedPrefix}}{{end}}
{{end}}`

// Bug: a section that is in the list two times lost all of its handlers.
func TestGenerateSections(t *testing.T) {
	prefixes := []string{"vm info", ".json", "clear vm config", "host", "vm config", "version", "clear all"}
	tests := []struct {
		name, sections string
		want           []string
	}{
		{"the first section wins", "vm,v,none", []string{"[] .json clear all host", "[none]", "[v] version", "[vm] clear vm config vm config vm info"}},
		{"no sections", "", []string{"[] .json clear all clear vm config host version vm config vm info"}},
		{"same section again", "vm,.,vm", []string{"[] clear all host version", "[.] .json", "[vm] clear vm config vm config vm info"}},
	}

	path := filepath.Join(t.TempDir(), "api.template")
	if err := os.WriteFile(path, []byte(testTemplate), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var handlers []*minicli.Handler
			for _, p := range prefixes {
				handlers = append(handlers, &minicli.Handler{SharedPrefix: p})
			}

			got, err := generate(handlers, strings.Split(tt.sections, ","), path, time.Date(2026, 9, 2, 0, 0, 0, 0, time.UTC))
			if err != nil {
				t.Fatal(err)
			}
			want := "2 September 2026\n" + strings.Join(tt.want, "\n") + "\n"
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("sections (-want +got):\n%s", diff)
			}
		})
	}
}
