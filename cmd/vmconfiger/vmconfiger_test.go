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

	"github.com/google/go-cmp/cmp"
)

// The generated file of cmd/minimega is the output of the go:generate line in
// vmconfig.go for the present structs and templates.
func TestGeneratedFile(t *testing.T) {
	src, err := os.ReadFile("../minimega/vmconfig.go")
	if err != nil {
		t.Fatal(err)
	}
	line := regexp.MustCompile(`(?m)^//go:generate \S*/vmconfiger (-type (\S+))$`).FindSubmatch(src)
	if line == nil {
		t.Fatal("no go:generate line for vmconfiger in cmd/minimega/vmconfig.go")
	}
	old := os.Args
	t.Cleanup(func() { os.Args = old })
	os.Args = append([]string{"vmconfiger"}, strings.Fields(string(line[1]))...)

	out := filepath.Join(t.TempDir(), "out.go")
	if err := generate(strings.Split(string(line[2]), ","), out); err != nil {
		t.Fatal(err)
	}

	want, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile("../minimega/vmconfiger_cli.go")
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(strings.Split(string(want), "\n"), strings.Split(string(got), "\n")); diff != "" {
		t.Errorf("cmd/minimega/vmconfiger_cli.go is old, run go generate (-want +got):\n%s", diff)
	}
}
