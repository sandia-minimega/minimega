// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package harness

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
)

// PingOK and PingLost are the summaries of a ping with all replies and with
// none.
const (
	PingOK   = ", 0% packet loss"
	PingLost = ", 100% packet loss"
)

// Script is an example script from the documentation, and what it prints.
type Script struct {
	// path of the script on the test host. minimega reads a .mm script; a .py
	// script runs in the minimega container with the image's Python bindings
	Path string
	// namespace to run the script in, for a script that names none
	Namespace string
	// commands to run before the script
	Before []string
	// text that the output of the script must contain
	Want []string
	// regular expressions that the output of the script must match
	Match []string
	// smallest number of pings in the output that got all replies
	Pings int
	// commands to run when the test ends, before the namespaces are cleared
	After []string
	// namespaces to clear when the test ends
	Clear []string
}

// RunScript runs a script as a reader would and returns what it printed. A
// command error, which it also returns, or missing output fails the test.
func RunScript(t testing.TB, s Script) (string, error) {
	t.Helper()

	ext := filepath.Ext(s.Path)
	name := strings.TrimSuffix(filepath.Base(s.Path), ext)

	// the script runs in the container, which mounts the files directory at the
	// same path
	data, err := os.ReadFile(s.Path)
	if err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(MMFiles, "docs-"+name+ext)
	if err := os.WriteFile(script, data, 0644); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		os.Remove(script)

		if t.Failed() {
			for _, ns := range s.Clear {
				showVMs(t, ns)
			}
		}
		for _, cmd := range s.After {
			Raw(cmd)
		}
		for _, ns := range s.Clear {
			// no error check: a script can end before it makes the namespace
			Raw("clear namespace " + ns)
		}
	})

	for _, cmd := range s.Before {
		if _, err := Raw(cmd); err != nil {
			t.Fatal(err)
		}
	}

	start := time.Now()
	text, err := readScript(t, script, s.Namespace)
	t.Logf("%v ran for %v", filepath.Base(s.Path), time.Since(start).Round(time.Second))

	// keep what the script printed
	printed, _ := Artifact(t, "docs-"+name+".txt")
	if werr := os.WriteFile(printed, []byte(text), 0644); werr == nil {
		Keep(t, printed)
	}

	for _, want := range s.Want {
		if !strings.Contains(text, want) {
			t.Errorf("the output of %v does not contain %q", name, want)
		}
	}
	for _, re := range s.Match {
		if !regexp.MustCompile(re).MatchString(text) {
			t.Errorf("the output of %v does not match %v", name, re)
		}
	}
	if got := strings.Count(text, PingOK); got < s.Pings {
		t.Errorf("the output of %v shows %d pings with all replies, want %d", name, got, s.Pings)
	}
	if err != nil {
		t.Errorf("%v", err)
	}

	return text, err
}

// readScript runs a script in the files directory and returns what it printed.
func readScript(t testing.TB, script, namespace string) (string, error) {
	t.Helper()

	if filepath.Ext(script) == ".py" {
		out, err := InContainer(t, "env", "PYTHONPATH=/opt/minimega/lib", "python3", script)
		if err != nil {
			err = fmt.Errorf("%v: %w: %v", filepath.Base(script), err, out)
		}
		return out, err
	}

	cmd := "read " + script
	if namespace != "" {
		cmd = "namespace " + namespace + " " + cmd
	}
	resps, err := Raw(cmd)
	return Output(resps), err
}

// showVMs logs the VMs of a namespace, and keeps a screenshot of each KVM VM
// that runs.
func showVMs(t testing.TB, ns string) {
	t.Helper()

	resps, _ := Raw(".columns name,type,state,cc_active,ip,vlan,tags namespace " + ns + " vm info")
	t.Logf("VMs in namespace %v:\n%v", ns, Output(resps))

	for _, vm := range ToRows(resps) {
		if vm["type"] != "kvm" || vm["state"] != "RUNNING" {
			continue
		}
		file, path := Artifact(t, "failed-"+ns+"-"+vm["name"]+".png")
		if _, err := Raw("namespace " + ns + " vm screenshot " + vm["name"] + " file " + path); err != nil {
			t.Logf("%v", err)
			continue
		}
		Keep(t, file)
	}
}

// Output renders the response of each command of a script separately, since
// different commands have different columns.
func Output(resps minicli.Responses) string {
	var b strings.Builder

	for _, r := range resps {
		switch {
		case r.Error != "":
			b.WriteString("error: " + r.Error + "\n\n")
		case len(r.Header) > 0:
			b.WriteString(strings.Join(r.Header, " | ") + "\n")
			for _, row := range r.Tabular {
				b.WriteString(strings.Join(row, " | ") + "\n")
			}
			b.WriteString("\n")
		case r.Response != "":
			b.WriteString(strings.TrimRight(r.Response, "\n") + "\n\n")
		}
	}

	return b.String()
}

// InNamespace makes ns the namespace of the helpers in this package until the
// end of the test.
func InNamespace(t testing.TB, ns string) {
	old := Namespace
	Namespace = ns
	t.Cleanup(func() { Namespace = old })
}
