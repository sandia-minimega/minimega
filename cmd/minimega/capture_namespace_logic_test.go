// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/nscapture"
	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
)

// capTShort makes the waits of namespace captures shorter. Call it first in a
// test, so that its restore runs after each capture ended.
func capTShort(t *testing.T, wait, grace time.Duration) {
	t.Helper()

	oldWait, oldGrace, oldDestroy, oldReconcile := nsCaptureStopWait, nsCaptureStopGrace, nsCaptureDestroyWait, nsCaptureReconcile
	t.Cleanup(func() {
		nsCaptureStopWait, nsCaptureStopGrace, nsCaptureDestroyWait, nsCaptureReconcile = oldWait, oldGrace, oldDestroy, oldReconcile
	})
	nsCaptureStopWait, nsCaptureStopGrace, nsCaptureDestroyWait, nsCaptureReconcile = wait, grace, wait, 10*time.Millisecond
}

// capTRun replaces the hosts of a capture start: respond gives the responses to
// each command. The result returns the commands, each as "source|namespace|text".
func capTRun(t *testing.T, respond func(cmd string) minicli.Responses) func() []string {
	t.Helper()

	var mu sync.Mutex
	var cmds []string

	old := nsRunCommands
	t.Cleanup(func() { nsRunCommands = old })
	nsRunCommands = func(cs ...*minicli.Command) <-chan minicli.Responses {
		mu.Lock()
		defer mu.Unlock()

		out := make(chan minicli.Responses, len(cs))
		for _, c := range cs {
			cmds = append(cmds, c.Source+"|"+c.Namespace+"|"+c.Original)
			out <- respond(c.Original)
		}
		close(out)
		return out
	}

	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return cmds
	}
}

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

// Bug: a stop of a capture with a host that does not answer returned before the
// capture ended, so the last row was "stopping".
func TestNSCaptureSilentMember(t *testing.T) {
	capTShort(t, 100*time.Millisecond, 5*time.Second)
	ns := capTNamespace(t, "nscapture-silent")
	ended := func(cmd string, hc *headCapture) {
		t.Helper()
		select {
		case <-hc.done:
		default:
			t.Errorf("%v returned before the capture ended", cmd)
		}
	}

	hc := capTHead(t, ns, filepath.Join(t.TempDir(), "delete"), 0, "ghost")
	rows := runCmdOK(t, ns, "capture pcap delete namespace 1")[0].Tabular
	if state, err := capTState(t, rows); state != nscapture.StateStopped || err != "" {
		t.Errorf("state %v with error %q after the delete, want stopped", state, err)
	}
	ended("the delete", hc)

	hc = capTHead(t, ns, filepath.Join(t.TempDir(), "clear"), 0, "ghost")
	runCmdOK(t, ns, "clear capture")
	ended("clear capture", hc)

	// a start that fails stops the capture
	capTRun(t, func(string) minicli.Responses { return minicli.Responses{{Host: "ghost", Error: "refused"}} })
	ns.setHosts(map[string]bool{"ghost": true})
	if got := runCmdErr(t, ns, "capture pcap namespace "+filepath.Join(t.TempDir(), "start")); got != "ghost: refused" {
		t.Errorf("start: %q, want the error of the host", got)
	}
	list := nsHeads.list(ns.Name)
	if len(list) != 1 {
		t.Fatalf("%d captures after the failed start, want 1", len(list))
	}
	ended("the failed start", list[0])
	runCmdOK(t, ns, "capture pcap delete namespace all")
	list[0].waitSends()
}

// Bug: after its reader left a FIFO, a namespace capture to the FIFO blocked in a
// write and never ended.
func TestNSCaptureFIFO(t *testing.T) {
	capTShort(t, 100*time.Millisecond, 100*time.Millisecond)
	ns := capTNamespace(t, "nscapture-fifo")
	path := filepath.Join(t.TempDir(), "fifo")
	if err := syscall.Mkfifo(path, 0o644); err != nil {
		t.Fatal(err)
	}
	hc := capTHead(t, ns, path, 0, hostname)

	// more than the FIFO holds
	now := time.Now()
	hc.inbox <- headBatch(hc, 0, 1, now, slices.Repeat([]time.Time{now.Add(-time.Second)}, 5000)...)

	runCmdOK(t, ns, "capture pcap delete namespace 1")
	polltest.Within(t, "the end of the capture", func() { <-hc.done })
	if state, err := capTState(t, hc.rows()); state != nscapture.StateFailed || !strings.Contains(err, "i/o timeout") {
		t.Errorf("state %v with error %q, want failed with the timeout of the write", state, err)
	}
}

// Bug: "clear capture" succeeded when a namespace capture failed while it stopped
// or did not stop in time.
func TestClearCaptureNSError(t *testing.T) {
	capTShort(t, 500*time.Millisecond, 5*time.Second)
	ns := capTNamespace(t, "nscapture-clear-error")
	clear := func() (errs []string) {
		for _, r := range runCmd(t, ns, "clear capture") {
			errs = append(errs, r.Error)
		}
		return errs
	}

	hc := capTHead(t, ns, filepath.Join(t.TempDir(), "closed"), 0)
	if err := hc.file.Close(); err != nil {
		t.Fatal(err)
	}
	runCmdOK(t, ns, "clear capture netflow")
	if nsHeads.get(ns.Name, hc.id) != hc {
		t.Error("clear capture netflow stopped a namespace capture")
	}
	errs := clear()
	if len(errs) != 2 || errs[0] != "" || !strings.HasPrefix(errs[1], "namespace capture 1 failed while it stopped: ") ||
		!strings.Contains(errs[1], "file already closed") {
		t.Errorf("errors %q, want none from the hosts and then the error of the close", errs)
	}

	// the wait ends before the capture does
	nsCaptureStopGrace = 50*time.Millisecond - nsCaptureStopWait
	capTHead(t, ns, filepath.Join(t.TempDir(), "silent"), 0, "ghost")
	if errs := clear(); !slices.Equal(errs, []string{"", "namespace capture 1 did not stop in time"}) {
		t.Errorf("errors %q, want none from the hosts and then the timeout", errs)
	}
}
