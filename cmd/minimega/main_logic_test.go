// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/pkg/miniclient"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// sysTShutdown gives the test a channel for one Shutdown.
func sysTShutdown(t *testing.T) {
	t.Helper()

	old := shutdown
	shutdown = make(chan os.Signal, 1)
	t.Cleanup(func() {
		signal.Stop(shutdown)
		signal.Stop(teardownSignals)
		shutdown = old
		shutdownMu = sync.Mutex{}
	})
}

// Bug: after a "quit" from the mesh during the start, a signal was a send on a closed channel.
func TestSignalAfterEarlyShutdown(t *testing.T) {
	sysTShutdown(t)

	go Shutdown("test")
	<-shutdown
	notifyShutdown()

	if err := syscall.Kill(os.Getpid(), syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	polltest.Within(t, "the signal", func() { <-teardownSignals })
}

// Bug: a closing terminal can send SIGHUP again during the teardown, which
// ended minimega. Without the fix, the signal ends the test binary.
func TestHangupDuringTeardown(t *testing.T) {
	sysTShutdown(t)
	notifyShutdown()

	go Shutdown("test")
	<-shutdown

	if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	polltest.Within(t, "the signal", func() {
		if sig := <-teardownSignals; sig != syscall.SIGHUP {
			t.Errorf("signal %v", sig)
		}
	})
}

func TestNotifyShutdown(t *testing.T) {
	sysTShutdown(t)
	notifyShutdown()

	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	polltest.Within(t, "the signal", func() {
		if sig := <-shutdown; sig != syscall.SIGTERM {
			t.Errorf("signal %v", sig)
		}
	})
}

// sys2TTeardown gives the test its own namespaces and cgroup for one teardown.
func sys2TTeardown(t *testing.T) {
	t.Helper()

	nsTRegistry(t)
	setCgroup(t, t.TempDir())
	t.Cleanup(func() {
		commandSocket = nil
		commandSocketClosed.Store(false)
	})
}

// Bug: teardown dropped the errors of dnsmasq and of the restore of KSM.
func TestTeardownErrors(t *testing.T) {
	sys2TTeardown(t)
	kvmTKSM(t)
	logs := nsTLog(t, log.ERROR)

	servers := dnsmasqServers
	t.Cleanup(func() { dnsmasqServers = servers })
	gone, err := os.FindProcess(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	if err := gone.Release(); err != nil {
		t.Fatal(err)
	}
	dnsmasqServers = map[int]*dnsmasqServer{1: {proc: gone}}

	if err := ksmEnable(); err != nil {
		t.Fatal(err)
	}
	ksmPathRun = kvmTReadOnly

	GetOrCreateNamespace("busy").scheduleStats = []*scheduleStat{{state: SchedulerRunning}}
	for _, name := range []string{"taps", "minimega", "minimega.pid"} {
		sysTMkdir(name+"/x")(t, *f_base)
	}

	teardown()
	for _, want := range []string{
		"unable to destroy all namespaces: namespace busy: scheduler still running for namespace",
		"could not remove taps file: ",
		"unable to kill all dnsmasq servers: os: process already released",
		"unable to restore the ksm values: ",
		"remove " + filepath.Join(*f_base, "minimega") + ": directory not empty",
		"remove " + filepath.Join(*f_base, "minimega.pid") + ": directory not empty",
	} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("log has no %q:\n%s", want, logs)
		}
	}
}

// A teardown with no error logs no error, also when KSM is not enabled.
func TestTeardownQuiet(t *testing.T) {
	sys2TTeardown(t)
	cliTWrite(t, *f_base, "minimega", "")
	cliTWrite(t, *f_base, "minimega.pid", "")
	logs := nsTLog(t, log.ERROR)

	teardown()
	if got := logs.String(); got != "" {
		t.Errorf("log = %q", got)
	}
}

// Bug: the teardown after "nuke" logged errors for the files that nuke removed.
func TestTeardownAfterNuke(t *testing.T) {
	sys2TTeardown(t)
	if err := os.RemoveAll(*f_base); err != nil {
		t.Fatal(err)
	}
	logs := nsTLog(t, log.ERROR)

	teardown()
	if got := logs.String(); got != "" {
		t.Errorf("log = %q", got)
	}
}

// Bug: a client could launch a VM during the teardown, and nothing ended it.
func TestTeardownRefusesCommands(t *testing.T) {
	sys2TTeardown(t)
	*f_base = sysTBase(t)
	cliTWrite(t, *f_base, "minimega.pid", "")
	commandSocketStart()

	mm, err := miniclient.Dial(*f_base)
	if err != nil {
		t.Fatal(err)
	}
	defer waitStatusChans(t, 0)
	defer mm.Close()
	run := func() (errs string) {
		for r := range mm.Run("namespace late") {
			errs += r.Resp.Error()
		}
		return errs
	}
	if got := run(); got != "" {
		t.Fatal(got)
	}

	// the teardown stops before it ends a VM
	namespaceLock.Lock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		teardown()
	}()
	defer func() { <-done }()
	path := filepath.Join(*f_base, "minimega")
	func() {
		defer namespaceLock.Unlock()

		polltest.Until(t, "the socket refuses a new client", func() bool {
			c, err := net.Dial("unix", path)
			if err == nil {
				c.Close()
			}
			return errors.Is(err, syscall.ECONNREFUSED)
		})
		for range 2 {
			if got, want := run(), "Error ("+hostname+"): minimega is shutting down"; got != want {
				t.Errorf("command of an old client: %q, want %q", got, want)
			}
		}
		if got := mm.Suggest("ech"); !slices.Contains(got, "echo ") {
			t.Errorf("suggestions for an old client: %q", got)
		}
		// the start of a second minimega looks for this file
		if _, err := os.Stat(path); err != nil {
			t.Error(err)
		}
	}()
	polltest.Within(t, "the teardown", func() { <-done })
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("socket after the teardown: %v", err)
	}
}
