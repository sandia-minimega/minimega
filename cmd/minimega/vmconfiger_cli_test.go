package main

import (
	"bytes"
	"reflect"
	"strings"
	"testing"
)

// A config line longer than bufio.Scanner's 64 KiB default must read back.
// Every reader scans the whole config, so a long tags line reaches them all.
func TestVMConfigLongLineRoundTrip(t *testing.T) {
	want := strings.Repeat(`a\b`, 32<<10) // %q doubles the backslashes

	src := NewVMConfig()
	src.Tags["big"] = want

	var buf bytes.Buffer
	if err := src.WriteConfig(&buf); err != nil {
		t.Fatal(err)
	}

	dst := NewVMConfig()
	if err := dst.ReadConfig(bytes.NewReader(buf.Bytes()), "test-long-line"); err != nil {
		t.Fatal(err)
	}

	if dst.Tags["big"] != want {
		t.Errorf("tag big read back as %v bytes, want %v", len(dst.Tags["big"]), len(want))
	}
}

// Configs written by older versions used unquoted values.
func TestBaseConfigTagsReadLegacy(t *testing.T) {
	dst := &BaseConfig{Tags: map[string]string{}}
	in := "vm config tags a b\nvm config tags c\nvm config tags note \"yes\"\nvm config tags n \"a\" b\n" +
		// only a double-quoted key is the new format; other quotes are literal
		"vm config tags 'x' one\nvm config tags x two\nvm config tags `y` three\nvm config tags \"x\"suffix four\n"
	if err := dst.ReadConfig(strings.NewReader(in), "test-tags-legacy", nil); err != nil {
		t.Fatal(err)
	}
	// legacy values are kept verbatim, quotes included
	want := map[string]string{"a": "b", "c": "", "note": `"yes"`, "n": `"a" b`, "'x'": "one", "x": "two", "`y`": "three", `"x"suffix`: "four"}
	if !reflect.DeepEqual(dst.Tags, want) {
		t.Errorf("got %q, want %q", dst.Tags, want)
	}
}
