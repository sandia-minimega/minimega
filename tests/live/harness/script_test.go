// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package harness

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
)

// scriptTB is a testing.TB that records the errors, the log, and the cleanups
// of RunScript.
type scriptTB struct {
	testing.TB
	errs     []string
	log      string
	cleanups []func()
}

func (s *scriptTB) Helper()           {}
func (s *scriptTB) Failed() bool      { return len(s.errs) > 0 }
func (s *scriptTB) Cleanup(fn func()) { s.cleanups = append(s.cleanups, fn) }
func (s *scriptTB) Errorf(format string, args ...any) {
	s.errs = append(s.errs, fmt.Sprintf(format, args...))
}
func (s *scriptTB) Logf(format string, args ...any) { s.log += fmt.Sprintf(format, args...) + "\n" }

// end runs the cleanups, as the end of a test does.
func (s *scriptTB) end() {
	for i := len(s.cleanups) - 1; i >= 0; i-- {
		s.cleanups[i]()
	}
}

// RunScript reads the script in its namespace, checks and keeps the output, and
// clears what the script made. Only a failed test shows the VMs.
func TestRunScript(t *testing.T) {
	const list = ".columns name,type,state,cc_active,ip,vlan,tags namespace guide vm info"

	for _, tc := range []struct {
		name     string
		failed   bool // a command of the script returns an error
		want     []string
		match    []string
		pings    int
		wantErrs []string
	}{
		{name: "pass", want: []string{"a | RUNNING"}, match: []string{`(?m)^a \| R\w+$`}, pings: 1},
		{name: "missing output", want: []string{"a | QUIT"}, match: []string{`(?m)^a \| Q\w+$`}, pings: 2, wantErrs: []string{
			`the output of example does not contain "a | QUIT"`,
			`the output of example does not match (?m)^a \| Q\w+$`,
			"the output of example shows 1 pings with all replies, want 2",
		}},
		{name: "command fails", failed: true, wantErrs: []string{"h1: no such VM"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := startModel(t)
			kept := t.TempDir()
			setVar(t, &artifactDir, kept)

			path := filepath.Join(t.TempDir(), "example.mm")
			if err := os.WriteFile(path, []byte("vm info\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(MMFiles, 0o755); err != nil {
				t.Fatal(err)
			}
			staged := filepath.Join(MMFiles, "docs-example.mm")

			read := "namespace guide read " + staged
			m.answer = func(cmd string) minicli.Responses {
				switch {
				case cmd == read:
					if data, err := os.ReadFile(staged); err != nil || string(data) != "vm info\n" {
						t.Errorf("the staged script is %q, %v", data, err)
					}
					resps := minicli.Responses{
						{Host: "h1", Header: []string{"name", "state"}, Tabular: [][]string{{"a", "RUNNING"}}},
						{Host: "h1", Response: "3 received, 0% packet loss\n"},
					}
					if tc.failed {
						resps = append(resps, &minicli.Response{Host: "h1", Error: "no such VM"})
					}
					return resps
				case cmd == list:
					return minicli.Responses{{Host: "h1", Header: []string{"name", "type", "state"}, Tabular: [][]string{
						{"a", "kvm", "RUNNING"}, {"b", "kvm", "QUIT"}, {"c", "container", "RUNNING"},
					}}}
				case strings.Contains(cmd, " vm screenshot "):
					file := cmd[strings.LastIndex(cmd, " ")+1:]
					if err := os.WriteFile(file, []byte("png"), 0o644); err != nil {
						t.Error(err)
					}
				}
				return minicli.Responses{{Host: "h1"}}
			}

			tb := &scriptTB{TB: t}
			text, err := RunScript(tb, Script{
				Path: path, Namespace: "guide", Before: []string{"echo before"}, Want: tc.want, Match: tc.match, Pings: tc.pings,
				After: []string{"dnsmasq kill all"}, Clear: []string{"guide", "other"},
			})
			if (err != nil) != tc.failed {
				t.Errorf("RunScript returned the error %v, want one: %v", err, tc.failed)
			}
			if !strings.HasPrefix(text, "name | state\na | RUNNING\n\n3 received, 0% packet loss\n") {
				t.Errorf("RunScript = %q", text)
			}
			if data, err := os.ReadFile(filepath.Join(kept, "docs-example.txt")); err != nil || string(data) != text {
				t.Errorf("the kept output is %q, %v, want %q", data, err, text)
			}
			if len(tb.errs) != len(tc.wantErrs) {
				t.Errorf("errors %q, want %q", tb.errs, tc.wantErrs)
			}
			for i, want := range tc.wantErrs {
				if i < len(tb.errs) && !strings.Contains(tb.errs[i], want) {
					t.Errorf("error %q, want %q", tb.errs[i], want)
				}
			}

			tb.end()

			shot := filepath.Join(MMFiles, "live", "artifacts", "failed-guide-a.png")
			lines := []string{"echo before", read}
			if len(tc.wantErrs) > 0 {
				lines = append(lines, list, "namespace guide vm screenshot a file "+shot, strings.Replace(list, "guide", "other", 1))
				if !strings.Contains(tb.log, "VMs in namespace guide:\nname | type | state\na | kvm | RUNNING\n") {
					t.Errorf("the log has no list of the VMs:\n%v", tb.log)
				}
				if _, err := os.Stat(filepath.Join(kept, "failed-guide-a.png")); err != nil {
					t.Error(err)
				}
			}
			lines = append(lines, "dnsmasq kill all", "clear namespace guide", "clear namespace other")
			if diff := cmp.Diff(lines, m.lines); diff != "" {
				t.Errorf("command lines (-want +got):\n%s", diff)
			}
			if _, err := os.Stat(staged); !os.IsNotExist(err) {
				t.Errorf("the staged script is still there: %v", err)
			}
		})
	}
}

// A command before the script that fails stops the test, and the script does not
// run.
func TestRunScriptBefore(t *testing.T) {
	m := startModel(t)
	if err := os.MkdirAll(MMFiles, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "example.mm")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	m.answer = func(string) minicli.Responses { return minicli.Responses{{Host: "h1", Error: "no such tap"}} }

	got := failure(t, func(tb testing.TB) { RunScript(tb, Script{Path: path, Before: []string{"tap delete x"}}) })
	if !strings.Contains(got, "no such tap") {
		t.Errorf("failure %q, want the error of the command", got)
	}
	if diff := cmp.Diff([]string{"tap delete x"}, m.lines); diff != "" {
		t.Errorf("command lines (-want +got):\n%s", diff)
	}
}

// A Python script runs in the container with the bindings of the image, with a
// script in place of docker.
func TestRunScriptPython(t *testing.T) {
	bin := t.TempDir()
	docker := "#!/bin/sh\necho \"$@\"\ncase \"$*\" in *bad.py) exit 1 ;; esac\n"
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(docker), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	setVar(t, &container, "mm1")

	startModel(t)
	setVar(t, &artifactDir, t.TempDir())
	if err := os.MkdirAll(MMFiles, 0o755); err != nil {
		t.Fatal(err)
	}

	for name, fails := range map[string]bool{"good.py": false, "bad.py": true} {
		path := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(path, nil, 0o644); err != nil {
			t.Fatal(err)
		}

		tb := &scriptTB{TB: t}
		want := "exec mm1 env PYTHONPATH=/opt/minimega/lib python3 " + filepath.Join(MMFiles, "docs-"+name) + "\n"
		if got, err := RunScript(tb, Script{Path: path}); got != want || (err != nil) != fails || tb.Failed() != fails {
			t.Errorf("RunScript(%v) = %q, %v with the errors %q, want %q and an error: %v", name, got, err, tb.errs, want, fails)
		}
		tb.end()
	}
}

// The helpers use the namespace until the end of the test.
func TestInNamespace(t *testing.T) {
	m := startModel(t)
	m.answer = func(string) minicli.Responses { return minicli.Responses{{Host: "h1"}} }

	t.Run("inner", func(t *testing.T) {
		InNamespace(t, "guide")
		if _, err := Run("echo x"); err != nil {
			t.Error(err)
		}
	})
	if _, err := Run("echo y"); err != nil {
		t.Error(err)
	}

	if diff := cmp.Diff([]string{"namespace guide echo x", "namespace live echo y"}, m.lines); diff != "" {
		t.Errorf("command lines (-want +got):\n%s", diff)
	}
}
