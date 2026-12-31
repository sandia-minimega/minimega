// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/sandia-minimega/minimega/v2/internal/testenv"
	"github.com/sandia-minimega/minimega/v2/internal/vmconfig"
)

func TestOverlaysErrors(t *testing.T) {
	testenv.RequireCommands(t, "cp")

	tests := []struct {
		name string
		make func(t *testing.T, build, overlay string)
		want string
	}{
		{"no build directory", nil, "build: no such file or directory"},
		{"no overlay", func(t *testing.T, build, _ string) {
			writeFile(t, filepath.Join(build, "f"), "", 0o644)
		}, "overlay: no such file or directory"},
		{"link to no file in an overlay", func(t *testing.T, build, overlay string) {
			writeFile(t, filepath.Join(build, "etc", "f"), "", 0o644)
			linkFile(t, "none", filepath.Join(overlay, "etc", "f"))
		}, "etc/f: no such file or directory"},
		{"folder over a file", func(t *testing.T, build, overlay string) {
			writeFile(t, filepath.Join(build, "etc"), "", 0o644)
			writeFile(t, filepath.Join(overlay, "etc", "f"), "", 0o644)
		}, "cp: exit status 1"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			build, overlay := filepath.Join(dir, "build"), filepath.Join(dir, "overlay")
			if tt.make != nil {
				tt.make(t, build, overlay)
			}

			err := Overlays(build, vmconfig.Config{Overlays: []string{overlay}})
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error %v, want %q", err, tt.want)
			}
		})
	}
}

// The files of a later overlay replace the ones of its parents.
func TestOverlaysOrder(t *testing.T) {
	testenv.RequireCommands(t, "cp")

	dir := t.TempDir()
	build := filepath.Join(dir, "build")
	for name, text := range map[string]string{
		"build/etc/a": "image", "build/etc/b": "image", "build/etc/c": "image",
		"parent/etc/b": "parent", "parent/etc/c": "parent", "child/etc/c": "child",
	} {
		writeFile(t, filepath.Join(dir, name), text, 0o644)
	}

	c := vmconfig.Config{Overlays: []string{filepath.Join(dir, "parent"), filepath.Join(dir, "child")}}
	if err := Overlays(build, c); err != nil {
		t.Fatal(err)
	}

	for name, want := range map[string]string{"a": "image", "b": "parent", "c": "child"} {
		if got := readFile(t, filepath.Join(build, "etc", name)); got != want {
			t.Errorf("etc/%v = %q, want %q", name, got, want)
		}
	}
}
