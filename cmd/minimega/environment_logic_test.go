// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

func TestBaseEnvironmentSyntax(t *testing.T) {
	for _, tc := range []struct {
		name  string
		input string
		want  string
		found bool
	}{
		{"space before the equals sign", "MM_BASE \t=/b\n", "/b", true},
		{"space in the key", "MM_BASE x=/b\n", "", false},
		{"space before the key", " \n\t MM_BASE=/b", "/b", true},
		{"line with no equals sign", "MM_BASE\nMM_BASE=/b\n", "/b", true},
		{"empty value", "MM_BASE=/a\nMM_BASE=\n", "", true},
		{"escape at the start", "MM_BASE=\\ b\n", " b", true},
		{"escape at the end", "MM_BASE=b\\ \n", "b ", true},
		{"backslash at the end of a comment", "# x\\\nMM_BASE=/b\n", "/b", true},
		{"backslash in a comment", "# x\\y\nMM_BASE=/b\n", "/b", true},
	} {
		got, found, err := parseBaseEnvironmentFile([]byte(tc.input))
		if got != tc.want || found != tc.found || err != nil {
			t.Errorf("%s: got %q, %v, %v; want %q, %v", tc.name, got, found, err, tc.want, tc.found)
		}
	}

	for _, input := range []string{"K\xff=\n", "K\xff=v\n", "K=\xff"} {
		if _, _, err := parseBaseEnvironmentFile([]byte(input)); err == nil {
			t.Errorf("%q: no error for text that is not UTF-8", input)
		}
	}
}

// recTEnvironmentQuoted checks that a value in double quotes comes back whole.
func recTEnvironmentQuoted(t *rapid.T) {
	value := rapid.String().Draw(t, "value")
	quoted := `"` + strings.NewReplacer(`"`, `\"`, `\`, `\\`, "$", `\$`, "`", "\\`").Replace(value) + `"`
	before := rapid.SampledFrom([]string{"", "# c\n", "; c\\\n", "X='a\nb'\n", "MM_BASE=old\n", "no value\n"}).Draw(t, "before")
	after := rapid.SampledFrom([]string{"", " ", "\n", "\r\nY=1\n"}).Draw(t, "after")

	got, found, err := parseBaseEnvironmentFile([]byte(before + "MM_BASE=" + quoted + after))
	if got != value || !found || err != nil {
		t.Errorf("value %q: got %q, %v, %v", value, got, found, err)
	}
}

func TestBaseEnvironmentQuoted(t *testing.T) { rapid.Check(t, recTEnvironmentQuoted) }

func FuzzBaseEnvironmentQuoted(f *testing.F) { f.Fuzz(rapid.MakeFuzz(recTEnvironmentQuoted)) }

func TestApplyEnvironmentFlagDefaultsErrors(t *testing.T) {
	dir := t.TempDir()
	bad, good := filepath.Join(dir, "bad"), filepath.Join(dir, "good")
	for path, body := range map[string]string{bad: "MM_BASE=\xff\n", good: "MM_BASE=/b\n"} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	for _, tc := range []struct{ path, want string }{
		{bad, "load minimega environment: parse " + bad + ": invalid UTF-8"},
		{dir, "load minimega environment: read " + dir + ": "},
		{good, "environment variable MM_BASE references unknown flag -base"},
	} {
		fs := flag.NewFlagSet("minimega", flag.ContinueOnError)
		err := applyEnvironmentFlagDefaultsFrom(fs, tc.path, true, func(string) (string, bool) { return "", false })
		if err == nil || !strings.HasPrefix(err.Error(), tc.want) {
			t.Errorf("%s: error %v, want %q", filepath.Base(tc.path), err, tc.want)
		}
	}
}
