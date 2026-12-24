// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"encoding/json"
	"flag"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/internal/iomeshage"
	"github.com/sandia-minimega/minimega/v2/internal/meshage"
	"github.com/sandia-minimega/minimega/v2/internal/testenv"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	"github.com/sandia-minimega/minimega/v2/pkg/miniclient"
)

func TestEnvCompleter(t *testing.T) {
	t.Setenv("CLI_TEST_VAR", "x=y")

	for _, tc := range []struct {
		in   string
		want []string
	}{
		{"$CLI_TEST_V", []string{"$CLI_TEST_VAR"}},
		{"$CLI_TEST_VARS", nil},
		{"CLI_TEST_V", nil},
	} {
		if diff := cmp.Diff(tc.want, envCompleter(tc.in)); diff != "" {
			t.Errorf("%q: completions (-want +got):\n%s", tc.in, diff)
		}
	}
}

// cliTTree makes the files ab and ac and the folder ad in a new folder.
func cliTTree(t *testing.T, dir string) {
	t.Helper()

	cliTWrite(t, dir, "ac", "")
	cliTWrite(t, dir, "ab", "")
	cliTWrite(t, dir, "b", "")
	if err := os.Mkdir(filepath.Join(dir, "ad"), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestFileCompleter(t *testing.T) {
	dir := t.TempDir()
	cliTTree(t, dir)

	for _, tc := range []struct {
		in   string
		want []string
	}{
		{"/a", []string{"/ab", "/ac", "/ad/"}},
		{"/ab", []string{"/ab"}},
		{"/", []string{"/ab", "/ac", "/ad/", "/b"}},
		{"/none/", nil},
	} {
		var want []string
		for _, w := range tc.want {
			want = append(want, dir+w)
		}
		if diff := cmp.Diff(want, fileCompleter(dir+tc.in)); diff != "" {
			t.Errorf("%q: completions (-want +got):\n%s", tc.in, diff)
		}
	}
}

func TestCLICompleter(t *testing.T) {
	base := cliTFiles(t)
	cliTWrite(t, base, "f", "")
	cliTActive(t, cliTNamespace(t, "cli-completer"))
	dir := t.TempDir()
	cliTTree(t, dir)
	t.Chdir(dir)
	cliTWrite(t, dir, "versfile", "")
	t.Setenv("CLI_TEST_VAR_B", "")
	t.Setenv("CLI_TEST_VAR_A", "")

	for _, tc := range []struct {
		in   string
		want []string
	}{
		{"vers", []string{"version "}},
		{"echo $CLI_TEST_VAR", []string{"echo $CLI_TEST_VAR_A ", "echo $CLI_TEST_VAR_B "}},
		{`echo "$CLI_TEST_VAR`, []string{`echo "$CLI_TEST_VAR_A" `, `echo "$CLI_TEST_VAR_B" `}},
		{"echo one " + dir + "/a", []string{"echo one " + dir + "/ab ", "echo one " + dir + "/ac ", "echo one " + dir + "/ad/"}},
		{"echo " + dir + "/none", []string{}},
		{"echo ", []string{"echo " + base + "/f "}},
	} {
		if diff := cmp.Diff(tc.want, cliCompleter(tc.in)); diff != "" {
			t.Errorf("%q: completions (-want +got):\n%s", tc.in, diff)
		}
	}
}

// Tab with no text offered the files folder and each folder beside it whose name
// starts with the same text.
func TestCLICompleterFilesFolder(t *testing.T) {
	base := cliTFiles(t)
	cliTActive(t, cliTNamespace(t, "cli-completer-files"))
	cliTWrite(t, base, "in-files", "")
	if err := os.Mkdir(base+"-sibling", 0o755); err != nil {
		t.Fatal(err)
	}

	if diff := cmp.Diff([]string{"read " + base + "/in-files "}, cliCompleter("read ")); diff != "" {
		t.Errorf("completions (-want +got):\n%s", diff)
	}
}

// Tab removed "./" and "sub/../" from a path.
func TestCLICompleterKeepsFolder(t *testing.T) {
	cliTFiles(t)
	cliTActive(t, cliTNamespace(t, "cli-completer-folder"))
	dir := t.TempDir()
	t.Chdir(dir)
	cliTWrite(t, dir, "scr1", "")
	if err := os.Mkdir("sub", 0o755); err != nil {
		t.Fatal(err)
	}
	cliTWrite(t, dir, "sub/in", "")

	for _, tc := range []struct{ in, want string }{
		{"read ./scr", "read ./scr1 "},
		{"read ./sub/", "read ./sub/in "},
		{"read sub/../scr", "read sub/../scr1 "},
		{"read scr", "read scr1 "},
	} {
		if diff := cmp.Diff([]string{tc.want}, cliCompleter(tc.in)); diff != "" {
			t.Errorf("%q: completions (-want +got):\n%s", tc.in, diff)
		}
	}
}

// Tab completed a name with a space to a line that did not compile, and found
// nothing after a quote.
func TestCLICompleterQuotes(t *testing.T) {
	base := cliTFiles(t)
	cliTWrite(t, base, "mesh file", "")
	var err error
	if iom, err = iomeshage.New(base, &meshage.Node{}, "", false); err != nil {
		t.Fatal(err)
	}
	cliTActive(t, cliTNamespace(t, "cli-completer-quotes"))
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.Mkdir("a dir", 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"scr1", "my file", "myx", "a#b", "solo one", "a dir/in", "tab\tone", "bob's f"} {
		cliTWrite(t, dir, name, "")
	}

	for _, tc := range []struct {
		in   string
		want []string
	}{
		{"read solo", []string{`read "solo one" `}},
		{"read my", []string{`read "my file" `, `read "myx" `}},
		{`read "my`, []string{`read "my file" `, `read "myx" `}},
		{`read "my f`, []string{`read "my file" `}},
		{`read 'my f`, []string{`read "my file" `}},
		{`read my\`, []string{`read "my file" `, `read "myx" `}},
		{`read my\ f`, []string{`read "my file" `}},
		{`read "bob's`, []string{`read "bob's f" `}},
		{`read "file:mesh`, []string{`read "file:mesh file" `}},
		{`read "my `, []string{`read "my file" `}},
		{"read a#", []string{`read "a#b" `}},
		{"read a", []string{`read "a dir/"`, `read "a#b" `}},
		{`read "a dir/"`, []string{`read "a dir/in" `}},
		{`read "a dir/"i`, []string{`read "a dir/in" `}},
		{`read "tab\to`, []string{`read "tab\tone" `}},
		{`read "scr`, []string{`read "scr1" `}},
		{`read "`, []string{`read "` + base + `/mesh file" `}},
		{`read ""`, []string{`read "` + base + `/mesh file" `}},
		{`read '`, []string{`read "` + base + `/mesh file" `}},
		{`echo "x y" scr`, []string{`echo "x y" scr1 `}},
		{"vers", []string{"version "}},
	} {
		got := cliCompleter(tc.in)
		if diff := cmp.Diff(tc.want, got); diff != "" {
			t.Errorf("%s: completions (-want +got):\n%s", tc.in, diff)
		}
		for _, line := range got {
			if _, err := minicli.Compile(line); err != nil {
				t.Errorf("%s: the completion %s does not compile: %v", tc.in, line, err)
			}
		}
	}
}

// cliTSuggest returns the sorted suggestions of minicli.
func cliTSuggest(line string) []string {
	res := minicli.Suggest(line)
	slices.Sort(res)

	return res
}

func TestSuggestHosts(t *testing.T) {
	cliTMesh(t)
	cliTActive(t, cliTNamespace(t, "suggest-hosts"))

	for _, tc := range []struct {
		line string
		want []string
	}{
		{"vm kill ", []string{"all"}},
		{"vm kill x", []string{}},
		{"mesh send a", []string{"all"}},
		{"mesh send l", []string{}},
		{"mesh hangup ", []string{}},
		{"vm config schedule l", []string{"localhost"}},
		{"vm config schedule a", []string{}},
		{"mesh dial ", []string{}},
	} {
		if diff := cmp.Diff(tc.want, cliTSuggest(tc.line)); diff != "" {
			t.Errorf("%q: suggestions (-want +got):\n%s", tc.line, diff)
		}
	}
}

// Bug: the suggestions for "namespace x vm kill" were the VMs of the active namespace.
func TestSuggestNamespace(t *testing.T) {
	nsTRegistry(t)
	for i, name := range []string{"red", "blue"} {
		GetOrCreateNamespace(name).VMs.m[i] = nsTVM(i, name, "vm-"+name)
	}
	if err := SetNamespace("red"); err != nil {
		t.Fatal(err)
	}

	for line, want := range map[string]string{
		"vm kill vm-":                    "vm kill vm-red ",
		"namespace blue vm kill vm-":     "namespace blue vm kill vm-blue ",
		`namespace "blue" vm kill vm-`:   `namespace "blue" vm kill vm-blue `,
		`namespace "nosuch" vm kill vm-`: `namespace "nosuch" vm kill vm-red `,
		"namespace blu":                  "namespace blue ",
		// the prompt of "-attach -namespace red" adds the first one
		`namespace "red" namespace blue vm kill vm-`:    `namespace "red" namespace blue vm kill vm-blue `,
		`namespace "blue" namespace nosuch vm kill vm-`: `namespace "blue" namespace nosuch vm kill vm-red `,
	} {
		if diff := cmp.Diff([]string{want}, cliCompleter(line)); diff != "" {
			t.Errorf("%q: suggestions (-want +got):\n%s", line, diff)
		}
	}
	if diff := cmp.Diff([]string{"blue", "minimega", "red"}, ListNamespaces()); diff != "" {
		t.Errorf("namespaces (-want +got):\n%s", diff)
	}
}

func TestSuggestWrappers(t *testing.T) {
	cliTMesh(t)
	cliTActive(t, cliTNamespace(t, "suggest-wrappers"))

	vm, host := wrapVMSuggest(VM_ANY_STATE, true), wrapHostnameSuggest(true, false, true)
	for _, tc := range []struct {
		name string
		got  []string
		want []string
	}{
		{"vm", vm("", "vm", "a"), []string{"all"}},
		{"vm, not wild", wrapVMSuggest(VM_ANY_STATE, false)("", "vm", "a"), []string{}},
		{"vm, other placeholder", vm("", "name", "a"), nil},
		{"host", host("", "hostname", "a"), []string{"all"}},
		{"host, value placeholder", host("", "value", "a"), []string{"all"}},
		{"host, other placeholder", host("", "name", "a"), nil},
	} {
		if diff := cmp.Diff(tc.want, tc.got); diff != "" {
			t.Errorf("%s: suggestions (-want +got):\n%s", tc.name, diff)
		}
	}
}

// TestHostnameSuggestFlags uses a mesh with one node, whose name is "".
func TestHostnameSuggestFlags(t *testing.T) {
	cliTMesh(t)
	setTestHostname()

	for _, tc := range []struct {
		prefix              string
		local, direct, wild bool
		want                []string
	}{
		{"", false, false, false, []string{""}},
		{"", true, false, false, []string{"", "localhost"}},
		{"", false, false, true, []string{"", "all"}},
		{"", true, false, true, []string{"", "localhost", "all"}},
		{"", true, true, true, []string{}},
		{"lo", true, false, true, []string{"localhost"}},
		{"al", true, false, true, []string{"all"}},
		{"x", true, false, true, []string{}},
	} {
		got := cliHostnameSuggest(tc.prefix, tc.local, tc.direct, tc.wild)
		if diff := cmp.Diff(tc.want, got); diff != "" {
			t.Errorf("prefix %q, local %v, direct %v, wild %v: suggestions (-want +got):\n%s", tc.prefix, tc.local, tc.direct, tc.wild, diff)
		}
	}
}

// TestSuggestAttached checks that an attached minimega gets the suggestions
// from the server.
func TestSuggestAttached(t *testing.T) {
	dir := shortTempDir(t)
	ln, err := net.Listen("unix", filepath.Join(dir, "minimega"))
	if err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)

		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()

		var req miniclient.Request
		if err := json.NewDecoder(conn).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		if err := json.NewEncoder(conn).Encode(miniclient.Response{Suggest: []string{"server:" + req.Suggest}}); err != nil {
			t.Error(err)
		}
	}()
	t.Cleanup(func() {
		ln.Close()
		<-done
	})

	conn, err := miniclient.Dial(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })

	old := attached
	attached = conn
	t.Cleanup(func() { attached = old })

	if diff := cmp.Diff([]string{"server:mesh send x"}, minicli.Suggest("mesh send x")); diff != "" {
		t.Errorf("suggestions (-want +got):\n%s", diff)
	}
}

func TestShellCompletionScripts(t *testing.T) {
	var flags []string
	flag.VisitAll(func(f *flag.Flag) { flags = append(flags, f.Name) })
	slices.Sort(flags)

	// the text in each script that has the flags
	lists := map[string]*regexp.Regexp{
		"bash": regexp.MustCompile(`compgen -W "(-.*)" --`),
		"zsh":  regexp.MustCompile(`(?m)^    flags=\((.*)\)$`),
		"fish": regexp.MustCompile(`(?m)^complete -c minimega -n 'not __minimega_needs_suggest' -o (\S+) `),
	}

	for _, shell := range supportedShells {
		script, err := shellCompletion(shell)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(script, "%!") {
			t.Errorf("%s: the script has a format error", shell)
		}

		var got []string
		for _, m := range lists[shell].FindAllStringSubmatch(script, -1) {
			for _, f := range strings.Fields(m[1]) {
				got = append(got, strings.TrimPrefix(f, "-"))
			}
		}
		if diff := cmp.Diff(flags, got); diff != "" {
			t.Errorf("%s: flags (-want +got):\n%s", shell, diff)
		}
	}

	_, err := shellCompletion("tcsh")
	wantErr(t, err, `unsupported shell "tcsh" for -completion (supported: bash, zsh, fish)`)
}

func TestShellCompletionBashSyntax(t *testing.T) {
	testenv.RequireCommands(t, "bash")

	script, err := shellCompletion("bash")
	if err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command("bash", "-n")
	cmd.Stdin = strings.NewReader(script)
	if out, err := cmd.CombinedOutput(); err != nil || len(out) != 0 {
		t.Errorf("bash -n: %v\n%s", err, out)
	}
}
