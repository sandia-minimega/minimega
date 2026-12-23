// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/internal/bridge"
	"github.com/sandia-minimega/minimega/v2/internal/nscapture"
	"github.com/sandia-minimega/minimega/v2/internal/pcapfile"
	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/internal/ron"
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

// capTEdge is a fakeEdgeBridge with the given taps and captures. stopErrs gives
// the result of each StopCapture call. configs records the streams.
type capTEdge struct {
	*fakeEdgeBridge
	taps     []bridge.Tap
	info     bridge.CaptureInfo
	applied  bool
	stopErrs []error
	configs  []string
}

func (b *capTEdge) EdgeTaps(bridge.EdgeSelector) []bridge.Tap  { return b.taps }
func (b *capTEdge) CaptureInfo(int) (bridge.CaptureInfo, bool) { return b.info, true }
func (b *capTEdge) MirrorApplied(int) (bool, error)            { return b.applied, nil }

func (b *capTEdge) StartEdgeStream(sel bridge.EdgeSelector, c bridge.CaptureConfig, w pcapfile.Writer, tags bridge.MirrorTags) (int, error) {
	b.configs = append(b.configs, fmt.Sprintf("%v %v %v, filter %v, snaplen %v, %v of %v", sel.Namespace, sel.VLANs, sel.VMs, c.Filter, c.SnapLen, tags.Kind, tags.Capture))
	return b.fakeEdgeBridge.StartEdgeStream(sel, c, w, tags)
}

func (b *capTEdge) StopCapture(id int) error {
	if err := b.fakeEdgeBridge.StopCapture(id); err != nil {
		return err
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	var err error
	if len(b.stopErrs) > 0 {
		err, b.stopErrs = b.stopErrs[0], b.stopErrs[1:]
	}
	return err
}

// capTHead starts a head capture of ns to path on hosts that answer nothing. It
// has the ID 1. edit, when it is not nil, changes its options.
func capTHead(t *testing.T, ns *Namespace, path string, edit func(*nsCaptureOptions), hosts ...string) *headCapture {
	t.Helper()

	o := nsCaptureOptions{snaplen: 1600, window: 100 * time.Millisecond, attribute: nscapture.AttributePort,
		head: hostname, id: 1, token: 1001}
	if edit != nil {
		edit(&o)
	}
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

// capTDeleteAll deletes the captures of ns with the command, waits for their
// members on this host, and returns the rows.
func capTDeleteAll(t *testing.T, ns *Namespace) [][]string {
	t.Helper()

	heads := nsHeads.list(ns.Name)
	var members []*memberCapture
	nsMembers.mu.Lock()
	for k, m := range nsMembers.m {
		if k.ns == ns.Name {
			members = append(members, m)
		}
	}
	nsMembers.mu.Unlock()

	rows := runCmdOK(t, ns, "capture pcap delete namespace all")[0].Tabular
	for _, m := range members {
		polltest.Within(t, "the end of the member", m.wait)
	}
	for _, hc := range heads {
		hc.waitSends()
	}
	settleNSCapture(t)

	return rows
}

// capTCols returns the named columns of a row, each as "name=value".
func capTCols(row []string, names ...string) []string {
	var res []string
	for _, name := range names {
		res = append(res, name+"="+row[slices.Index(nsCaptureHeader, name)])
	}

	return res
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
	capTHead(t, ns, os.DevNull, nil)

	rows := runCmdOK(t, ns, "capture pcap delete namespace 1")[0].Tabular
	if state, err := capTState(t, rows); state != nscapture.StateStopped || err != "" {
		t.Errorf("state %v with error %q, want stopped", state, err)
	}
}

// Bug: a full namespace capture did not show that its file is not complete.
func TestNSCaptureFullFileError(t *testing.T) {
	ns := capTNamespace(t, "nscapture-full-error")
	logged := cliTLog(t)
	hc := capTHead(t, ns, filepath.Join(t.TempDir(), "f"), func(o *nsCaptureOptions) { o.maxSize = 1 }, "ghost")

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

	hc := capTHead(t, ns, filepath.Join(t.TempDir(), "delete"), nil, "ghost")
	rows := runCmdOK(t, ns, "capture pcap delete namespace 1")[0].Tabular
	if state, err := capTState(t, rows); state != nscapture.StateStopped || err != "" {
		t.Errorf("state %v with error %q after the delete, want stopped", state, err)
	}
	ended("the delete", hc)

	hc = capTHead(t, ns, filepath.Join(t.TempDir(), "clear"), nil, "ghost")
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
	hc := capTHead(t, ns, path, nil, hostname)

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
	clearErrs := func() (errs []string) {
		for _, r := range runCmd(t, ns, "clear capture") {
			errs = append(errs, r.Error)
		}
		return errs
	}

	hc := capTHead(t, ns, filepath.Join(t.TempDir(), "closed"), nil)
	if err := hc.file.Close(); err != nil {
		t.Fatal(err)
	}
	runCmdOK(t, ns, "clear capture netflow")
	if nsHeads.get(ns.Name, hc.id) != hc {
		t.Error("clear capture netflow stopped a namespace capture")
	}
	errs := clearErrs()
	if len(errs) != 2 || errs[0] != "" || !strings.HasPrefix(errs[1], "namespace capture 1 failed while it stopped: ") ||
		!strings.Contains(errs[1], "file already closed") {
		t.Errorf("errors %q, want none from the hosts and then the error of the close", errs)
	}

	// the wait ends before the capture does
	nsCaptureStopGrace = 50*time.Millisecond - nsCaptureStopWait
	capTHead(t, ns, filepath.Join(t.TempDir(), "silent"), nil, "ghost")
	if errs := clearErrs(); !slices.Equal(errs, []string{"", "namespace capture 1 did not stop in time"}) {
		t.Errorf("errors %q, want none from the hosts and then the timeout", errs)
	}
}

// Bug: a destroy waited for each capture in turn while it held namespaceLock, and
// it did not log a capture that did not stop in time.
func TestNSCaptureDestroyLogs(t *testing.T) {
	const heads = 10

	capTShort(t, 5*time.Second, time.Second)
	nsCaptureDestroyWait = 200 * time.Millisecond
	logged := cliTLog(t)

	var list []*headCapture
	for id := 1; id <= heads; id++ {
		list = append(list, newTestHead(t, "nscapture-destroy", id, []string{"ghost"}))
	}
	if err := list[0].file.Close(); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	nsCaptureDestroy("nscapture-destroy")
	if d := time.Since(start); d > heads*nsCaptureDestroyWait*3/4 {
		t.Errorf("the destroy of %d captures took %v, want one wait of %v", heads, d, nsCaptureDestroyWait)
	}
	if n := logged("did not stop in time"); n != heads {
		t.Errorf("%d warnings of a timeout, want %d", n, heads)
	}
	if left := nsHeads.list("nscapture-destroy"); len(left) != 0 {
		t.Errorf("%d captures left, want none", len(left))
	}

	// a capture that ends later logs its error
	for _, hc := range list {
		endTestHead(hc, "ghost")
		polltest.Within(t, "the end of the capture", func() { <-hc.done })
	}
	if n := logged("file already closed"); n != 1 {
		t.Errorf("%d log lines with the error of the file, want 1", n)
	}
}

// Bug: a stop of members that do not end waited for each member in turn, with no
// log line.
func TestNSCaptureStopMembersTimeout(t *testing.T) {
	capTShort(t, 50*time.Millisecond, 5*time.Second)
	logged := cliTLog(t)
	taps := make(chan struct{})
	useFakeEdgeBridges(t, map[string]*fakeEdgeBridge{"br": {taps: taps}})
	ns := capTNamespace(t, "nscapture-members-timeout")

	var members []*memberCapture
	var reconciles sync.WaitGroup
	for id := 1; id <= 2; id++ {
		m := newTestMember(t, newTestHead(t, ns.Name, id, nil))
		members = append(members, m)
		reconciles.Add(1)
		go func() {
			defer reconciles.Done()
			if err := m.reconcile(); err != nil {
				t.Error(err)
			}
		}()
		polltest.Until(t, "the reconcile waits for the bridge", func() bool {
			free := m.mu.TryLock()
			if free {
				m.mu.Unlock()
			}
			return !free
		})
	}

	runCmdOK(t, ns, "clear capture")
	if n := logged("a member of a namespace capture of " + ns.Name + " did not stop in time"); n != 1 {
		t.Errorf("%d warnings of a timeout, want 1", n)
	}

	close(taps)
	reconciles.Wait()
	for _, m := range members {
		polltest.Within(t, "the end of the member", m.wait)
	}
}

// Bug: "ns add-hosts" succeeded when a namespace capture did not start on a new
// host.
func TestNSCaptureAddHostsError(t *testing.T) {
	useFakeEdgeBridges(t, map[string]*fakeEdgeBridge{"br": {start: []error{errors.New("mirror limit")}}})
	cliTMesh(t)
	ns := capTNamespace(t, "nscapture-addhosts-error")
	ns.setHosts(map[string]bool{})
	ns.ccServer = &ron.Server{}
	ns.ccAutoUpdate.Store(ccAutoUpdateTrue)
	newTestHead(t, ns.Name, 1, nil)

	want := fmt.Sprintf("namespace capture 1: start on new hosts: %v: bridge br: mirror limit", hostname)
	if got := runCmd(t, ns, "ns add-hosts localhost")[0].Error; got != want {
		t.Errorf("add-hosts: %q, want %q", got, want)
	}
	if !ns.hostSet()[hostname] || !ns.ccServer.AutoUpdate() {
		t.Errorf("hosts %v with auto-update %v, want this host and its setting", ns.hostSet(), ns.ccServer.AutoUpdate())
	}
}

// Bug: a member dropped the errors of the capture and the stream that it stopped.
func TestNSCaptureReconcileStreams(t *testing.T) {
	capTShort(t, 500*time.Millisecond, 5*time.Second)
	logged := cliTLog(t)
	ns := capTNamespace(t, "nscapture-reconcile")
	path := filepath.Join(t.TempDir(), "f")
	hc := capTHead(t, ns, path, func(o *nsCaptureOptions) {
		o.format, o.names = pcapfile.FormatPcapng, true
	}, hostname)

	br := &capTEdge{
		fakeEdgeBridge: &fakeEdgeBridge{},
		info:           bridge.CaptureInfo{KernelDrops: 9},
		applied:        true,
		stopErrs:       []error{errors.New("disk full"), fmt.Errorf("%w: 1", bridge.ErrUnknownCapture)},
	}
	oldNames, oldLookup := nsBridgeNames, nsLookupBridge
	t.Cleanup(func() { nsBridgeNames, nsLookupBridge = oldNames, oldLookup })
	nsBridgeNames = func() []string { return []string{"br_a", "br_gone", "br_other"} }
	nsLookupBridge = func(name string) (edgeBridge, bool) { return br, name != "br_gone" }

	m := newTestMember(t, hc)
	m.opts.bridges = []string{"br_a", "br_gone"}
	m.opts.vlanIDs, m.opts.vms, m.opts.filter = []int{101}, []string{"web"}, "tcp"
	reconcile := func(streams int) {
		t.Helper()
		if err := m.reconcile(); err != nil {
			t.Errorf("reconcile: %v", err)
		}
		if len(m.streams) != streams {
			t.Errorf("%d streams, want %d", len(m.streams), streams)
		}
	}

	reconcile(0) // no taps
	tap := bridge.Tap{Name: "t0", MAC: "00:00:00:00:00:01", VLAN: 101, IP4: "10.0.0.1", Owner: "web"}
	br.taps = []bridge.Tap{tap}
	reconcile(1)
	want := []string{"nscapture-reconcile [101] [web], filter tcp, snaplen 1600, capture-namespace of nscapture-reconcile/" + hostname + "/1"}
	if diff := cmp.Diff(want, br.configs); diff != "" {
		t.Errorf("streams (-want +got):\n%v", diff)
	}

	// a new address and the drops of the capture
	tap.IP4 = "10.0.0.2"
	br.taps = []bridge.Tap{tap}
	reconcile(1)

	// after some time, the bridge gives the state of the mirror
	s := m.streams["br_a"]
	s.started = time.Now().Add(-nsCaptureStatsCheck)
	br.applied = false
	reconcile(1)
	polltest.Until(t, "the error of the stop is logged", func() bool { return logged("bridge br_a: disk full") == 1 })
	reconcile(1)

	rows := runCmdOK(t, ns, "capture pcap delete namespace 1")[0].Tabular
	polltest.Within(t, "the end of the member", m.wait)
	if len(rows) != 2 {
		t.Fatalf("rows %q, want the capture and one stream", rows)
	}
	got := []string{rows[1][1], rows[1][2], rows[1][3], rows[1][4], rows[1][7], rows[1][19]}
	if diff := cmp.Diff([]string{hostname, "br_a", "failed", "1", "9", "Open vSwitch did not apply the mirror"}, got); diff != "" {
		t.Errorf("host, bridge, state, ports, kernel drops, and error of the stream (-want +got):\n%v", diff)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if name := []byte("\x0a\x00\x00\x02web\x00"); !bytes.Contains(data, name) {
		t.Error("the file does not have the new address of the VM")
	}

	// the capture ended at its first stop
	if n := logged("unknown capture"); n != 0 {
		t.Errorf("%d log lines about a capture that ended, want none", n)
	}
	reconcile(1)
	if br.starts != 1 {
		t.Errorf("%d streams started, want 1", br.starts)
	}
}

// A member stops when the head does not know the capture. A stream with an
// Unknown ack sends no more batches.
func TestNSCaptureUnknownAck(t *testing.T) {
	capTShort(t, 500*time.Millisecond, 5*time.Second)
	logged := cliTLog(t)
	useFakeEdgeBridges(t, map[string]*fakeEdgeBridge{"br_a": {}})
	ns := capTNamespace(t, "nscapture-unknown-ack")

	for i, br := range []string{"br_a", "br_none"} {
		m := newTestMember(t, newTestHead(t, ns.Name, i+1, []string{hostname}))
		if err := m.reconcile(); err != nil {
			t.Fatal(err)
		}
		nsCaptureControls <- nscapture.Control{Op: nscapture.OpAck, Namespace: ns.Name, Head: hostname, ID: i + 1, Token: m.key.token,
			Bridge: br, Unknown: true}
		polltest.Within(t, "the stop of the member", func() { <-m.done })
		m.wait()
	}

	var got []string
	for _, row := range runCmdOK(t, ns, "capture pcap delete namespace all")[0].Tabular {
		if row[2] != "" {
			got = append(got, fmt.Sprintf("%v %v %v: %v", row[0], row[2], row[3], row[19]))
		}
	}
	want := []string{"1 br_a failed: batch 1 did not arrive", "2 br_a failed: head does not know the capture"}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("streams (-want +got):\n%v", diff)
	}
	if n := logged(hostname + " does not know the capture"); n != 1 {
		t.Errorf("%d log lines about the stream that did not send its batches, want 1", n)
	}
}

// Bug: a start read the hosts of the capture with no lock, while "ns del-hosts"
// changed them.
func TestNSCaptureStartWhileDelHosts(t *testing.T) {
	const starts = 20

	useFakeEdgeBridges(t, nil)
	ns := capTNamespace(t, "nscapture-start-delhosts")
	dir := t.TempDir()

	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			select {
			case <-stop:
				return
			default:
				nsCaptureDelHosts(ns.Name, []string{"ghost"})
			}
		}
	}()
	for i := range starts {
		if got := runCmd(t, ns, fmt.Sprintf("capture pcap namespace %v/%d", dir, i))[0].Error; got != "" {
			t.Errorf("start %d: %v", i, got)
		}
	}
	close(stop)
	<-stopped

	rows := capTDeleteAll(t, ns)
	if len(rows) != starts {
		t.Errorf("%d rows, want %d", len(rows), starts)
	}
	for _, row := range rows {
		if row[3] != nscapture.StateStopped {
			t.Errorf("row %q, want a stopped capture", row)
		}
	}
}

// Bug: a start that ended after a delete of its capture set the state running.
func TestNSCaptureStopWhileStarting(t *testing.T) {
	ns := capTNamespace(t, "nscapture-stop-starting")
	ns.setHosts(map[string]bool{"ghost": true})

	var hc *headCapture
	capTRun(t, func(string) minicli.Responses {
		hc = nsHeads.list(ns.Name)[0]
		hc.signalStop()
		return minicli.Responses{{Host: "ghost"}}
	})
	runCmdOK(t, ns, "capture pcap namespace "+filepath.Join(t.TempDir(), "f"))

	if state, _ := capTState(t, hc.rows()); state != nscapture.StateStopping {
		t.Errorf("state %v after the start, want %v", state, nscapture.StateStopping)
	}
	if add, _ := hc.addHosts([]string{"other"}); len(add) != 0 {
		t.Errorf("a capture that stops got the hosts %v", add)
	}

	endTestHead(hc, "ghost")
	if state, err := capTState(t, capTDeleteAll(t, ns)); state != nscapture.StateStopped || err != "" {
		t.Errorf("state %v with error %q after the delete, want stopped", state, err)
	}
}

// A namespace capture from the start to the delete, with this host as its member.
func TestNSCaptureStart(t *testing.T) {
	useFakeEdgeBridges(t, map[string]*fakeEdgeBridge{"br": {}})
	ns := capTNamespace(t, "nscapture-start")
	old := *f_iomBase
	*f_iomBase = t.TempDir()
	t.Cleanup(func() { *f_iomBase = old })

	if rows := runCmdOK(t, ns, "capture pcap namespace")[0].Tabular; len(rows) != 0 {
		t.Errorf("captures before the start: %q", rows)
	}

	path := filepath.Join(t.TempDir(), "new", "a.pcap")
	relative := filepath.Join(*f_iomBase, "b.pcap")
	for i, cmd := range []string{
		"capture pcap namespace " + path + ` vlans=101,102 filter="tcp"`,
		"capture pcap namespace b.pcap",
	} {
		if got, want := runCmdOK(t, ns, cmd)[0].Response, fmt.Sprint(i+1); got != want {
			t.Errorf("ID of %q = %q, want %v", cmd, got, want)
		}
	}

	list := runCmdOK(t, ns, "capture pcap namespace")[0]
	var got [][]string
	for _, row := range list.Tabular {
		got = append(got, capTCols(row, "id", "member", "state", "path", "vlans", "filter", "error"))
	}
	want := [][]string{
		{"id=1", "member=", "state=running", "path=" + path, "vlans=101,102", "filter=tcp", "error="},
		{"id=2", "member=", "state=running", "path=" + relative, "vlans=", "filter=", "error="},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("captures (-want +got):\n%v", diff)
	}
	if diff := cmp.Diff(nsCaptureHeader, list.Header); diff != "" {
		t.Errorf("header (-want +got):\n%v", diff)
	}

	// a delete selects a capture by its name or its ID
	if got := runCmdErr(t, ns, "capture pcap delete namespace 7"); got != "no namespace capture 7" {
		t.Errorf("delete of an unknown capture: %q", got)
	}
	heads := nsHeads.list(ns.Name)
	var members []*memberCapture
	for _, hc := range heads {
		members = append(members, nsMembers.get(memberKey{ns: ns.Name, head: hostname, id: hc.id, token: hc.token}))
	}
	for i, target := range []string{path, "b.pcap"} {
		got = nil
		for _, row := range runCmdOK(t, ns, "capture pcap delete namespace "+target)[0].Tabular {
			got = append(got, capTCols(row, "id", "member", "bridge", "state", "ports", "error"))
		}
		id := fmt.Sprintf("id=%d", i+1)
		want := [][]string{
			{id, "member=", "bridge=", "state=stopped", "ports=1", "error="},
			{id, "member=" + hostname, "bridge=br", "state=stopped", "ports=1", "error="},
		}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("rows of the delete of %v (-want +got):\n%v", target, diff)
		}
		polltest.Within(t, "the end of the member", members[i].wait)
		heads[i].waitSends()
	}
	if rows := capTDeleteAll(t, ns); len(rows) != 0 {
		t.Errorf("captures after the deletes: %q", rows)
	}

	for _, p := range []string{path, relative} {
		if b, err := os.ReadFile(p); err != nil || len(b) != 24 {
			t.Errorf("file %v has %d bytes, error %v, want the header of a pcap file", p, len(b), err)
		}
	}
}
