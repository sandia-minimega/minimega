// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// sysTLogs gives the test no log state, a mesh with no peers, and a namespace.
// The cleanup restores the state and the logger stderr of the test binary.
func sysTLogs(t *testing.T) *Namespace {
	t.Helper()

	ns := cliTNamespace(t, "sys-log")
	cliTMesh(t)

	level, file, ring, node := logLevel, logFile, logRing, logMeshNode
	logLevel, logFile, logRing, logMeshNode = log.WARN, nil, nil, ""
	t.Cleanup(func() {
		runCmdOK(t, ns, "clear log")
		logLevel, logFile, logRing, logMeshNode = level, file, ring, node
		log.Init()
	})

	return ns
}

func TestLogCommands(t *testing.T) {
	ns := sysTLogs(t)
	dir := t.TempDir()
	file, other := filepath.Join(dir, "new", "a.log"), filepath.Join(dir, "b.log")
	blocked := cliTWrite(t, dir, "blocked", "")

	for _, tc := range []struct{ cmd, want, err string }{
		{"log stderr", "true", ""},
		{"log stderr false", "", ""},
		{"log stderr", "false", ""},
		{"log stderr true", "", ""},
		{"log stderr", "true", ""},
		{"clear log stderr", "", ""},
		{"log stderr", "false", ""},

		{"log file", "", ""},
		{"log file " + file, "", ""},
		{"log file", file, ""},
		{"log file " + other, "", ""},
		{"log file", other, ""},
		{"log file " + dir, "", "is a directory"},
		{"log file " + blocked + "/x/y", "", "not a directory"},
		// Bug: a file that did not open ended the file logging.
		{"log file", other, ""},
		{"clear log file", "", ""},
		{"log file", "", ""},

		{"log mesh", "mesh logging disabled", ""},
		{"log mesh gone", "", "node gone not in mesh"},

		{"log ring", "", "cannot dump log ring, not enabled"},
		{"log ring x", "", `strconv.Atoi: parsing "x": invalid syntax`},
		{"log ring 0", "", "invalid log ring size: 0"},
		{"log ring -1", "", "invalid log ring size: -1"},
		{"log ring 5", "", ""},
		{"log ring", "", ""},
		{"clear log ring", "", ""},
		{"log ring", "", "cannot dump log ring, not enabled"},

		{"log syslog remote tcp 127.0.0.1:x", "", "x"},
	} {
		r := runCmd(t, ns, tc.cmd)[0]
		if tc.want != r.Response || (r.Error == "") != (tc.err == "") || !strings.Contains(r.Error, tc.err) {
			t.Errorf("%q: response %q, error %q; want %q, %q", tc.cmd, r.Response, r.Error, tc.want, tc.err)
		}
	}
}

// Bug: after an error of Close, each later "log file" and "clear log" failed.
func TestLogFileCloseError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x")
	for _, cmd := range []string{"log file " + path, "clear log file"} {
		t.Run(strings.ReplaceAll(cmd, path, "F"), func(t *testing.T) {
			ns := sysTLogs(t)
			f, err := os.Create(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
			logFile = f

			if got, want := runCmdErr(t, ns, cmd), "file already closed"; !strings.Contains(got, want) {
				t.Errorf("error %q, want %q", got, want)
			}
			runCmdOK(t, ns, cmd)
		})
	}
}
