// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"
	"flag"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// mainEnv makes TestMainHelper run main in place of the tests. With the value
// "nohost", main finds no host name.
const mainEnv = "MM_TEST_MAIN"

// mainWait bounds the start and the end of a process that runs main.
const mainWait = 30 * time.Second

// TestMainHelper is the process that newProcess returns: rond with the arguments
// after "--". In a normal run it does nothing.
func TestMainHelper(t *testing.T) {
	mode := os.Getenv(mainEnv)
	if mode == "" {
		return
	}
	if mode == "nohost" {
		getHostname = func() (string, error) { return "", errors.New("no host name") }
	}

	// main adds its own loggers
	log.DelLogger("stderr")
	os.Args = append([]string{"rond"}, os.Args[slices.Index(os.Args, "--")+1:]...)
	main()
	os.Exit(0)
}

// output collects the output of a process.
type output struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (o *output) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()

	return o.buf.Write(p)
}

func (o *output) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()

	return o.buf.String()
}

// process is a process that runs main.
type process struct {
	cmd            *exec.Cmd
	stdout, stderr output
	exited         chan struct{}
}

// startRond starts rond with a port that the kernel picks.
func startRond(t *testing.T, mode, stdin string, args ...string) *process {
	t.Helper()

	p := &process{exited: make(chan struct{})}
	p.cmd = exec.Command(os.Args[0], append([]string{"-test.run=^TestMainHelper$", "--", "-port", "0"}, args...)...)
	// a race build sleeps 1 s at its end
	p.cmd.Env = append([]string{"GORACE=atexit_sleep_ms=0"}, os.Environ()...)
	p.cmd.Env = append(p.cmd.Env, mainEnv+"="+mode, "TERM=dumb")
	if dir := flag.Lookup("test.gocoverdir").Value.String(); dir != "" {
		p.cmd.Env = append(p.cmd.Env, "GOCOVERDIR="+dir)
	}
	p.cmd.Stdin = strings.NewReader(stdin)
	p.cmd.Stdout, p.cmd.Stderr = &p.stdout, &p.stderr

	if err := p.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		defer close(p.exited)
		p.cmd.Wait()
	}()
	t.Cleanup(func() {
		p.cmd.Process.Kill()
		<-p.exited
	})

	return p
}

// wait waits for the end of p and returns its exit status.
func (p *process) wait(t *testing.T) int {
	t.Helper()

	polltest.UntilWithin(t, "rond ends", mainWait, func() bool {
		select {
		case <-p.exited:
			return true
		default:
			return false
		}
	})

	return p.cmd.ProcessState.ExitCode()
}

func TestMainErrors(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name, mode string
		args       []string
		want       string
	}{
		{"no server", "1", []string{"-path", dir, "-e", "clients"}, "unable to dial: dial unix " + dir + "/rond: connect: no such file or directory"},
		{"path", "1", []string{"-path", file}, "unable to create server: mkdir " + file + ": not a directory"},
		{"port", "1", []string{"-path", dir, "-port", "-1"}, "unable to listen: listen tcp: address -1: invalid port"},
		{"socket", "1", []string{"-path", dir + "/" + strings.Repeat("x", 120), "-nostdin"}, "commandSocket: listen unix"},
		// the text had the empty name and not the error
		{"host name", "nohost", []string{"-path", dir}, "unable to get hostname: no host name"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := startRond(t, tc.mode, "", tc.args...)
			if got := p.wait(t); got != 1 {
				t.Errorf("exit status %v, want 1", got)
			}
			if got := p.stderr.String(); !strings.Contains(got, tc.want) {
				t.Errorf("stderr = %q, want %q", got, tc.want)
			}
		})
	}
}

// startDaemon starts a rond with a command socket in dir, and waits until it answers.
func startDaemon(t *testing.T, dir string) *process {
	t.Helper()

	d := startRond(t, "1", "", "-path", dir, "-nostdin")
	polltest.UntilWithin(t, "the command socket", mainWait, func() bool {
		select {
		case <-d.exited:
			t.Fatalf("rond ended with %v:\n%v", d.cmd.ProcessState, d.stderr.String())
		default:
		}
		c, err := Dial(filepath.Join(dir, "rond"))
		if err != nil {
			return false
		}
		c.conn.Close()
		return true
	})

	return d
}

// TestMainDaemon runs the server and its clients.
func TestMainDaemon(t *testing.T) {
	host, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	d := startDaemon(t, dir)

	for _, tc := range []struct {
		args           []string
		stdout, stderr string // a part of stdout, and all of stderr
		status         int
	}{
		{[]string{"exec", "true"}, "", "", 0},
		{[]string{"commands"}, "| [true] ", "", 0},
		{[]string{""}, "", "", 0},
		// Bug: -e ended with status 0 after an error
		{[]string{"filter", "x"}, "", "Error (" + host + "): malformed id=value pair: x\n", 1},
		{[]string{"nosuch"}, "", "Error (" + host + "): invalid command: `nosuch`\n", 1},
		// quit gives no response
		{[]string{"quit"}, "", "", 0},
	} {
		p := startRond(t, "1", "", append([]string{"-path", dir, "-e"}, tc.args...)...)
		if got := p.wait(t); got != tc.status {
			t.Errorf("-e %q: exit status %v, want %v", tc.args, got, tc.status)
		}
		if got := p.stdout.String(); !strings.Contains(got, tc.stdout) || tc.stdout == "" && got != "" {
			t.Errorf("-e %q printed %q, want %q", tc.args, got, tc.stdout)
		}
		if got := p.stderr.String(); got != tc.stderr {
			t.Errorf("-e %q: stderr = %q, want %q", tc.args, got, tc.stderr)
		}
	}

	if got := d.wait(t); got != 0 {
		t.Errorf("exit status %v after quit, want 0", got)
	}

	// Bug: quit leaves the socket, so the next start failed
	d = startDaemon(t, dir)
	p := startRond(t, "1", "", "-path", dir, "-e", "commands")
	if got := p.wait(t); got != 0 || p.stderr.String() != "" {
		t.Errorf("-e commands after a second start: exit status %v, stderr %q", got, p.stderr.String())
	}

	// Bug: -e split "a  b" into two arguments, and commands listed [echo a b]
	startRond(t, "1", "", "-path", dir, "-e", "exec", "echo", "a  b").wait(t)
	p = startRond(t, "1", "", "-path", dir, "-e", "commands")
	p.wait(t)
	if got, want := p.stdout.String(), "| [echo a  b] "; !strings.Contains(got, want) {
		t.Errorf("commands after an argument with spaces = %q, want %q", got, want)
	}

	d.cmd.Process.Kill()
	d.wait(t)
	startDaemon(t, dir)
}

// Bug: -e ended with status 0 when rond went away before the response.
func TestMainDisconnect(t *testing.T) {
	dir := t.TempDir()
	l, err := net.Listen("unix", filepath.Join(dir, "rond"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	l.(*net.UnixListener).SetDeadline(time.Now().Add(mainWait))

	more := `{"Resp":[{"Host":"h","Response":"one"}],"Rendered":"h: one","More":true}`
	for _, tc := range []struct {
		command, reply string
		status         int
		stderr         string // a part, or "" for none
	}{
		{"commands", "", 1, "server disconnected"},
		{"commands", more, 1, "server disconnected"},
		{"commands", "x", 1, "server disconnected"},
		{"quit", "", 0, ""},
		{"q", "", 0, ""},
		{".record false quit", "", 0, ""},
	} {
		p := startRond(t, "1", "", "-path", dir, "-e", tc.command)
		conn, err := l.Accept()
		if err != nil {
			t.Fatal(err)
		}
		conn.Read(make([]byte, 64))
		conn.Write([]byte(tc.reply))
		conn.Close()

		if got := p.wait(t); got != tc.status {
			t.Errorf("-e %v, reply %q: exit status %v, want %v", tc.command, tc.reply, got, tc.status)
		}
		if got := p.stderr.String(); !strings.Contains(got, tc.stderr) || tc.stderr == "" && got != "" {
			t.Errorf("-e %v, reply %q: stderr = %q, want %q", tc.command, tc.reply, got, tc.stderr)
		}
	}
}

// TestMainStdin runs commands from stdin, which ends rond at its end.
func TestMainStdin(t *testing.T) {
	p := startRond(t, "1", "filter os=linux\nfilter\nnosuch\nfilter x\n", "-path", t.TempDir())
	if got := p.wait(t); got != 0 {
		t.Errorf("exit status %v, want 0", got)
	}
	if got, want := p.stdout.String(), `OS:"linux"`; !strings.Contains(got, want) {
		t.Errorf("stdout = %q, want %q", got, want)
	}
	for _, want := range []string{"invalid command: `nosuch`", "malformed id=value pair: x"} {
		if got := p.stderr.String(); !strings.Contains(got, want) {
			t.Errorf("stderr = %q, want %q", got, want)
		}
	}
}
