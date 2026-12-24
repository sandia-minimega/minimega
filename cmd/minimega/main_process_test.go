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
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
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

	// main looks up its user
	if _, err := user.Current(); err != nil {
		testenv.Skipf(t, "no user entry: %v", err)
	}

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
