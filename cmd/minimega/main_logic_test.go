// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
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

// Bug: teardown dropped the errors of dnsmasq and of the restore of KSM.
func TestTeardownErrors(t *testing.T) {
	nsTRegistry(t)
	setCgroup(t, t.TempDir())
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
	nsTRegistry(t)
	setCgroup(t, t.TempDir())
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
	nsTRegistry(t)
	setCgroup(t, t.TempDir())
	if err := os.RemoveAll(*f_base); err != nil {
		t.Fatal(err)
	}
	logs := nsTLog(t, log.ERROR)

	teardown()
	if got := logs.String(); got != "" {
		t.Errorf("log = %q", got)
	}
}
