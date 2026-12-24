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
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
)

// Variables for TestMainHelper. mainEnv makes it run main in place of the
// tests. mainUUIDEnv is the file with the UUID of the VM. mainUpdateEnv is a
// binary that the process updates and starts in place of main.
const (
	mainEnv       = "MINICCC_TEST_MAIN"
	mainUUIDEnv   = "MINICCC_TEST_UUID"
	mainUpdateEnv = "MINICCC_TEST_UPDATE"
)

// TestMainHelper is the process that newProc returns: miniccc with the
// arguments after "--". It dials one time. In a normal run it does nothing.
func TestMainHelper(t *testing.T) {
	if os.Getenv(mainEnv) != "1" {
		return
	}

	linuxUUIDPaths = []string{os.Getenv(mainUUIDEnv)}
	Retries, RetryInterval = 1, 0
	os.Args = append(os.Args[:1], os.Args[slices.Index(os.Args, "--")+1:]...)
	if path := os.Getenv(mainUpdateEnv); path != "" {
		t.Fatal(restartUpdated(path, updateTempPath(path)))
	}
	main()
	os.Exit(0)
}

// proc is a process that runs main.
type proc struct {
	*exec.Cmd
	stdout, stderr safeBuffer
	exited         chan struct{}
}

// newProc returns a process, not started, that runs main with args.
func newProc(t *testing.T, args ...string) *proc {
	t.Helper()

	p := &proc{exited: make(chan struct{})}
	p.Cmd = exec.Command(os.Args[0], append([]string{"-test.run=^TestMainHelper$", "--"}, args...)...)
	p.Env = append(os.Environ(), mainEnv+"=1", mainUUIDEnv+"=/nosuch/uuid")
	// the counters of the process go to the coverage of this test
	if dir := flag.Lookup("test.gocoverdir").Value.String(); dir != "" {
		p.Env = append(p.Env, "GOCOVERDIR="+dir)
	}
	p.Stdout, p.Stderr = &p.stdout, &p.stderr
	return p
}

// start starts p and kills it when the test ends.
func (p *proc) start(t *testing.T) *proc {
	t.Helper()

	if err := p.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		defer close(p.exited)
		p.Wait()
	}()
	t.Cleanup(func() {
		p.Process.Kill()
		<-p.exited
	})
	return p
}

// status waits for the end of p and returns its exit status.
func (p *proc) status(t *testing.T) int {
	t.Helper()

	polltest.UntilWithin(t, "miniccc ends", 30*time.Second, func() bool {
		select {
		case <-p.exited:
			return true
		default:
			return false
		}
	})
	return p.ProcessState.ExitCode()
}

func TestMainOneShot(t *testing.T) {
	noPID := t.TempDir()
	if err := os.Mkdir(filepath.Join(noPID, "miniccc.pid"), 0700); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		args   []string
		status int
		stdout string // the start of stdout
		stderr string // a part of stderr
	}{
		{args: []string{"-version"}, stdout: "miniccc "},
		{args: []string{"-h"}, stdout: "miniccc, Copyright (2014) Sandia Corporation.", stderr: "-serial"},
		{args: []string{"-parent", "h"}, status: 1, stderr: "unable to get UUID: no usable VM UUID source (/nosuch/uuid: open /nosuch/uuid: no such file or directory)"},
		{args: []string{"-uuid", "a", "-path", "/dev/null/x"}, status: 1, stderr: "mkdir base path: mkdir /dev/null: not a directory"},
		{args: []string{"-uuid", "a", "-path", noPID}, status: 1, stderr: "write pid failed: open " + noPID + "/miniccc.pid: is a directory"},
		{args: []string{"-uuid", "a", "-family", "x"}, status: 1, stderr: "invalid ron dial network family: x"},
		{args: []string{"-uuid", "a", "-family", "unix", "-parent", "/nosuch"}, status: 1, stderr: "unable to connect: dial unix /nosuch: connect: no such file or directory"},
		// the serial port gives the identity, so the UUID is not an error
		{args: []string{"-serial", "/nosuch"}, status: 1, stderr: "unable to connect: dialing serial port: open /nosuch: no such file or directory"},
		// Bug: these reported a success.
		{args: []string{"-uuid", "a", "-tag", "a"}, status: 1, stderr: "invalid arguments: [a]"},
		{args: []string{"-uuid", "a", "-tag", "a", "b"}, status: 1, stderr: "/miniccc: connect: no such file or directory"},
		{args: []string{"-uuid", "a", "-pipe", "p"}, status: 1, stderr: "/miniccc: connect: no such file or directory"},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			if !slices.Contains(tc.args, "-path") {
				tc.args = append([]string{"-path", t.TempDir()}, tc.args...)
			}
			p := newProc(t, tc.args...).start(t)
			if got := p.status(t); got != tc.status {
				t.Errorf("exit status %d, want %d", got, tc.status)
			}
			if got := p.stdout.String(); !strings.HasPrefix(got, tc.stdout) || tc.stdout == "" && got != "" {
				t.Errorf("stdout = %.200q, want %q first", got, tc.stdout)
			}
			if got := p.stderr.String(); !strings.Contains(got, tc.stderr) || tc.stderr == "" && got != "" {
				t.Errorf("stderr = %.300q, want %q", got, tc.stderr)
			}
		})
	}
}
