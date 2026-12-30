// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"flag"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/miniplumber"
	"github.com/sandia-minimega/minimega/v2/internal/polltest"
)

// Environment variables that TestMainHelper reads.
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
	dialLimit = 1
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

// Bug: with the umask 0, each user of the guest could write to the base directory.
func TestMainFolderMode(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "miniccc")
	p := newProc(t, "-uuid", "a", "-family", "unix", "-parent", "/nosuch", "-path", dir)
	old := syscall.Umask(0)
	p.start(t)
	syscall.Umask(old)
	p.status(t)

	if fi, err := os.Stat(dir); err != nil || fi.Mode() != os.ModeDir|0755 {
		t.Errorf("folder = %v, %v, want the mode 0755", fi, err)
	}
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
		// Bug: these two reported a success, and they stopped without a UUID.
		{args: []string{"-tag", "a"}, status: 1, stderr: "invalid arguments: [a]"},
		{args: []string{"-tag", "a", "b"}, status: 1, stderr: "/miniccc: connect: no such file or directory"},
		{args: []string{"-pipe", "p"}, status: 1, stderr: "/miniccc: connect: no such file or directory"},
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

// One agent with the programs that connect to it, and its end by a signal.
func TestMainAgent(t *testing.T) {
	s := newCCServer(t)
	dir := filepath.Dir(s.sock)
	uuid := filepath.Join(dir, "uuid")
	if err := os.WriteFile(uuid, []byte(strings.ToUpper(agentUUID)+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	// a socket that an agent left behind
	if err := os.WriteFile(filepath.Join(dir, "miniccc"), nil, 0600); err != nil {
		t.Fatal(err)
	}

	agent := newProc(t, "-family", "unix", "-parent", s.sock, "-path", dir)
	agent.Env = append(agent.Env, mainUUIDEnv+"="+uuid)
	agent.start(t)
	s.connected(t)
	pidFile := filepath.Join(dir, "miniccc.pid")
	if got, err := os.ReadFile(pidFile); err != nil || string(got) != strconv.Itoa(agent.Process.Pid) {
		t.Errorf("pid file = %q, %v, want %v", got, err, agent.Process.Pid)
	}
	polltest.Until(t, "the command socket exists", func() bool {
		fi, err := os.Stat(filepath.Join(dir, "miniccc"))
		return err == nil && fi.Mode()&os.ModeSocket != 0
	})

	if tag := newProc(t, "-path", dir, "-tag", "k", "v").start(t); tag.status(t) != 0 {
		t.Errorf("-tag: %v, %v", tag.ProcessState, tag.stderr.String())
	}
	polltest.Until(t, "the server has the tag", func() bool { return s.vm.tag("k") == "v" })

	// -pipe writes its input to the pipe, and the lines of the pipe to stdout
	lines := s.plumber.NewReader("p")
	defer lines.Close()
	pipe := newProc(t, "-path", dir, "-pipe", "p")
	in, err := pipe.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	pipe.start(t)
	io.WriteString(in, "from the guest\n")
	select {
	case got := <-lines.C:
		if got != "from the guest\n" {
			t.Errorf("line = %q", got)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("no line from -pipe")
	}
	lines.Close()
	s.plumber.Write("p", "from the host\n")
	polltest.Until(t, "-pipe prints the line", func() bool { return strings.HasSuffix(pipe.stdout.String(), "from the host\n") })
	in.Close()
	if pipe.status(t) != 0 {
		t.Errorf("-pipe: %v, %v", pipe.ProcessState, pipe.stderr.String())
	}

	// the agent ends the pipes that are still open
	open := newProc(t, "-path", dir, "-pipe", "p2")
	if _, err := open.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	open.start(t)
	polltest.UntilWithin(t, "the second pipe is open", 30*time.Second, func() bool {
		return slices.ContainsFunc(s.plumber.Pipes(), func(p *miniplumber.Pipe) bool { return p.Name() == "p2" && p.NumReaders() == 1 })
	})
	agent.Process.Signal(syscall.SIGTERM)
	if agent.status(t) != 0 || open.status(t) != 0 {
		t.Errorf("after SIGTERM: agent %v, -pipe %v %v", agent.ProcessState, open.ProcessState, open.stderr.String())
	}
	if _, err := os.Stat(pidFile); !os.IsNotExist(err) {
		t.Errorf("pid file after the end: %v", err)
	}
	if got := agent.stderr.String(); got != "" {
		t.Errorf("stderr of the agent: %v", got)
	}
}

// The agent replaces its binary and runs the new one with the same arguments
// and the same PID.
func TestMainUpdate(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "miniccc")
	for name, data := range map[string]string{path: "old", updateTempPath(path): "#!/bin/sh\necho new $$ \"$@\"\n"} {
		if err := os.WriteFile(name, []byte(data), 0700); err != nil {
			t.Fatal(err)
		}
	}

	p := newProc(t, "-uuid", "a")
	p.Env = append(p.Env, mainUpdateEnv+"="+path)
	p.start(t)
	if got, want := p.status(t), 0; got != want {
		t.Errorf("exit status %v, want %v: %v", got, want, p.stderr.String())
	}
	if got, want := p.stdout.String(), "new "+strconv.Itoa(p.Process.Pid)+" -uuid a\n"; got != want {
		t.Errorf("stdout = %q, want %q", got, want)
	}
	if got, err := os.ReadFile(updateBackupPath(path)); err != nil || string(got) != "old" {
		t.Errorf("backup = %q, %v, want the old binary", got, err)
	}
}

// -pipe has the exit status 1 when its input or output fails.
func TestMainPipeErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		answer []byte // of the agent
		stdin  io.Reader
		stdout string
		stderr string
	}{
		"bad answer":  {answer: []byte("\x07garbage"), stderr: "local command gob decode: "},
		"long line":   {stdin: strings.NewReader(strings.Repeat("a", TOKEN_MAX+1)), stderr: "read: bufio.Scanner: token too long"},
		"full output": {answer: gobs("line\n"), stdout: "/dev/full", stderr: "write: write /dev/stdout: no space left on device"},
	} {
		t.Run(name, func(t *testing.T) {
			dir, err := os.MkdirTemp("", "ccc")
			if err != nil {
				t.Fatal(err)
			}
			defer os.RemoveAll(dir)
			l, err := net.Listen("unix", filepath.Join(dir, "miniccc"))
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()
			go func() {
				conn, err := l.Accept()
				if err != nil {
					return
				}
				conn.Write(tc.answer)
				io.Copy(io.Discard, conn)
				conn.Close()
			}()

			p := newProc(t, "-path", dir, "-pipe", "p")
			if p.Stdin = tc.stdin; tc.stdin == nil {
				in, err := p.StdinPipe()
				if err != nil {
					t.Fatal(err)
				}
				defer in.Close()
			}
			if tc.stdout != "" {
				out, err := os.OpenFile(tc.stdout, os.O_WRONLY, 0)
				if err != nil {
					t.Fatal(err)
				}
				defer out.Close()
				p.Stdout = out
			}
			p.start(t)
			if got := p.status(t); got != 1 || !strings.Contains(p.stderr.String(), tc.stderr) {
				t.Errorf("exit status %d, stderr %.300q, want 1 and %q", got, p.stderr.String(), tc.stderr)
			}
		})
	}
}

// An agent that cannot listen for -tag and -pipe ends.
func TestMainSocketError(t *testing.T) {
	s := newCCServer(t)
	dir := filepath.Join(t.TempDir(), strings.Repeat("a", 108))
	p := newProc(t, "-uuid", agentUUID, "-family", "unix", "-parent", s.sock, "-path", dir).start(t)
	if got, want := p.status(t), dir+"/miniccc: bind: invalid argument"; got != 1 || !strings.Contains(p.stderr.String(), want) {
		t.Errorf("exit status %d, stderr %.300q, want 1 and %q", got, p.stderr.String(), want)
	}
}
