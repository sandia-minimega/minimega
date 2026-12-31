// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"encoding/json"
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
)

// mainEnv makes TestMainHelper run main in place of the tests.
const mainEnv = "MM_TEST_MAIN"

// TestMainHelper is the process that runMain starts: apigen with the arguments
// after "--". In a normal run it does nothing.
func TestMainHelper(t *testing.T) {
	if os.Getenv(mainEnv) != "1" {
		return
	}

	os.Args = append([]string{"apigen"}, os.Args[slices.Index(os.Args, "--")+1:]...)
	main()
	os.Exit(0)
}

// mainCommand returns a command that runs main with args in the folder dir.
func mainCommand(dir string, args ...string) *exec.Cmd {
	cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestMainHelper$", "--"}, args...)...)
	cmd.Dir = dir
	// a race build waits 1 s before it exits
	cmd.Env = append(os.Environ(), mainEnv+"=1", "GORACE=atexit_sleep_ms=0")
	if cover := flag.Lookup("test.gocoverdir").Value.String(); cover != "" {
		cmd.Env = append(cmd.Env, "GOCOVERDIR="+cover)
	}

	return cmd
}

// runMain runs main with args in the folder dir, and returns its output, its
// error output, and its exit status.
func runMain(t *testing.T, dir string, args ...string) (stdout, stderr string, status int) {
	t.Helper()

	cmd := mainCommand(dir, args...)
	var out, errs strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errs

	if err := cmd.Run(); err != nil && cmd.ProcessState == nil {
		t.Fatal(err)
	}

	return out.String(), errs.String(), cmd.ProcessState.ExitCode()
}

// writeFile writes a file in dir and returns its path.
func writeFile(t *testing.T, dir, name, text string) string {
	t.Helper()

	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(text), 0o755); err != nil {
		t.Fatal(err)
	}

	return path
}

func TestMainPage(t *testing.T) {
	dir := t.TempDir()
	doc, err := json.Marshal([]*minicli.Handler{{SharedPrefix: "vm info"}, {SharedPrefix: "host"}})
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, dir, "doc.json", string(doc))
	bin := writeFile(t, dir, "bin", `#!/bin/sh
[ "$*" = -cli ] && exec /bin/cat doc.json`)
	tmpl := writeFile(t, dir, "api.template", `{{range $name, $handlers := .Sections}}[{{$name}}]{{range $handlers}} {{.SharedPrefix}}{{end}} {{end}}`)

	stdout, stderr, status := runMain(t, dir, "-bin", bin, "-template", tmpl, "-sections", "vm")
	if status != 0 || stdout != "[] host [vm] vm info \n" || stderr != "" {
		t.Errorf("status %d, stdout %q, stderr %q, want the two handlers", status, stdout, stderr)
	}
}

// Bug: when apigen could not write its page, as on a full disk, its exit status
// was 0.
func TestMainWriteError(t *testing.T) {
	dir := t.TempDir()
	bin := writeFile(t, dir, "bin", "#!/bin/sh\necho '[]'")
	page, err := os.Open(writeFile(t, dir, "page", "")) // only for reading
	if err != nil {
		t.Fatal(err)
	}
	defer page.Close()

	cmd := mainCommand(dir, "-bin", bin, "-template", writeFile(t, dir, "t", "text"))
	var stderr strings.Builder
	cmd.Stdout, cmd.Stderr = page, &stderr
	if err := cmd.Run(); cmd.ProcessState.ExitCode() != 1 || !strings.Contains(stderr.String(), "bad file descriptor") {
		t.Errorf("error %v, stderr %q, want exit status 1 and the reason", err, stderr.String())
	}
}

func TestMainErrors(t *testing.T) {
	dir := t.TempDir()
	good := writeFile(t, dir, "good", "#!/bin/sh\necho '[]'")
	bad := writeFile(t, dir, "bad", "#!/bin/sh\necho 'no luck' >&2; exit 3")
	text := writeFile(t, dir, "text", "#!/bin/sh\necho usage")
	tests := []struct {
		name string
		args []string
		want string
	}{
		{"no program", []string{"-template", "t"}, "must specify binary"},
		{"no template", []string{"-bin", good}, "must specify template"},
		{"program that fails", []string{"-bin", bad, "-template", "t"}, "error running `minimega -cli`: exit status 3: no luck"},
		{"no JSON", []string{"-bin", text, "-template", "t"}, "invalid character 'u'"},
		{"missing template", []string{"-bin", good, "-template", "none"}, "open none: no such file or directory"},
		{"bad template", []string{"-bin", good, "-template", writeFile(t, dir, "t", "{{.None}}")}, "can't evaluate field None"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stdout, stderr, status := runMain(t, dir, tt.args...)
			if status != 1 || stdout != "" || !strings.Contains(stderr, tt.want) {
				t.Errorf("status %d, stdout %q, stderr %q, want 1 and %q", status, stdout, stderr, tt.want)
			}
		})
	}
}
