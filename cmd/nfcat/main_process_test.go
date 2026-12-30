// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bytes"
	"errors"
	"flag"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// mainEnv makes TestMainHelper run main in place of the tests.
const mainEnv = "MM_TEST_MAIN"

// TestMainHelper is the process that runMain runs: main with the arguments
// after "--". In a normal run it does nothing.
func TestMainHelper(t *testing.T) {
	if os.Getenv(mainEnv) != "1" {
		return
	}

	os.Args = append([]string{"nfcat"}, os.Args[slices.Index(os.Args, "--")+1:]...)
	main()
	os.Exit(0)
}

// runMain runs nfcat with args and stdout to its end and returns the exit status and
// stderr.
func runMain(t *testing.T, stdout io.Writer, args ...string) (int, string) {
	t.Helper()

	cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestMainHelper$", "--"}, args...)...)
	// the race detector waits 1 s at the end of a process
	cmd.Env = append(os.Environ(), mainEnv+"=1", "GORACE=atexit_sleep_ms=0", "TZ=UTC")
	if dir := flag.Lookup("test.gocoverdir").Value.String(); dir != "" {
		cmd.Env = append(cmd.Env, "GOCOVERDIR="+dir)
	}
	var stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = stdout, &stderr

	err := cmd.Run()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatal(err)
	}

	return cmd.ProcessState.ExitCode(), stderr.String()
}

const capture = "testdata/ch12-run43276593818.nf.gz"

// Bug: nfcat ended with status 0 when it could not write its output.
func TestMainFullDisk(t *testing.T) {
	full, err := os.OpenFile("/dev/full", os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer full.Close()

	if status, _ := runMain(t, full, "-gunzip", capture); status != 1 {
		t.Errorf("exit status %d, want 1", status)
	}
}

// Bug: the errors and the usage were a part of the output, so "nfcat x > out" put them
// in the file.
func TestMainFiles(t *testing.T) {
	// a file that ends inside the gzip trailer still has all of its records
	b, err := os.ReadFile(capture)
	if err != nil {
		t.Fatal(err)
	}
	cut := filepath.Join(t.TempDir(), "cut.nf.gz")
	if err := os.WriteFile(cut, b[:len(b)-4], 0o644); err != nil {
		t.Fatal(err)
	}

	const records = "2026-11-12T18:32:41Z\t4.004s\t1\t10.0.1.10:0\t<->\t10.0.0.10:0\t5\t490\n" +
		"2026-11-12T18:32:41Z\t4.005s\t1\t10.0.0.10:0\t<->\t10.0.1.10:2048\t5\t490\n"

	for name, tc := range map[string]struct {
		args   []string
		status int
		stdout string // the start of stdout
		stderr string // the start of stderr
	}{
		"one file":       {[]string{"-gunzip", capture}, 0, records, ""},
		"a missing file": {[]string{"-gunzip", capture, "/nosuch"}, 1, records, "unable to read /nosuch: "},
		"a cut file":     {[]string{"-gunzip", cut}, 1, records, "unable to read " + cut + ": unexpected EOF\n"},
		"no -gunzip":     {[]string{capture}, 1, "", "unable to read " + capture + ": not a netflow v5 packet: "},
		"not compressed": {[]string{"-gunzip", os.Args[0]}, 1, "", "unable to read " + os.Args[0] + ": gzip: invalid header\n"},
		"no file":        {nil, 1, "", "USAGE: nfcat [OPTIONS] FILE...\n"},
	} {
		t.Run(name, func(t *testing.T) {
			var stdout bytes.Buffer
			status, stderr := runMain(t, &stdout, tc.args...)
			if got := stdout.String(); status != tc.status || !strings.HasPrefix(got, tc.stdout) || tc.stdout == "" && got != "" {
				t.Errorf("exit status %d, stdout %q, want %d and %q", status, got, tc.status, tc.stdout)
			}
			if !strings.HasPrefix(stderr, tc.stderr) || tc.stderr == "" && stderr != "" {
				t.Errorf("stderr %q, want %q", stderr, tc.stderr)
			}
			if strings.Contains(stdout.String(), "unable to read") {
				t.Error("the output contains the error")
			}
		})
	}
}
