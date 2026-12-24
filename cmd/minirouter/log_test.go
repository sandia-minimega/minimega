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
