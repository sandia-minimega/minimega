// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/nscapture"
	"github.com/sandia-minimega/minimega/v2/internal/polltest"
)

// capTHead starts a head capture of ns to path on hosts that answer nothing. It
// has the ID 1.
func capTHead(t *testing.T, ns *Namespace, path string, maxSize int64, hosts ...string) *headCapture {
	t.Helper()

	o := nsCaptureOptions{snaplen: 1600, window: 100 * time.Millisecond, attribute: nscapture.AttributePort,
		maxSize: maxSize, head: hostname, id: 1, token: 1001}
	hc, err := newHeadCapture(ns.Name, hosts, o, path, "test")
	if err != nil {
		t.Fatal(err)
	}
	hc.setState(nscapture.StateRunning, "")

	t.Cleanup(func() {
		hc.signalStop()
		endTestHead(hc, hosts...)
		polltest.Within(t, "the end of the capture", func() { <-hc.done })
		nsHeads.remove(ns.Name, hc.id)
		hc.waitSends()
		settleNSCapture(t)
	})

	return hc
}

// capTState returns the state and the error of the capture in the first row.
func capTState(t *testing.T, rows [][]string) (state, err string) {
	t.Helper()

	if len(rows) == 0 || len(rows[0]) != len(nsCaptureHeader) {
		t.Fatalf("rows %q, want the summary of a capture first", rows)
	}

	return rows[0][3], rows[0][19]
}

// capTWaitState waits until hc has the state.
func capTWaitState(t *testing.T, hc *headCapture, state string) {
	t.Helper()

	polltest.Until(t, "the capture is "+state, func() bool {
		hc.mu.Lock()
		defer hc.mu.Unlock()
		return hc.state == state
	})
}

// Bug: a namespace capture to /dev/null ended as failed, because /dev/null has no
// sync.
func TestNSCaptureDevNull(t *testing.T) {
	ns := capTNamespace(t, "nscapture-devnull")
	capTHead(t, ns, os.DevNull, 0)

	rows := runCmdOK(t, ns, "capture pcap delete namespace 1")[0].Tabular
	if state, err := capTState(t, rows); state != nscapture.StateStopped || err != "" {
		t.Errorf("state %v with error %q, want stopped", state, err)
	}
}

// Bug: a full namespace capture did not show that its file is not complete.
func TestNSCaptureFullFileError(t *testing.T) {
	ns := capTNamespace(t, "nscapture-full-error")
	logged := cliTLog(t)
	hc := capTHead(t, ns, filepath.Join(t.TempDir(), "f"), 1, "ghost")

	now := time.Now()
	hc.inbox <- headBatch(hc, 0, 1, now, now.Add(-time.Second))
	capTWaitState(t, hc, nscapture.StateFull)
	if err := hc.file.Close(); err != nil {
		t.Fatal(err)
	}
	endTestHead(hc, "ghost")

	rows := runCmdOK(t, ns, "capture pcap delete namespace 1")[0].Tabular
	if state, err := capTState(t, rows); state != nscapture.StateFailed || !strings.Contains(err, "file already closed") {
		t.Errorf("state %v with error %q, want failed with the error of the close", state, err)
	}
	if n := logged("file already closed"); n != 1 {
		t.Errorf("%d log lines with the error, want 1", n)
	}
}
