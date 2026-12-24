// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// fakeMiniccc makes minirouter use a miniccc that logs its arguments.
func fakeMiniccc(t *testing.T) func() []string {
	t.Helper()

	calls := fakePrograms(t, "miniccc")
	setVar(t, f_miniccc, filepath.Join(os.Getenv("PATH"), "miniccc"))

	return calls
}

func TestTagInterfaceStats(t *testing.T) {
	logs := newGuest(t)
	calls := fakeMiniccc(t)

	sysClassNet = fakeSysClassNet(t, map[string]string{"lo": "772", "eth0": "1", "eth1": "1", "eth2": "1", "bonding_masters": "file"})
	for name, v := range map[string]string{
		"lo/statistics/rx_bytes": "9", "lo/statistics/tx_bytes": "9",
		"eth0/statistics/rx_bytes": "1", "eth0/statistics/tx_bytes": "2",
		"eth1/statistics/rx_bytes": "3", // and no tx_bytes, and eth2 has none
	} {
		path := filepath.Join(sysClassNet, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(v), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	if err := tagInterfaceStats(); err != nil {
		t.Error(err)
	}
	if d := cmp.Diff([]string{"miniccc -tag minirouter_eth0_rx_bytes 1", "miniccc -tag minirouter_eth0_tx_bytes 2"}, calls()); d != "" {
		t.Errorf("tags (-want +got):\n%s", d)
	}
	// Bug: the file of the bonding module gave an error each second, and the
	// errors of a commit left the log that minimega gets
	var missing []string
	for _, l := range strings.Split(strings.TrimSpace(logs.take()), "\n") {
		_, name, _ := strings.Cut(l, sysClassNet+"/")
		missing = append(missing, name)
	}
	if d := cmp.Diff([]string{
		"eth1/statistics/tx_bytes: no such file or directory",
		"eth2/statistics/rx_bytes: no such file or directory",
	}, missing); d != "" {
		t.Errorf("errors (-want +got):\n%s", d)
	}

	// a tag that fails does not stop the other interfaces
	for _, fail := range []string{"*rx_bytes*", "*tx_bytes*"} {
		t.Setenv("FAKE_FAIL", fail)
		if err := tagInterfaceStats(); err != nil {
			t.Error(err)
		}
		wantLog(t, logs, "exit status 1")
	}

	sysClassNet = filepath.Join(t.TempDir(), "gone")
	if err := tagInterfaceStats(); err == nil {
		t.Error("no error for a folder that does not exist")
	}
	// the loop ends when there are no counters, and with no miniccc
	interfaceStats()
	wantLog(t, logs, "gone: no such file or directory")
	*f_miniccc = ""
	interfaceStats()
	if err := tag("k", "v"); err == nil {
		t.Error("tag() with no miniccc returned no error")
	}
}

// minimega gets the last 20 lines of the log.
func TestTagLogger(t *testing.T) {
	newGuest(t)
	calls := fakeMiniccc(t)
	t.Cleanup(func() { log.DelLogger("taglogger") })
	logSetupPushUp()

	if err := log.SetLevel("taglogger", log.ERROR); err != nil {
		t.Fatal(err)
	}
	for i := range 21 {
		calls()
		log.Error("line %v", i)
	}
	got := strings.Join(calls(), "\n")
	if n := strings.Count(got, "line "); n != 20 || strings.Contains(got, "line 0") || !strings.Contains(got, "line 20") {
		t.Errorf("the tag has %d lines, want the last 20:\n%s", n, got)
	}
	if !strings.HasPrefix(got, "miniccc -tag minirouter_log ") {
		t.Errorf("tag command %q", got)
	}

	*f_miniccc = ""
	var l tagLogger
	if n, err := l.Write([]byte("abc")); n != 3 || err == nil {
		t.Errorf("Write() with no miniccc = %v, %v, want 3 and an error", n, err)
	}
}

func TestLogLevel(t *testing.T) {
	logs := newGuest(t)
	t.Cleanup(func() { command(t, "log level error") })

	for _, level := range []string{"debug", "info", "warn", "error", "fatal"} {
		command(t, "log level "+level)
		if got, err := log.GetLevel("guest"); err != nil || got.String() != level {
			t.Errorf("log level = %v, %v, want %v", got, err, level)
		}
	}
	command(t, "log level debug")
	logs.take()
	command(t, "dnsmasq dns 10.0.0.5 h.example")
	wantLog(t, logs, "added ip 10.0.0.5 to host h.example")
}
