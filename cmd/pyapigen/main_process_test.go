// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sandia-minimega/minimega/v2/internal/testenv"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
)

// mainEnv makes TestMainHelper run main in place of the tests.
const mainEnv = "MM_TEST_MAIN"

// TestMainHelper is the process that runMain starts: pyapigen with the arguments
// after "--". In a normal run it does nothing.
func TestMainHelper(t *testing.T) {
	if os.Getenv(mainEnv) != "1" {
		return
	}

	os.Args = append([]string{"pyapigen"}, os.Args[slices.Index(os.Args, "--")+1:]...)
	main()
	os.Exit(0)
}

// runMain runs main with args in the folder dir, and returns its output, its
// error output, and its exit status.
func runMain(t *testing.T, dir string, args ...string) (stdout, stderr string, status int) {
	t.Helper()

	cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestMainHelper$", "--"}, args...)...)
	cmd.Dir = dir
	// a race build waits 1 s before it exits
	cmd.Env = append(os.Environ(), mainEnv+"=1", "GORACE=atexit_sleep_ms=0")
	if cover := flag.Lookup("test.gocoverdir").Value.String(); cover != "" {
		cmd.Env = append(cmd.Env, "GOCOVERDIR="+cover)
	}
	var out, errs strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errs

	if err := cmd.Run(); err != nil && cmd.ProcessState == nil {
		t.Fatal(err)
	}

	return out.String(), errs.String(), cmd.ProcessState.ExitCode()
}

// bindingsScript calls the methods of the generated module, and compares the
// arguments of each one with the command that minimega gets.
const bindingsScript = `
import minimega


class Recorder(minimega.minimega):
    def __init__(self):
        pass

    def _run(self, *args):
        return ' '.join(str(a) for a in args if a is not None)


def refused(f, *args):
    try:
        f(*args)
    except ValueError as e:
        return str(e)
    raise AssertionError('no error')


mm = Recorder()
calls = {
    mm.vm_info(): 'vm info',
    mm.vm_info_summary(): 'vm info summary',
    mm.vm_launch('kvm', 'a'): 'vm launch kvm a',
    mm.vm_config_disk_path(): 'vm config disk-path',
    mm.vm_config_disk_path('/a'): 'vm config disk-path /a',
    mm.tap_create(5): 'tap create 5',
    mm.tap_create(5, bridge='br0'): 'tap create 5 br0',
    mm.tap_create(5, ip='10.0.0.1', bridge='br0'): 'tap create 5 br0 10.0.0.1',
    mm.clear_all(): 'clear all',
}
for got, want in calls.items():
    assert got == want, (got, want)

assert refused(mm.vm_launch, 'none', 'a') == 'invalid value for kvm_or_container'
assert refused(mm.tap_create, None) == 'invalid argument combination'
assert 'Shows the VMs.' in mm.vm_info.__doc__
assert 'the short help' in mm.clear_all.__doc__
for name in 'namespace_name', 'help', '_json', 'json':
    assert not hasattr(mm, name), name
`

// The module has a method for each command, which sends the command.
func TestMainBindings(t *testing.T) {
	testenv.RequireCommands(t, "python3")

	minicli.Reset()
	t.Cleanup(minicli.Reset)
	for _, h := range []*minicli.Handler{
		{HelpLong: "Shows the VMs.\n\tvm info", Patterns: []string{"vm info", "vm info <summary,>"}},
		{HelpShort: "launches", Patterns: []string{"vm launch <kvm,container> <name>"}},
		{HelpShort: "sets the disk", Patterns: []string{"vm config disk-path [path]"}},
		{HelpShort: "makes a tap", Patterns: []string{"tap create <vlan>", "tap create <vlan> <bridge> <ip>", "tap create <vlan> <bridge>"}},
		{HelpShort: "the short help", Patterns: []string{"clear all"}},
		{HelpShort: "written by hand", Patterns: []string{"namespace [name]", "namespace <name> (command)"}},
		{HelpShort: "not a command of the API", Patterns: []string{"help [command]..."}},
	} {
		h.Call = func(*minicli.Command, chan<- minicli.Responses) {}
		if err := minicli.Register(h); err != nil {
			t.Fatal(err)
		}
	}
	doc, err := minicli.Doc()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for name, text := range map[string]string{"doc.json": doc, "test_bindings.py": bindingsScript} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	bin := fakeMinimega(t, `[ "$*" = -cli ] && exec /bin/cat doc.json`)
	if stdout, stderr, status := runMain(t, dir, "-out", "minimega.py", bin); status != 0 {
		t.Fatalf("status %d, stdout %q, stderr %q", status, stdout, stderr)
	}

	cmd := exec.Command("python3", "-W", "error", "test_bindings.py")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Errorf("%v\n%s", err, out)
	}
}

func TestMainErrors(t *testing.T) {
	good := fakeMinimega(t, "echo '[]'")
	tests := []struct {
		name           string
		args           []string
		stdout, stderr string
	}{
		{"no program", nil, "USAGE: pyapigen path/to/minimega", "output file"},
		{"program that fails", []string{fakeMinimega(t, "echo 'no luck' >&2; exit 3")}, "", "exit status 3: no luck"},
		{"missing program", []string{"/none/minimega"}, "", "no such file or directory"},
		{"output folder", []string{"-out", "none/minimega.py", good}, "", "open none/minimega.py: no such file or directory"},
		{"full disk", []string{"-out", "/dev/full", good}, "", "no space left on device"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stdout, stderr, status := runMain(t, t.TempDir(), tt.args...)
			if status != 1 || !strings.Contains(stdout, tt.stdout) || !strings.Contains(stderr, tt.stderr) {
				t.Errorf("status %d, stdout %q, stderr %q, want 1, %q, %q", status, stdout, stderr, tt.stdout, tt.stderr)
			}
		})
	}
}
