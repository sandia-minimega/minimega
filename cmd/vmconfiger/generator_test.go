// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"strings"
	"testing"
	"text/template"

	"github.com/google/go-cmp/cmp"
	"golang.org/x/tools/go/packages"
)

// newGenerator returns a generator for the structs names of a package with the
// source src, which imports nothing.
func newGenerator(t *testing.T, src string, names ...string) *Generator {
	t.Helper()

	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "config.go", "package minimega\n"+src, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}

	return &Generator{types: names, pkgs: []*packages.Package{{
		Name:      "minimega",
		PkgPath:   "minimega",
		Fset:      fset,
		Syntax:    []*ast.File{file},
		TypesInfo: &types.Info{},
	}}}
}

// Bug: vmconfiger logged an error and exited with status 0, or it panicked.
func TestGenerateErrors(t *testing.T) {
	tests := []struct {
		name, src, out string
		want           string
	}{
		{"backtick in a comment", "type T struct {\n// a `b` c\nA string\n}", "out.go", "invalid Go generated "},
		{"no struct", "type T int", "out.go", "T is not a struct"},
		{"no folder", "type T struct { A string }", "none/out.go", "no such file or directory"},
		{"type error", "type T struct { A none }", "out.go", "checking package: "},
		{"embedded field", "type T struct { E }\ntype E struct { A string }", "out.go", "T: embedded fields are not supported"},
		{"type of a field", "type T struct { Count int }", "out.go", "T.Count: the type int is not supported"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Chdir(t.TempDir())

			err := newGenerator(t, tt.src, "T").write(tt.out)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error %v, want %q", err, tt.want)
			}
			if got, err := os.ReadDir("."); len(got) != 0 || err != nil {
				t.Errorf("files: %v, %v, want none", got, err)
			}
		})
	}
}

// Bug: with a wrong name in -type, vmconfiger wrote a file with no handlers.
func TestGeneratorUnknownType(t *testing.T) {
	g := newGenerator(t, "type T struct { A string }", "T", "Config", " T")

	err := g.Run()
	if want := `no type "Config"` + "\n" + `no type " T"`; err == nil || err.Error() != want {
		t.Errorf("error %v, want %q", err, want)
	}
}

// An error of a template is an error of Run.
func TestGeneratorTemplateError(t *testing.T) {
	g := newGenerator(t, "type T struct { A string }", "T")
	g.template = template.New("header")
	g.Execute("none", nil)

	if err := g.Run(); err == nil || !strings.Contains(err.Error(), "executing none: ") {
		t.Errorf("error %v, want one for the template none", err)
	}
}

// Bug: vmconfiger skipped the structs after a different type of the same
// declaration, and the second name of "A, B string".
func TestGeneratorDeclarations(t *testing.T) {
	g := newGenerator(t, `
type (
	Other      struct{ X string }
	BaseConfig struct {
		A, B string
		C    bool
		d, E uint64
	}
	KVMConfig struct{ F string }
)
type ContainerConfig struct{ G string }`, "BaseConfig", "KVMConfig", "ContainerConfig")

	if err := g.Run(); err != nil {
		t.Fatal(err)
	}

	got := map[string][]string{}
	for name, fields := range g.fields {
		for _, f := range fields {
			got[name] = append(got[name], f.Field+" "+f.Type)
		}
	}
	want := map[string][]string{
		"BaseConfig":      {"A string", "B string", "C bool", "E uint64"},
		"KVMConfig":       {"F string"},
		"ContainerConfig": {"G string"},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("fields (-want +got):\n%s", diff)
	}
}

// Each type and each tag of a field. The last five fields have no template.
func TestGeneratorFields(t *testing.T) {
	g := newGenerator(t, "type (\nNetConfigs []int\nDiskConfigs []int\nBondConfigs []int\nQemuOverrides []int\nOther struct{}\n)\n"+
		"type T struct {\n"+
		"// The name.\n//\n// Default: \"a b\"\nName string `alias:\"nick, ,label\" validate:\"checkName\" validate-unlocked:\"true\" suggest:\"suggestName\"`\n"+
		"DiskPath string\n"+
		"LogPaths []string `path:\"false\"`\n"+
		"QemuPath string `config:\"emulator\"`\n"+
		"// Default: -1\nCoschedule int64\n"+
		"VCPUs uint64\n"+
		"// Default: true\nSnapshot bool\n"+
		"// Default: \"-a\", \"-b\"\nQemuAppend []string\n"+
		"// Default: empty map\nTags map[string]string\n"+
		"// Default: \"a\":\"b\", \"c\":\"d\"\nVolumes map[string]string\n"+
		"Labels map[string]string\n"+
		"Networks NetConfigs\nDisks DiskConfigs\nBonds BondConfigs\nOverrides QemuOverrides\n"+
		"Count int\nSizes []int\nPorts map[int]string\nInner struct{ X int }\nPointer *int\n"+
		"hidden string\n}", "T")

	var got string
	if err := g.Run(); err != nil {
		got = err.Error()
	}
	const wantErr = `T.Count: the type int is not supported
T.Sizes: the type []int is not supported
T.Ports: the type map[int]string is not supported
T.Inner: the type struct{X int} is not supported
T.Pointer: the type *int is not supported`
	if diff := cmp.Diff(wantErr, got); diff != "" {
		t.Errorf("error (-want +got):\n%s", diff)
	}

	want := []Field{
		{Field: "Name", ConfigName: "name", Aliases: []string{"nick", "label"}, Type: "string", Doc: "The name.\n\nDefault: \"a b\"\n",
			Default: `"a b"`, Validate: "checkName", Suggest: "suggestName", ValidateUnlocked: true},
		{Field: "DiskPath", ConfigName: "disk", Type: "string", Default: `""`, Path: true},
		{Field: "LogPaths", ConfigName: "log", Type: "slice", Default: "nil"},
		{Field: "QemuPath", ConfigName: "emulator", Type: "string", Default: `""`, Path: true},
		{Field: "Coschedule", ConfigName: "coschedule", Type: "int64", Doc: "Default: -1\n", Default: "-1", Signed: true},
		{Field: "VCPUs", ConfigName: "vcpus", Type: "uint64", Default: "0"},
		{Field: "Snapshot", ConfigName: "snapshot", Type: "bool", Doc: "Default: true\n", Default: "true"},
		{Field: "QemuAppend", ConfigName: "qemu-append", Type: "slice", Doc: "Default: \"-a\", \"-b\"\n", Default: `[]string{"-a","-b"}`},
		{Field: "Tags", ConfigName: "tags", Type: "map", Doc: "Default: empty map\n", Default: "make(map[string]string)"},
		{Field: "Volumes", ConfigName: "volumes", Type: "map", Doc: "Default: \"a\":\"b\", \"c\":\"d\"\n", Default: `map[string]string{"a":"b","c":"d"}`},
		{Field: "Labels", ConfigName: "labels", Type: "map", Default: "nil"},
		{Field: "Networks", ConfigName: "networks", Type: "NetConfigs", Default: "NetConfigs{}"},
		{Field: "Disks", ConfigName: "disks", Type: "DiskConfigs", Default: "DiskConfigs{}"},
		{Field: "Bonds", ConfigName: "bonds", Type: "BondConfigs", Default: "BondConfigs{}"},
		{Field: "Overrides", ConfigName: "overrides", Type: "QemuOverrides", Default: "QemuOverrides{}"},
		{Field: "Count", ConfigName: "count", Type: "int", Default: "nil"},
		{Field: "Sizes", ConfigName: "sizes", Default: "nil"},
		{Field: "Ports", ConfigName: "ports", Default: "nil"},
		{Field: "Inner", ConfigName: "inner", Default: "nil"},
		{Field: "Pointer", ConfigName: "pointer", Default: "nil"},
	}
	if diff := cmp.Diff(want, g.fields["T"]); diff != "" {
		t.Errorf("fields (-want +got):\n%s", diff)
	}
}
