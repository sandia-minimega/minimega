// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"encoding/json"
	"flag"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/internal/testenv"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// sysTMainEnv makes TestMainHelper run main in place of the tests.
const sysTMainEnv = "MM_TEST_MAIN"

// sysTSignalEnv makes TestMainHelper send itself a SIGTERM when its command
// socket exists.
const sysTSignalEnv = "MM_TEST_MAIN_SIGNAL"

// sysTWait bounds the start and the end of a process that runs main.
const sysTWait = 30 * time.Second

// TestMainHelper is the process that sysTProcess returns: minimega with the
// arguments after "--". In a normal run it does nothing.
func TestMainHelper(t *testing.T) {
	if os.Getenv(sysTMainEnv) != "1" {
		return
	}

	if os.Getenv(sysTSignalEnv) == "1" {
		commandSocketListen = func(network, address string) (net.Listener, error) {
			l, err := net.Listen(network, address)

			// a signal to the thread that sends it arrives before the call returns
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			syscall.Tgkill(os.Getpid(), syscall.Gettid(), syscall.SIGTERM)

			return l, err
		}
	}

	// main adds its own loggers
	log.DelLogger("stderr")
	os.Args = append([]string{"minimega"}, os.Args[slices.Index(os.Args, "--")+1:]...)
	main()
	os.Exit(0)
}

// sysTProc is a process that runs main.
type sysTProc struct {
	cmd            *exec.Cmd
	stdout, stderr syncBuffer
	exited         chan struct{}
}

// sysTProcess returns a process, not started, that runs main with args. It has
// no MM_ variables and finds no programs, so it cannot change the host.
func sysTProcess(t *testing.T, args ...string) *sysTProc {
	t.Helper()

	p := &sysTProc{exited: make(chan struct{})}
	p.cmd = exec.Command(os.Args[0], append([]string{"-test.run=^TestMainHelper$", "--"}, args...)...)
	p.cmd.Env = slices.DeleteFunc(os.Environ(), func(e string) bool { return strings.HasPrefix(e, "MM_") })
	p.cmd.Env = append(p.cmd.Env, sysTMainEnv+"=1", "TERM=dumb", "PATH="+t.TempDir())
	if dir := flag.Lookup("test.gocoverdir").Value.String(); dir != "" {
		p.cmd.Env = append(p.cmd.Env, "GOCOVERDIR="+dir)
	}
	p.cmd.Stdout, p.cmd.Stderr = &p.stdout, &p.stderr

	return p
}

// start starts p with start and kills it when the test ends.
func (p *sysTProc) start(t *testing.T, start func() error) *sysTProc {
	t.Helper()

	if err := start(); err != nil {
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

// sysTRun runs main with args and stdin to its end and returns the process.
func sysTRun(t *testing.T, stdin string, args ...string) *sysTProc {
	t.Helper()

	p := sysTProcess(t, args...)
	p.cmd.Stdin = strings.NewReader(stdin)
	p.start(t, p.cmd.Start).wait(t)

	return p
}

// wait waits for the end of p and returns its exit status.
func (p *sysTProc) wait(t *testing.T) int {
	t.Helper()

	polltest.UntilWithin(t, "minimega ends", sysTWait, func() bool {
		select {
		case <-p.exited:
			return true
		default:
			return false
		}
	})

	return p.cmd.ProcessState.ExitCode()
}

// up waits until the command socket of the daemon p in base exists.
func (p *sysTProc) up(t *testing.T, base string) {
	t.Helper()

	polltest.UntilWithin(t, "the command socket exists", sysTWait, func() bool {
		select {
		case <-p.exited:
			t.Fatalf("minimega ended with %v:\n%s", p.cmd.ProcessState, p.stderr.String())
		default:
		}
		_, err := os.Stat(filepath.Join(base, "minimega"))
		return err == nil
	})
}

// sysTDaemon returns the arguments of a daemon with no peers. It listens on a
// port that the kernel picks, and its cgroups are plain folders.
func sysTDaemon(t *testing.T, base string, args ...string) []string {
	t.Helper()

	return append([]string{
		"-base", base, "-port", "0", "-broadcast", "127.0.0.1", "-cgroup", t.TempDir(), "-level", "warn",
	}, args...)
}

func TestMainOneShot(t *testing.T) {
	for _, tc := range []struct {
		args   []string
		env    []string
		status int
		stdout string // the start of stdout
		stderr string // a part of stderr
	}{
		{args: []string{"-version"}, stdout: versionString() + "\n"},
		{args: []string{"-suggest", "vm conf"}, stdout: "config\n"},
		{args: []string{"-completion", "bash"}, stdout: "# bash completion for minimega"},
		{args: []string{"-completion", "nosuch"}, status: 1, stderr: `unsupported shell "nosuch"`},
		{args: []string{"-version"}, env: []string{"MM_PORT=x"}, status: 2, stderr: "MM_PORT"},
		{args: []string{"-h"}, stdout: "usage: minimega [option]...\n", stderr: "-vlanrange"},
		{args: []string{"-e", "-base", "/nosuch", "version"}, status: 1, stderr: "/nosuch/minimega: connect: no such file or directory"},
		{args: []string{"-pipe", "p", "-base", "/nosuch"}, status: 1, stderr: "/nosuch/minimega: connect: no such file or directory"},
	} {
		t.Run(strings.Join(append(tc.env, tc.args...), " "), func(t *testing.T) {
			p := sysTProcess(t, tc.args...)
			p.cmd.Env = append(p.cmd.Env, tc.env...)
			if got := p.start(t, p.cmd.Start).wait(t); got != tc.status {
				t.Errorf("exit status %d, want %d", got, tc.status)
			}
			if got := p.stdout.String(); !strings.HasPrefix(got, tc.stdout) || tc.stdout == "" && got != "" {
				t.Errorf("stdout = %.200q, want %q first", got, tc.stdout)
			}
			if got := p.stderr.String(); !strings.Contains(got, tc.stderr) || tc.stderr == "" && got != "" {
				t.Errorf("stderr = %.200q, want %q", got, tc.stderr)
			}
		})
	}
}

// The -cli output is the source of the API reference.
func TestMainCLI(t *testing.T) {
	p := sysTRun(t, "", "-cli", "-abssnapshot")
	var handlers []struct {
		Patterns []string `json:"patterns"`
	}
	if err := json.Unmarshal([]byte(p.stdout.String()), &handlers); err != nil {
		t.Fatal(err)
	}
	var patterns []string
	for _, h := range handlers {
		patterns = append(patterns, h.Patterns...)
	}
	for _, want := range []string{"nuke", "shell <command>..."} {
		if !slices.Contains(patterns, want) {
			t.Errorf("-cli has no pattern %q", want)
		}
	}
}

// One daemon with the clients that connect to it, and its end by a signal.
func TestMainDaemon(t *testing.T) {
	base := sysTBase(t)
	d := sysTProcess(t, sysTDaemon(t, base, "-nostdin", "-headnode", "gone", "-level", "info")...)
	d.start(t, d.cmd.Start).up(t, base)

	host, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}

	if got, err := os.ReadFile(filepath.Join(base, "minimega.pid")); err != nil || string(got) != strconv.Itoa(d.cmd.Process.Pid) {
		t.Errorf("pid file = %q, %v, want %d", got, err, d.cmd.Process.Pid)
	}
	// -base also moves the files folder
	if _, err := os.Stat(filepath.Join(base, "files")); err != nil {
		t.Error(err)
	}

	p := sysTRun(t, "", "-base", base, "-e", "echo", "a  b")
	if got, want := p.stdout.String(), host+": a  b\n"; got != want {
		t.Errorf("-e printed %q, want %q", got, want)
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		// Bug: an empty argument, and the text after a #, did not arrive.
		{[]string{"echo", `a "b`, "", "c#d", "e"}, host + `: a "b  c#d e` + "\n"},
		// the shell splits the variable of "minimega -e $line"
		{strings.Fields(`echo "a b" 'c d'`), host + ": a b c d\n"},
		{strings.Fields("# echo a"), ""},
		// with no quote in the line, a later word is a value and not a comment
		{strings.Fields("echo a #b"), host + ": a #b\n"},
	} {
		p = sysTRun(t, "", append([]string{"-base", base, "-e"}, tc.args...)...)
		if got := p.stdout.String(); got != tc.want || p.stderr.String() != "" {
			t.Errorf("%q: -e printed %q (%q), want %q", tc.args, got, p.stderr.String(), tc.want)
		}
	}
	p = sysTRun(t, "", "-base", base, "-e", "echo one   argument")
	if got, want := p.stdout.String(), host+": one argument\n"; got != want {
		t.Errorf("-e printed %q, want %q", got, want)
	}
	sysTRun(t, "", "-base", base, "-namespace", "lab", "-e", "vm", "config", "memory", "77")
	// Bug: each of these lines made lab the active namespace of all clients.
	for _, cmd := range []string{" # vm info", " \t", ""} {
		sysTRun(t, "", "-base", base, "-namespace", "lab", "-e", cmd)
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"-namespace", "lab"}, "77"},
		{nil, "2048"},
	} {
		p = sysTRun(t, "", append(append([]string{"-base", base}, tc.args...), "-e", "vm", "config", "memory")...)
		if got, want := p.stdout.String(), host+": "+tc.want+"\n"; got != want {
			t.Errorf("%q -e printed %q (%q), want %q", tc.args, got, p.stderr.String(), want)
		}
	}
	// Bug: with -namespace, a command in one argument was "invalid command".
	p = sysTRun(t, "", "-base", base, "-namespace", "lab", "-e", "vm config memory")
	if got, want := p.stdout.String(), host+": 77\n"; got != want {
		t.Errorf("one argument: -e printed %q (%q), want %q", got, p.stderr.String(), want)
	}
	// with no argument, -e selects the namespace
	sysTRun(t, "", "-base", base, "-namespace", "lab", "-e")
	p = sysTRun(t, "", "-base", base, "-e", "vm config memory")
	if got, want := p.stdout.String(), host+": 77\n"; got != want {
		t.Errorf("no argument: -e printed %q (%q), want %q", got, p.stderr.String(), want)
	}
	// Bug: the prompt took an alias for quit in a line that is not a form of quit.
	p = sysTRun(t, "echo attached\n.alias q=echo\nq one two\ndisconnect\n", "-base", base, "-attach")
	for _, want := range []string{host + ": attached\n", host + ": one two\n"} {
		if got := p.stdout.String(); !strings.Contains(got, want) {
			t.Errorf("-attach printed %q, want %q", got, want)
		}
	}
	// Bug: each of these lines ended the daemon with no question.
	for _, tc := range []struct {
		namespace, input string
		want             int
	}{
		{"", "q\necho\nqui\necho\n.record false quit\necho\nnamespace lab quit 0\n", 4},
		// with a namespace, minimega expands no alias
		{"lab", "q\necho\nq one two\n", 2},
	} {
		p = sysTRun(t, tc.input, "-base", base, "-namespace", tc.namespace, "-attach")
		if got := strings.Count(p.stdout.String(), "enter 'quit' again"); got != tc.want {
			t.Errorf("-namespace %q -attach asked %d times, want %d:\n%s", tc.namespace, got, tc.want, p.stdout.String())
		}
	}

	// a second daemon in the same base folder
	p = sysTRun(t, "", sysTDaemon(t, base, "-nostdin")...)
	if want := "minimega appears to already be running"; p.wait(t) != 1 || !strings.Contains(p.stderr.String(), want) {
		t.Errorf("second daemon: exit status %d, stderr %q, want 1 and %q", p.wait(t), p.stderr.String(), want)
	}

	polltest.Until(t, "the warning about the log node", func() bool {
		return strings.Contains(d.stderr.String(), "log destination node not found: gone")
	})
	if err := d.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if got := d.wait(t); got != 0 {
		t.Errorf("exit status %d after SIGTERM, want 0", got)
	}
	if want := "caught Ctrl-C, shutting down"; !strings.Contains(d.stderr.String(), want) {
		t.Errorf("stderr has no %q:\n%s", want, d.stderr.String())
	}
	for _, name := range []string{"minimega", "minimega.pid", "taps", "bridges"} {
		if _, err := os.Stat(filepath.Join(base, name)); !os.IsNotExist(err) {
			t.Errorf("%v after the end: %v", name, err)
		}
	}
}

// The end of stdin ends the daemon, as "quit" does.
func TestMainStdin(t *testing.T) {
	base := sysTBase(t)
	host, _ := os.Hostname()
	// a daemon must not log to itself
	p := sysTRun(t, "echo from stdin\n", sysTDaemon(t, base, "-headnode", host)...)
	if got, want := p.stdout.String(), host+": from stdin\n"; p.wait(t) != 0 || !strings.Contains(got, want) {
		t.Errorf("exit status %d, stdout %q, want 0 and %q", p.wait(t), got, want)
	}
	if want := ": quitting"; !strings.Contains(p.stderr.String(), want) {
		t.Errorf("stderr %q, want %q", p.stderr.String(), want)
	}
}

// A socket of a daemon that crashed: -force and -recover start in its place.
func TestMainStaleSocket(t *testing.T) {
	for _, flag := range []string{"-force", "-recover"} {
		t.Run(flag, func(t *testing.T) {
			base := sysTBase(t)
			cliTWrite(t, base, "minimega", "")
			p := sysTRun(t, "echo started\n", sysTDaemon(t, base, flag)...)
			if got := p.stdout.String(); p.wait(t) != 0 || !strings.Contains(got, ": started\n") {
				t.Errorf("exit status %d, stdout %q, stderr %q", p.wait(t), got, p.stderr.String())
			}
			if got, want := strings.Contains(p.stderr.String(), "proceed with caution"), flag == "-force"; got != want {
				t.Errorf("warning: %v, want %v", got, want)
			}
		})
	}
}

func TestMainStartErrors(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, base string)
		args  []string
		want  string
	}{
		{"base is a file", func(t *testing.T, base string) {
			os.Remove(base)
			cliTWrite(t, filepath.Dir(base), filepath.Base(base), "")
		}, nil, "mkdir base path: "},
		{"pid file is a folder", sysTMkdir("minimega.pid"), nil, "minimega.pid failed: "},
		{"socket is a folder", sysTMkdir("minimega/x"), []string{"-force"}, "minimega: directory not empty"},
		{"socket is a folder, recover", sysTMkdir("minimega/x"), []string{"-recover"}, "minimega: directory not empty"},
		{"mesh", nil, []string{"-msa", "0"}, "unable to start meshage: invalid MSA timeout 0"},
		{"recovery", func(t *testing.T, base string) { os.Symlink("vlans", filepath.Join(base, "vlans")) }, []string{"-recover"}, "recovery failed: "},
		{"vlan range", nil, []string{"-vlanrange", "5"}, "invalid VLAN range provided"},
		{"vlan range, no number", nil, []string{"-vlanrange", "5-x"}, "expected integer values for VLAN range"},
		{"long socket path", nil, []string{"-base", "LONG"}, "commandSocketStart: listen unix "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := sysTBase(t)
			if tc.setup != nil {
				tc.setup(t, base)
			}
			for i, a := range tc.args {
				if a == "LONG" {
					tc.args[i] = filepath.Join(base, strings.Repeat("x", 110))
				}
			}
			p := sysTRun(t, "", sysTDaemon(t, base, append([]string{"-nostdin"}, tc.args...)...)...)
			if p.wait(t) != 1 || !strings.Contains(p.stderr.String(), tc.want) {
				t.Errorf("exit status %d, stderr %q, want 1 and %q", p.wait(t), p.stderr.String(), tc.want)
			}
		})
	}
}

func sysTMkdir(name string) func(t *testing.T, base string) {
	return func(t *testing.T, base string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(base, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

// Bug: on a terminal, the goroutine for the status messages took the first SIGTERM.
func TestMainSignalOnTerminal(t *testing.T) {
	base := sysTBase(t)
	d := sysTProcess(t, sysTDaemon(t, base)...)
	d.cmd.Env = append(d.cmd.Env, "TERM=xterm")
	d.cmd.Stdout, d.cmd.Stderr = nil, nil

	var term *os.File
	d.start(t, func() (err error) {
		term, err = pty.Start(d.cmd)
		if err != nil {
			testenv.Skipf(t, "no pty: %v", err)
		}
		return err
	})
	copied := make(chan struct{})
	go func() {
		defer close(copied)
		io.Copy(&d.stdout, term)
	}()
	t.Cleanup(func() {
		// the read of a terminal ends only with its process
		d.cmd.Process.Kill()
		<-d.exited
		term.Close()
		<-copied
	})

	polltest.UntilWithin(t, "the terminal shows the prompt", sysTWait, func() bool { return strings.Contains(d.stdout.String(), "minimega[minimega]$ ") })
	if err := d.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if got := d.wait(t); got != 0 {
		t.Errorf("exit status %d, want 0", got)
	}
	polltest.Until(t, "the terminal shows the warning", func() bool { return strings.Contains(d.stdout.String(), "caught Ctrl-C, shutting down") })
}

// Bug: a signal just after the command socket existed ended minimega with no teardown.
func TestMainSignalAtSocket(t *testing.T) {
	base := sysTBase(t)
	d := sysTProcess(t, sysTDaemon(t, base, "-nostdin")...)
	d.cmd.Env = append(d.cmd.Env, sysTSignalEnv+"=1")
	if got, want := d.start(t, d.cmd.Start).wait(t), "caught Ctrl-C, shutting down"; got != 0 || !strings.Contains(d.stderr.String(), want) {
		t.Errorf("%v, want exit status 0 and %q; stderr:\n%s", d.cmd.ProcessState, want, d.stderr.String())
	}
	if _, err := os.Stat(filepath.Join(base, "minimega")); !os.IsNotExist(err) {
		t.Errorf("socket after the end: %v", err)
	}
}

// Bug: a signal during the start ended minimega with no teardown.
func TestMainSignalDuringStart(t *testing.T) {
	for _, tc := range []struct {
		name    string
		signals []syscall.Signal
		status  int    // exit status
		stderr  string // a part of stderr
	}{
		{"SIGTERM", []syscall.Signal{syscall.SIGTERM}, 0, "caught Ctrl-C, shutting down"},
		{"SIGHUP", []syscall.Signal{syscall.SIGHUP}, 0, "caught Ctrl-C, shutting down"},
		// a terminal that closes can send it two times
		{"two SIGHUP", []syscall.Signal{syscall.SIGHUP, syscall.SIGHUP}, 0, "caught Ctrl-C, shutting down"},
		{"a second signal", []syscall.Signal{syscall.SIGHUP, syscall.SIGTERM}, 1, "caught terminated during startup"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// recovery waits for the end of this file
			base := sysTBase(t)
			vlans := filepath.Join(base, "vlans")
			if err := syscall.Mkfifo(vlans, 0o600); err != nil {
				t.Fatal(err)
			}
			d := sysTProcess(t, sysTDaemon(t, base, "-nostdin", "-recover")...)
			d.start(t, d.cmd.Start)

			var fifo *os.File
			polltest.UntilWithin(t, "recovery reads the VLANs", sysTWait, func() bool {
				var err error
				fifo, err = os.OpenFile(vlans, os.O_WRONLY|syscall.O_NONBLOCK, 0)
				return err == nil
			})
			defer fifo.Close()

			for i, sig := range tc.signals {
				if err := d.cmd.Process.Signal(sig); err != nil {
					t.Fatal(err)
				}
				if i == 0 {
					polltest.Until(t, "the first signal", func() bool {
						return strings.Contains(d.stderr.String(), "caught "+sig.String()+" during startup")
					})
				}
			}
			if tc.status == 0 {
				fifo.Close() // the start goes on
			}

			if got := d.wait(t); got != tc.status || !strings.Contains(d.stderr.String(), tc.stderr) {
				t.Errorf("%v, want exit status %d and %q; stderr:\n%s", d.cmd.ProcessState, tc.status, tc.stderr, d.stderr.String())
			}
			_, err := os.Stat(filepath.Join(base, "minimega.pid"))
			if got := os.IsNotExist(err); got != (tc.status == 0) {
				t.Errorf("teardown = %v, want %v", got, tc.status == 0)
			}
		})
	}
}

// Bug: a closed terminal ended minimega with no teardown.
func TestMainHangup(t *testing.T) {
	for _, nohup := range []bool{false, true} {
		t.Run("nohup="+strconv.FormatBool(nohup), func(t *testing.T) {
			base := sysTBase(t)
			d := sysTProcess(t, sysTDaemon(t, base, "-nostdin")...)
			if nohup {
				d.cmd.Args = append([]string{"sh", "-c", `trap "" HUP; exec "$@"`, "sh"}, d.cmd.Args...)
				d.cmd.Path = "/bin/sh"
			}
			d.start(t, d.cmd.Start).up(t, base)
			if err := d.cmd.Process.Signal(syscall.SIGHUP); err != nil {
				t.Fatal(err)
			}
			if nohup {
				p := sysTRun(t, "", "-base", base, "-e", "echo", "still up")
				if got := p.stdout.String(); !strings.Contains(got, "still up") {
					t.Errorf("-e printed %q after SIGHUP, stderr %q", got, p.stderr.String())
				}
				if got := sysTIgnored(t, d.cmd.Process.Pid); got&1 == 0 {
					t.Errorf("ignored signals = %x, want SIGHUP in them", got)
				}
				d.cmd.Process.Signal(syscall.SIGTERM)
			}

			if got, want := d.wait(t), "caught Ctrl-C, shutting down"; got != 0 || !strings.Contains(d.stderr.String(), want) {
				t.Errorf("%v, want exit status 0 and %q; stderr:\n%s", d.cmd.ProcessState, want, d.stderr.String())
			}
			for _, name := range []string{"minimega", "minimega.pid"} {
				if _, err := os.Stat(filepath.Join(base, name)); !os.IsNotExist(err) {
					t.Errorf("%v after the end: %v", name, err)
				}
			}
		})
	}
}

// sysTIgnored returns the mask of the signals that the process ignores.
func sysTIgnored(t *testing.T, pid int) uint64 {
	t.Helper()

	b, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "status"))
	if err != nil {
		t.Fatal(err)
	}
	_, mask, _ := strings.Cut(string(b), "SigIgn:")
	mask, _, _ = strings.Cut(mask, "\n")
	got, err := strconv.ParseUint(strings.TrimSpace(mask), 16, 64)
	if err != nil {
		t.Fatal(err)
	}

	return got
}

// With all programs, the daemon also removes the mirrors of a crashed daemon.
func TestMainStaleMirrors(t *testing.T) {
	base := sysTBase(t)
	d := sysTProcess(t, sysTDaemon(t, base, "-nostdin")...)
	dir := t.TempDir()
	for name := range externalDependencies {
		cliTWrite(t, dir, name, "#!/bin/sh\necho kvm version 99.0 99.0\n")
		if err := os.Chmod(filepath.Join(dir, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	d.cmd.Env = append(d.cmd.Env, "PATH="+dir)
	d.start(t, d.cmd.Start).up(t, base)
	d.cmd.Process.Signal(syscall.SIGTERM)
	if got := d.wait(t); got != 0 {
		t.Errorf("exit status %d, want 0", got)
	}
	if want := "unable to remove stale capture mirrors: "; !strings.Contains(d.stderr.String(), want) {
		t.Errorf("stderr has no %q:\n%s", want, d.stderr.String())
	}
}

func TestMainPanic(t *testing.T) {
	base := sysTBase(t)
	d := sysTProcess(t, sysTDaemon(t, base, "-panic", "-nostdin")...)
	d.start(t, d.cmd.Start).up(t, base)
	d.cmd.Process.Signal(syscall.SIGTERM)
	if got, want := d.wait(t), "panic: teardown"; got != 2 || !strings.Contains(d.stderr.String(), want) {
		t.Errorf("exit status %d, want 2 and %q; stderr:\n%s", got, want, d.stderr.String())
	}
}

// Bug: a user with no passwd entry, such as with "docker run --user", could not use -e.
func TestMainNoPasswdEntry(t *testing.T) {
	testenv.RequirePrivileged(t)

	p := sysTProcess(t, "-base", "/nosuch", "-e", "version")
	// the new user cannot open the folder of the test binary
	p.cmd.Path = "/proc/self/exe"
	p.cmd.Dir = "/"
	p.cmd.Env = append(p.cmd.Env, "GOCOVERDIR=")
	p.cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: 54321, Gid: 54321}}
	p.start(t, p.cmd.Start).wait(t)
	if got, want := p.stderr.String(), "/nosuch/minimega: connect: no such file or directory"; !strings.Contains(got, want) {
		t.Errorf("stderr = %q, want %q", got, want)
	}
}

// Bug: -e ended with 0 when minimega ended during the command.
func TestMainLostConnection(t *testing.T) {
	for _, tc := range []struct {
		cmd, reply string
		status     int
		stderr     string
	}{
		{"version", "", 1, "server disconnected"},
		{"version", `{"Rendered":"part","More":true}`, 1, "server disconnected"},
		{"quit", "", 0, ""},
		{".record false nuke", "", 0, ""},
		// this ends a different minimega
		{"mesh send node2 quit", "", 1, "server disconnected"},
		// scripts and health checks use the exit status 0 after an error of the command
		{"version", `{"Resp":[{"Host":"h","Error":"boom"}]}`, 0, "Error (h): boom\n"},
	} {
		t.Run(tc.cmd+tc.reply, func(t *testing.T) {
			base := sysTBase(t)
			l, err := net.Listen("unix", filepath.Join(base, "minimega"))
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			go func() {
				defer close(done)

				c, err := l.Accept()
				if err != nil {
					return
				}
				defer c.Close()
				if _, err := readLocalRequest(json.NewDecoder(c)); err != nil {
					t.Error(err)
				}
				io.WriteString(c, tc.reply)
			}()
			t.Cleanup(func() { l.Close(); <-done })

			p := sysTRun(t, "", "-base", base, "-e", tc.cmd)
			if got := p.wait(t); got != tc.status {
				t.Errorf("exit status %d, want %d", got, tc.status)
			}
			if got := p.stderr.String(); !strings.Contains(got, tc.stderr) || tc.stderr == "" && got != "" {
				t.Errorf("stderr = %q, want %q", got, tc.stderr)
			}
		})
	}
}

// The client of "quit" gets its answer, and it ends after the teardown.
func TestMainQuit(t *testing.T) {
	for cmd, want := range map[string]string{"quit": "", "quit 0": ": quitting after 0 seconds\n"} {
		t.Run(cmd, func(t *testing.T) {
			base := sysTBase(t)
			d := sysTProcess(t, sysTDaemon(t, base, "-nostdin")...)
			d.start(t, d.cmd.Start).up(t, base)

			p := sysTRun(t, "", "-base", base, "-e", cmd)
			if got := p.stdout.String(); p.wait(t) != 0 || !strings.HasSuffix(got, want) || want == "" && got != "" {
				t.Errorf("exit status %d, stdout %q, want 0 and %q; stderr %q", p.wait(t), got, want, p.stderr.String())
			}
			if cmd == "quit" {
				if _, err := os.Stat(filepath.Join(base, "minimega.pid")); !os.IsNotExist(err) {
					t.Errorf("pid file after the end of the client: %v", err)
				}
			}
			if got := d.wait(t); got != 0 {
				t.Errorf("exit status %d of the daemon, want 0", got)
			}
		})
	}
}
