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
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/internal/bridge"
	"github.com/sandia-minimega/minimega/v2/internal/meshage"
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
// the result of each StopCapture call, which waits until release is closed.
// configs records the streams.
type capTEdge struct {
	*fakeEdgeBridge
	taps     []bridge.Tap
	info     bridge.CaptureInfo
	applied  bool
	release  chan struct{}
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
	<-b.release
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

// capTClock is a clock that the test moves.
type capTClock struct{ now time.Time }

func (c *capTClock) Now() time.Time { return c.now }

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

	rows := runCmd(t, ns, "capture pcap delete namespace 1")[0].Tabular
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
	hc := capTFIFOHead(t, ns)

	runCmdErr(t, ns, "capture pcap delete namespace 1")
	polltest.Within(t, "the end of the capture", func() { <-hc.done })
	if state, err := capTState(t, hc.rows()); state != nscapture.StateFailed || !strings.Contains(err, "i/o timeout") {
		t.Errorf("state %v with error %q, want failed with the timeout of the write", state, err)
	}
}

// capTFIFOHead is capTHead with a FIFO that nobody reads and more packets than the
// FIFO holds.
func capTFIFOHead(t *testing.T, ns *Namespace) *headCapture {
	t.Helper()

	path := filepath.Join(t.TempDir(), "fifo")
	if err := syscall.Mkfifo(path, 0o644); err != nil {
		t.Fatal(err)
	}
	hc := capTHead(t, ns, path, nil, hostname)
	now := time.Now()
	hc.inbox <- headBatch(hc, 0, 1, now, slices.Repeat([]time.Time{now.Add(-time.Second)}, 5000)...)

	return hc
}

// Bug: the write to a FIFO that nobody reads ended only after the stop of the
// capture returned, so the stop did not have the error of the write.
func TestNSCaptureFIFOStopError(t *testing.T) {
	// no wait for the final batches; the write ends 2.5 s before the stop returns
	capTShort(t, -2400*time.Millisecond, 5*time.Second)
	ns := capTNamespace(t, "nscapture-fifo-error")

	capTFIFOHead(t, ns)
	rows := runCmd(t, ns, "capture pcap delete namespace 1")[0].Tabular
	if state, err := capTState(t, rows); state != nscapture.StateFailed || !strings.Contains(err, "i/o timeout") {
		t.Errorf("state %v with error %q after the delete, want failed with the timeout of the write", state, err)
	}

	capTFIFOHead(t, ns)
	resps := runCmd(t, ns, "clear capture")
	if got := resps[len(resps)-1].Error; !strings.HasPrefix(got, "namespace capture 1 failed while it stopped: ") || !strings.Contains(got, "i/o timeout") {
		t.Errorf("clear capture: %q, want the timeout of the write", got)
	}
}

// Bug: a stop of more than one capture sometimes reported a capture that ended in
// time as one that did not, and it then lost the error of the capture.
func TestNSCaptureEndedBeforeDeadline(t *testing.T) {
	hc := &headCapture{ns: "nscapture-ended", id: 1, done: make(chan struct{})}
	close(hc.done)

	for i := range 100 {
		if !hc.waitStop(time.Now().Add(-time.Second)) {
			t.Fatalf("wait %d: a capture that ended did not stop in time", i)
		}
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

	const wait = 200 * time.Millisecond

	// the wait ends before the captures do
	capTShort(t, 5*time.Second, wait-5*time.Second)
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
	if d := time.Since(start); d > heads*wait*3/4 {
		t.Errorf("the destroy of %d captures took %v, want one wait of %v", heads, d, wait)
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
	hc := newTestHead(t, ns.Name, 1, nil)

	want := fmt.Sprintf("namespace capture 1: start on new hosts: %v: bridge br: mirror limit", hostname)
	if got := runCmd(t, ns, "ns add-hosts localhost")[0].Error; got != want {
		t.Errorf("add-hosts: %q, want %q", got, want)
	}
	if !ns.hostSet()[hostname] || !ns.ccServer.AutoUpdate() {
		t.Errorf("hosts %v with auto-update %v, want this host and its setting", ns.hostSet(), ns.ccServer.AutoUpdate())
	}

	// Bug: a second add-hosts did not start the capture on the host
	runCmdOK(t, ns, "ns add-hosts localhost")
	m := nsMembers.get(memberKey{ns: ns.Name, head: hostname, id: hc.id, token: hc.token})
	if m == nil || !slices.Equal(hc.getHosts(), []string{hostname}) {
		t.Fatalf("after a second add-hosts, the capture has the hosts %v and the member %v, want this host", hc.getHosts(), m)
	}
	stopTestMember(t, m)
}

// A host whose member started stays in the capture when another host fails.
func TestNSCaptureAddHostsPart(t *testing.T) {
	fail := true
	cmds := capTRun(t, func(string) minicli.Responses {
		if fail {
			return minicli.Responses{{Host: "h1"}, {Host: "h2", Error: "mirror limit"}}
		}
		return minicli.Responses{{Host: "h2"}, {Host: "h3"}}
	})
	ns := capTNamespace(t, "nscapture-addhosts-part")
	hc := capTHead(t, ns, filepath.Join(t.TempDir(), "f"), nil, "h1", "h2", "h3")
	hosts := []string{"h1", "h2", "h3"}
	hc.delHosts(hosts)
	t.Cleanup(func() { hc.delHosts(hosts) }) // the end of the capture does not wait for them

	want := "namespace capture 1: start on new hosts: h2: mirror limit; h3: no response"
	if err := nsCaptureAddHosts(ns, hosts); err == nil || err.Error() != want {
		t.Errorf("first add: %v, want %v", err, want)
	}
	if got := hc.getHosts(); !slices.Equal(got, []string{"h1"}) {
		t.Errorf("hosts after the first add: %v, want h1", got)
	}

	fail = false
	if err := nsCaptureAddHosts(ns, hosts); err != nil {
		t.Errorf("second add: %v", err)
	}
	if got := hc.getHosts(); !slices.Equal(got, hosts) {
		t.Errorf("hosts after the second add: %v, want %v", got, hosts)
	}
	got := cmds()
	if len(got) != 2 || !strings.Contains(got[1], `mesh send "h2","h3" `) || !strings.HasSuffix(got[1], " gen=2") {
		t.Errorf("commands %q, want a second start on h2 and h3 only", got)
	}
}

// An error of mesh send has the name of this host, whose member did start. The log
// has the error.
func TestNSCaptureAddHostsMeshError(t *testing.T) {
	capTRun(t, func(cmd string) minicli.Responses {
		if strings.HasPrefix(cmd, "mesh send") {
			return minicli.Responses{{Host: hostname, Error: "mesh failed"}}
		}
		return minicli.Responses{{Host: hostname}}
	})
	logged := cliTLog(t)
	ns := capTNamespace(t, "nscapture-addhosts-mesh-error")
	hc := newTestHead(t, ns.Name, 1, nil)
	t.Cleanup(func() { hc.delHosts([]string{hostname}) })

	const want = "namespace capture 1: start on new hosts: h1: no response"
	if err := nsCaptureAddHosts(ns, []string{hostname, "h1"}); err == nil || err.Error() != want {
		t.Errorf("add: %v, want %v", err, want)
	}
	if got := hc.getHosts(); !slices.Equal(got, []string{hostname}) {
		t.Errorf("hosts after the add: %v, want this host", got)
	}
	if n := logged(`mesh send to "h1": mesh failed`); n != 1 {
		t.Errorf("%d log lines with the error of mesh send, want 1", n)
	}
}

// net2TRows returns the member, state, and error of each row of the captures of ns.
func net2TRows(t *testing.T, ns *Namespace) []string {
	t.Helper()

	var res []string
	for _, row := range runCmdOK(t, ns, "capture pcap namespace")[0].Tabular {
		res = append(res, row[1]+"|"+row[3]+"|"+row[19])
	}
	return res
}

// Bug: a start did not show a host that gives no response, and a time limit of
// the mesh made the start fail. The stop waited for the final batch of the host.
func TestNSCaptureStartSilentHost(t *testing.T) {
	sender := &flakySender{}
	old := nsHeadSender
	nsHeadSender = sender
	t.Cleanup(func() { nsHeadSender = old })
	stops := func() map[string]uint64 {
		sender.mu.Lock()
		defer sender.mu.Unlock()
		res := map[string]uint64{}
		for i, body := range sender.bodies {
			if c := body.(nscapture.Control); c.Op == nscapture.OpStop {
				res[sender.hosts[i]] = c.Gen
			}
		}
		sender.bodies, sender.hosts = nil, nil
		return res
	}

	resps := minicli.Responses{{Host: "h1"}, {Host: "h3", Error: "timed out"}, {Host: "h4", Error: "left the mesh before it answered"}}
	cmds := capTRun(t, func(string) minicli.Responses { return resps })
	logged := cliTLog(t)
	ns := capTNamespace(t, "nscapture-start-silent")
	ns.setHosts(map[string]bool{"h1": true, "h2": true, "h3": true, "h4": true})

	runCmdOK(t, ns, "capture pcap namespace "+filepath.Join(t.TempDir(), "f"))
	hc := nsHeads.list(ns.Name)[0]
	check := func(when string, hosts []string, want ...string) {
		t.Helper()
		if diff := cmp.Diff(append([]string{"|running|"}, want...), net2TRows(t, ns)); diff != "" {
			t.Errorf("rows %v (-want +got):\n%v", when, diff)
		}
		if got := hc.getHosts(); !slices.Equal(got, hosts) {
			t.Errorf("hosts %v: %v, want %v", when, got, hosts)
		}
	}
	check("after the start", []string{"h1"}, "h2|failed|no response", "h3|failed|no response", "h4|failed|no response")
	if n := logged("does not run on these hosts, which gave no response: h2, h3, h4"); n != 1 {
		t.Errorf("%d warnings about the silent hosts, want 1", n)
	}

	// the member of a silent host that starts late stops
	hc.waitSends()
	if diff := cmp.Diff(map[string]uint64{"h2": 0, "h3": 0, "h4": 0}, stops()); diff != "" {
		t.Errorf("stops after the start (-want +got):\n%v", diff)
	}
	late := headBatch(hc, 0, 1, time.Now(), time.Now())
	late.Host = "h2"
	hc.inbox <- late
	polltest.Until(t, "the head stops the late member", func() bool {
		sender.mu.Lock()
		defer sender.mu.Unlock()
		return slices.ContainsFunc(sender.bodies, func(b any) bool { return b.(nscapture.Control).Unknown })
	})
	check("after a late batch", []string{"h1"}, "h2|failed|no response", "h3|failed|no response", "h4|failed|no response")

	nsCaptureDelHosts(ns.Name, []string{"h4"})
	resps = minicli.Responses{{Host: "h3"}}
	want := "namespace capture 1: start on new hosts: h2: no response"
	if err := nsCaptureAddHosts(ns, []string{"h1", "h2", "h3"}); err == nil || err.Error() != want {
		t.Errorf("add: %v, want %v", err, want)
	}
	check("after ns del-hosts and ns add-hosts", []string{"h1", "h3"}, "h2|failed|no response")
	if got := cmds(); len(got) != 2 || !strings.Contains(got[1], `mesh send "h2","h3" `) || !strings.HasSuffix(got[1], " gen=1") {
		t.Errorf("commands %q, want a second start on h2 and h3 only", got)
	}
	live := headBatch(hc, 1, 1, time.Now(), time.Now())
	live.Host = "h3"
	hc.inbox <- live
	polltest.Until(t, "the stream of h3", func() bool { return len(net2TRows(t, ns)) == 3 })
	check("after a batch of h3", []string{"h1", "h3"}, "h2|failed|no response", "h3|running|")

	hc.waitSends()
	stops()
	endTestHead(hc, "h1")
	hc.inbox <- &nscapture.Batch{Namespace: hc.ns, Head: hostname, ID: hc.id, Token: hc.token, Gen: 1, Host: "h3", Final: true}
	start := time.Now()
	rows := capTDeleteAll(t, ns)
	if d := time.Since(start); d > nsCaptureStopWait/2 {
		t.Errorf("the delete took %v, want no wait for the silent host", d)
	}
	if len(rows) != 3 || rows[0][3] != nscapture.StateStopped || rows[1][1] != "h2" || rows[1][19] != "no response" || rows[2][3] != nscapture.StateStopped {
		t.Errorf("final rows %q, want a stopped capture, the silent host, and a stopped stream", rows)
	}
	if diff := cmp.Diff(map[string]uint64{"h1": 0, "h2": 1, "h3": 1}, stops()); diff != "" {
		t.Errorf("stops of the delete (-want +got):\n%v", diff)
	}
}

// Bug: when mesh send could not reach one host, the start failed on all hosts, and
// the version check named this host. A host with no route or no answer is silent.
func TestNSCaptureStartMesh(t *testing.T) {
	nsTRegistry(t) // the version check of kn1 makes the active namespace
	useFakeEdgeBridges(t, nil)
	net := meshTStart(t)
	meshTPeer(t, net, "kn1", meshTRemote("kn1"))
	net.Join("dead", nil)
	net.Join("hung", nil)
	net.SetHook(func(_, to string, _ interface{}) (bool, error) {
		if to == "dead" {
			return false, errors.New("no ACK from dead")
		}
		return true, nil
	})
	meshTTimeout(t, 500*time.Millisecond)
	ns := capTNamespace(t, "nscapture-start-mesh")
	ns.setHosts(map[string]bool{"kn1": true, "dead": true, "hung": true, "gone": true})

	runCmdOK(t, ns, "capture pcap namespace "+filepath.Join(t.TempDir(), "f"))
	want := []string{"|running|", "dead|failed|no response", "gone|failed|no response", "hung|failed|no response"}
	if diff := cmp.Diff(want, net2TRows(t, ns)); diff != "" {
		t.Errorf("rows (-want +got):\n%v", diff)
	}
	hc := nsHeads.list(ns.Name)[0]
	if got := hc.getHosts(); !slices.Equal(got, []string{"kn1"}) {
		t.Errorf("hosts %v, want kn1", got)
	}

	// the member of kn1 runs in this process
	if m := nsMembers.get(memberKey{ns: ns.Name, head: hostname, id: hc.id, token: hc.token}); m == nil {
		t.Error("kn1 has no member")
	} else {
		m.requestStop("")
		polltest.Within(t, "the end of the member", m.wait)
	}
	endTestHead(hc, "kn1")
	capTDeleteAll(t, ns)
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
		release:        make(chan struct{}),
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

	// the member waits for the stop of the capture
	var released atomic.Bool
	time.AfterFunc(50*time.Millisecond, func() {
		released.Store(true)
		close(br.release)
	})
	polltest.Within(t, "the stop of the capture", m.wait)
	if !released.Load() {
		t.Error("the wait for the member ended before the stop of its capture")
	}
	if n := logged("bridge br_a: disk full"); n != 1 {
		t.Errorf("%d log lines with the error of the stop, want 1", n)
	}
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

	// a member that stopped does not start a stream on another bridge
	m.opts.bridges = nil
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
	br := &fakeEdgeBridge{}
	useFakeEdgeBridges(t, map[string]*fakeEdgeBridge{"br": br})
	cliTMesh(t)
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

	// the captures run on this host
	runCmdOK(t, ns, "ns add-hosts localhost")
	br.mu.Lock()
	if br.starts != 2 {
		t.Errorf("%d streams after add-hosts, want 2", br.starts)
	}
	br.mu.Unlock()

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

// The mesh gives a batch to its head and a stop to its member.
func TestNSCaptureDeliver(t *testing.T) {
	hc := newTestHead(t, "nscapture-deliver", 1, nil)
	m := newTestMember(t, hc)

	if nsCaptureDeliver(&meshage.Message{Body: "another body"}) {
		t.Error("another body was taken as a capture message")
	}

	now := time.Now()
	if !nsCaptureDeliver(&meshage.Message{Body: *headBatch(hc, 0, 1, now, now.Add(-time.Second))}) {
		t.Error("a batch was not taken")
	}
	polltest.Until(t, "the head has the packet", func() bool {
		hc.mu.Lock()
		defer hc.mu.Unlock()
		return hc.sum.Packets == 1
	})

	stop := nscapture.Control{Op: nscapture.OpStop, Namespace: hc.ns, Head: hostname, ID: hc.id, Token: hc.token}
	if !nsCaptureDeliver(&meshage.Message{Body: stop}) {
		t.Error("a stop was not taken")
	}
	polltest.Within(t, "the stop of the member", func() { <-m.done })
	m.wait()
}

// The mesh does not wait for the capture code: a full queue drops the message.
func TestNSCaptureDrop(t *testing.T) {
	hc := newTestHead(t, "nscapture-drop", 1, nil)
	m := newTestMember(t, hc)

	// the two loops read their channels before they handle these messages
	nsCaptureControls <- nscapture.Control{Op: nscapture.OpStop, Namespace: hc.ns, Head: hostname, ID: hc.id, Token: hc.token}
	polltest.Within(t, "the stop of the member", func() { <-m.done })
	m.wait()
	if _, err := nsCaptureStopHead(hc.ns, Wildcard, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	hc.waitSends()
	settleNSCapture(t)

	oldInbox, oldControls := nsCaptureInbox, nsCaptureControls
	t.Cleanup(func() { nsCaptureInbox, nsCaptureControls = oldInbox, oldControls })
	nsCaptureInbox, nsCaptureControls = make(chan *nscapture.Batch), make(chan nscapture.Control)
	nsCaptureDropLog.Store(0)
	logged := cliTLog(t)

	before := nsCaptureDropped.Load()
	polltest.Within(t, "the delivery to full queues", func() {
		for range 3 {
			for _, body := range []any{nscapture.Batch{}, nscapture.Control{}} {
				if !nsCaptureDeliver(&meshage.Message{Body: body}) {
					t.Errorf("%T was not taken", body)
				}
			}
		}
	})
	if n := nsCaptureDropped.Load() - before; n != 6 {
		t.Errorf("%d drops, want 6", n)
	}
	if batches, all := logged("dropped a batch message"), logged("dropped a "); batches != 1 || all != 1 {
		t.Errorf("%d log lines about batches and %d in total, want 1 and 1", batches, all)
	}
}

func TestNSCaptureSendNoRoute(t *testing.T) {
	setTestHostname()
	cliTMesh(t)

	none := &meshage.Node{}
	for _, tc := range []struct {
		node       meshNode
		host, want string
	}{
		{nil, "ghost", "meshage is not running"},
		{none, "ghost", "no route to ghost"},
		{none, "", "cannot mesh send yourself"},
	} {
		meshageNode = tc.node
		if err := (nsSender{}).Send(tc.host, nscapture.Batch{}); err == nil || err.Error() != tc.want {
			t.Errorf("Send(%q) with the node %v = %v, want %v", tc.host, tc.node != nil, err, tc.want)
		}
	}
}

// An error of a mesh node for "capture pcap namespace" refuses the start. A node
// with no answer does not.
func TestNSCaptureVersionGate(t *testing.T) {
	old := nsPeers
	t.Cleanup(func() { nsPeers = old })
	nsPeers = func() []string { return []string{"h1", "h2", "h3"} }

	resps := minicli.Responses{{Host: "h3", Error: "invalid command"}, {Host: "h2"}, {Host: "h1", Error: "invalid command"}}
	cmds := capTRun(t, func(string) minicli.Responses { return resps })
	ns := capTNamespace(t, "nscapture-gate")

	path := filepath.Join(t.TempDir(), "f")
	want := "mesh nodes h1, h3 do not support namespace captures; every node, relays included, must support them"
	if got := runCmd(t, ns, "capture pcap namespace "+path)[0].Error; got != want {
		t.Errorf("start: %q, want %q", got, want)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the refused start made its file: %v", err)
	}

	resps = minicli.Responses{{Host: "h1"}, {Host: "h2", Error: "timed out"}}
	if err := nsCaptureVersionGate(); err != nil {
		t.Errorf("with one good answer: %v", err)
	}

	// mesh send gives only its own error, so ask each node
	resps = minicli.Responses{{Host: hostname, Error: "no ACK from h1"}}
	if err := nsCaptureVersionGate(); err != nil {
		t.Errorf("with an error of mesh send: %v", err)
	}
	want = "||mesh send %v capture pcap namespace"
	var cmdsWant []string
	for _, to := range []string{"all", "all", "all", `"h1"`, `"h2"`, `"h3"`} {
		cmdsWant = append(cmdsWant, fmt.Sprintf(want, to))
	}
	if diff := cmp.Diff(cmdsWant, cmds()); diff != "" {
		t.Errorf("commands (-want +got):\n%v", diff)
	}
}

// An ack that does not reach the member does not stop the later acks.
func TestNSCaptureAckFails(t *testing.T) {
	sender := &flakySender{fails: 1}
	old := nsHeadSender
	nsHeadSender = sender
	t.Cleanup(func() { nsHeadSender = old })
	hc := newTestHead(t, "nscapture-ack-fails", 1, nil)

	now := time.Now()
	hc.inbox <- headBatch(hc, 0, 1, now)
	polltest.Until(t, "the first ack fails", func() bool {
		sender.mu.Lock()
		defer sender.mu.Unlock()
		return sender.fails == 0
	})
	hc.inbox <- headBatch(hc, 0, 2, now)

	var acks []uint64
	polltest.Until(t, "the head sends the second ack", func() bool {
		sender.mu.Lock()
		defer sender.mu.Unlock()
		for _, body := range sender.bodies {
			acks = append(acks, body.(nscapture.Control).Seq)
		}
		return len(acks) > 0
	})
	if !slices.Equal(acks, []uint64{2}) {
		t.Errorf("acks of the batches %v, want 2", acks)
	}
}

func TestNSCaptureStartErrors(t *testing.T) {
	capTShort(t, 50*time.Millisecond, 5*time.Second)
	cmds := capTRun(t, func(cmd string) minicli.Responses {
		if strings.HasPrefix(cmd, "mesh send") {
			return minicli.Responses{{Host: "h2", Error: "timed out"}, {Host: "h1", Error: "mirror limit"}}
		}
		return minicli.Responses{{Host: hostname}}
	})
	ns := capTNamespace(t, "nscapture-start-errors")
	ns.setHosts(map[string]bool{hostname: true, "h1": true, "h2": true})
	other := capTNamespace(t, "nscapture-start-other")
	dir := t.TempDir()
	used := filepath.Join(dir, "used")
	capTHead(t, other, used, nil)

	for _, tc := range []struct{ args, err string }{
		{"snaplen=99", errFilenameOption.Error()},
		{dir + "/x colour=red", "unknown option: colour"},
		{"/dev/null/x/y", "mkdir /dev/null: not a directory"},
		{dir, "open " + dir + ": is a directory"},
		{used, "file " + used + " is in use by another capture"},
		{"/dev/full", "write /dev/full: no space left on device"},
	} {
		if got := runCmd(t, ns, "capture pcap namespace "+tc.args)[0].Error; got != tc.err {
			t.Errorf("start with %v: %q, want %q", tc.args, got, tc.err)
		}
	}
	if got := cmds(); len(got) != 0 {
		t.Errorf("commands of the starts that failed on this host: %q, want none", got)
	}

	path := filepath.Join(dir, "f")
	if got, want := runCmd(t, ns, "capture pcap namespace "+path)[0].Error, "h1: mirror limit; h2: no response"; got != want {
		t.Errorf("start on hosts that fail: %q, want %q", got, want)
	}
	args := fmt.Sprintf(`capture pcap namespace %v snaplen=1600 head=%v id=N token=N format=pcap filter=`, path, hostname)
	want := []string{
		"nscapture-start-errors|nscapture-start-errors|" + args,
		`nscapture-start-errors|nscapture-start-errors|mesh send "h1","h2" namespace "nscapture-start-errors" ` + args,
	}
	var got []string
	for _, cmd := range cmds() {
		got = append(got, regexp.MustCompile(` (id|token)=[0-9]+`).ReplaceAllString(cmd, " $1=N"))
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("commands (-want +got):\n%v", diff)
	}

	capTDeleteAll(t, ns)
}

func TestNSCaptureFullAndFailed(t *testing.T) {
	ns := capTNamespace(t, "nscapture-full-failed")

	for _, tc := range []struct {
		state, err string
		packets    string
		close      bool
	}{
		{nscapture.StateFull, "file reached maxsize 100", "1", false},
		{nscapture.StateFailed, "file already closed", "2", true},
	} {
		t.Run(tc.state, func(t *testing.T) {
			hc := capTHead(t, ns, filepath.Join(t.TempDir(), "f"), func(o *nsCaptureOptions) {
				if !tc.close {
					o.maxSize = 100 // the header and one record
				}
			}, hostname)
			if tc.close {
				if err := hc.file.Close(); err != nil {
					t.Fatal(err)
				}
			}

			now := time.Now()
			hc.inbox <- headBatch(hc, 0, 1, now, now.Add(-time.Second), now.Add(-time.Second))
			capTWaitState(t, hc, tc.state)
			endTestHead(hc, hostname)
			polltest.Within(t, "the end of the capture", func() { <-hc.done })

			row := runCmdOK(t, ns, "capture pcap namespace")[0].Tabular[0]
			if row[3] != tc.state || !strings.Contains(row[19], tc.err) || row[5] != tc.packets {
				t.Errorf("row %q, want %v with %v packets and the error %q", row, tc.state, tc.packets, tc.err)
			}

			// the error was in the list before the clear
			for _, r := range runCmd(t, ns, "clear capture") {
				if r.Error != "" {
					t.Errorf("clear capture: %v", r.Error)
				}
			}
		})
	}
}

// A stream that sends nothing makes the capture stalled until its next batch.
func TestNSCaptureStalledState(t *testing.T) {
	setTestHostname()
	clock := &capTClock{now: time.Now()}
	w, err := pcapfile.NewClassic(&bytes.Buffer{}, bridge.DefaultSnapLen)
	if err != nil {
		t.Fatal(err)
	}
	hc := &headCapture{ns: "nscapture-stalled", id: 1, token: 5, state: nscapture.StateRunning}
	hc.merger = nscapture.NewMerger(nscapture.MergerConfig{Namespace: hc.ns, ID: hc.id, Token: hc.token}, w, clock)

	for i, tc := range []struct {
		after time.Duration
		batch bool
		want  string
	}{
		{0, true, nscapture.StateRunning},
		{nscapture.StallTimeout - time.Millisecond, false, nscapture.StateRunning},
		{time.Millisecond, false, nscapture.StateStalled},
		{time.Second, false, nscapture.StateStalled},
		{0, true, nscapture.StateRunning},
	} {
		clock.now = clock.now.Add(tc.after)
		if tc.batch {
			hc.merger.Add(headBatch(hc, 0, uint64(i+1), clock.now))
		}
		hc.snapshot()
		if hc.state != tc.want {
			t.Errorf("step %d: state %v, want %v", i, hc.state, tc.want)
		}
	}
}

// The loop of a member logs a reconcile that fails, and stops the member when
// the head is gone for a long time.
func TestNSCaptureLoop(t *testing.T) {
	capTShort(t, 5*time.Second, time.Second)
	cliTMesh(t)
	logged := cliTLog(t)
	idle := &fakeEdgeBridge{start: slices.Repeat([]error{bridge.ErrNoEdgePorts}, 10000)}
	useFakeEdgeBridges(t, map[string]*fakeEdgeBridge{"br": {start: []error{errors.New("mirror limit")}}, "br_idle": idle})
	sender := &flakySender{}
	oldSender := nsCaptureSender
	nsCaptureSender = sender
	t.Cleanup(func() { nsCaptureSender = oldSender })
	setTestHostname()

	start := func(head string, seen time.Time, br string) *memberCapture {
		m := &memberCapture{
			key:      memberKey{ns: "nscapture-loop", head: head, id: 1, token: 5},
			opts:     nsCaptureOptions{bridges: []string{br}, token: 5},
			streams:  map[string]*memberStream{},
			headSeen: seen,
			stop:     make(chan struct{}),
			done:     make(chan struct{}),
		}
		stopTestMember(t, m)
		m.running.Add(1)
		go func() {
			defer m.running.Done()
			m.loop()
		}()
		return m
	}

	// the start of the stream fails one time
	failed := start(hostname, time.Now(), "br")
	polltest.Until(t, "the error of the reconcile is logged", func() bool { return logged("bridge br: mirror limit") == 1 })
	failed.requestStop("")
	polltest.Within(t, "the end of the member", failed.wait)

	// a head that is gone for a short time
	waits := start("gone", time.Now(), "br_idle")
	polltest.Until(t, "the member reconciles", func() bool {
		idle.mu.Lock()
		defer idle.mu.Unlock()
		return idle.starts >= 3
	})
	select {
	case <-waits.done:
		t.Error("the member stopped before the orphan timeout")
	default:
	}
	waits.requestStop("")
	polltest.Within(t, "the end of the member", waits.wait)

	orphan := start("gone", time.Now().Add(-nscapture.OrphanTimeout), "br_idle")
	polltest.Within(t, "the stop of the orphan", orphan.wait)

	var errs []string
	for _, body := range sender.bodies {
		if b := body.(nscapture.Batch); b.Final && b.Bridge == "" {
			errs = append(errs, b.Err)
		}
	}
	if diff := cmp.Diff([]string{"", "", "orphaned: head gone"}, errs); diff != "" {
		t.Errorf("errors of the final batches (-want +got):\n%v", diff)
	}
}

func TestNSCaptureMemberErrors(t *testing.T) {
	capTShort(t, 50*time.Millisecond, time.Second)
	logged := cliTLog(t)
	useFakeEdgeBridges(t, nil)
	ns := capTNamespace(t, "nscapture-member-errors")

	// a member start needs the options that only a head gives
	c := minicli.MustCompile("capture pcap namespace f")
	c.SetNamespace(ns.Name)
	c.SetSource(SourceMeshage)
	for resps := range runCommands(c) {
		if resps[0].Error == "" {
			t.Error("a member start with no head succeeded")
		}
	}
	nsMembers.mu.Lock()
	for k := range nsMembers.m {
		if k.ns == ns.Name {
			t.Errorf("member %v runs after the failed start", k)
		}
	}
	nsMembers.mu.Unlock()

	// the head does not take the final batch
	oldSender := nsCaptureSender
	nsCaptureSender = &flakySender{fails: 1 << 30}
	t.Cleanup(func() { nsCaptureSender = oldSender })
	m := newTestMember(t, newTestHead(t, ns.Name, 1, nil))
	m.requestStop("")
	polltest.Within(t, "the end of the member", m.wait)
	if n := logged("final batch to " + hostname + ": no route"); n != 1 {
		t.Errorf("%d log lines about the final batch, want 1", n)
	}
}

// Bug: "capture pcap delete namespace" succeeded when a capture failed while it
// stopped or did not stop in time, and the capture left the list.
func TestNSCaptureDeleteError(t *testing.T) {
	capTShort(t, 500*time.Millisecond, 5*time.Second)
	ns := capTNamespace(t, "nscapture-delete-error")
	del := func(want, state string) {
		t.Helper()
		r := runCmd(t, ns, "capture pcap delete namespace 1")[0]
		if (want == "") != (r.Error == "") || !strings.HasPrefix(r.Error, want) {
			t.Errorf("delete: %q, want %q", r.Error, want)
		}
		if got, _ := capTState(t, r.Tabular); got != state {
			t.Errorf("state %v after the delete, want %v", got, state)
		}
		if listed := len(runCmdOK(t, ns, "capture pcap namespace")[0].Tabular) > 0; listed != (want != "") {
			t.Errorf("after the error %q, the capture is in the list: %v", r.Error, listed)
		}
	}

	hc := capTHead(t, ns, filepath.Join(t.TempDir(), "closed"), nil)
	if err := hc.file.Close(); err != nil {
		t.Fatal(err)
	}
	del("namespace capture 1 failed while it stopped: ", nscapture.StateFailed)
	del("", nscapture.StateFailed)

	// the wait ends before the capture does
	nsCaptureStopGrace = 50*time.Millisecond - nsCaptureStopWait
	hc = capTHead(t, ns, filepath.Join(t.TempDir(), "silent"), nil, "ghost")
	del("namespace capture 1 did not stop in time", nscapture.StateStopping)
	endTestHead(hc, "ghost")
	polltest.Within(t, "the end of the capture", func() { <-hc.done })
	del("", nscapture.StateStopped)
}

// Bug: the destroy of a namespace did not wait for the end of a capture with a
// host that does not answer, so the file could lose its last records.
func TestNSCaptureDestroyWaits(t *testing.T) {
	capTShort(t, 300*time.Millisecond, 5*time.Second)
	nsCaptureDestroyWait = 10 * time.Millisecond
	hc := newTestHead(t, "nscapture-destroy-waits", 1, []string{"ghost"})

	nsCaptureDestroy(hc.ns)
	select {
	case <-hc.done:
	default:
		t.Error("the destroy returned before the end of the capture")
	}
}

// Bug: "clear capture" from another node kept the namespace captures of this node.
func TestClearCaptureMesh(t *testing.T) {
	capTShort(t, 500*time.Millisecond, 5*time.Second)
	ns := capTNamespace(t, "nscapture-clear-mesh")
	clearMesh := func(cmd string) string {
		return meshageExec(meshageCommand{Command: minicli.Command{Original: cmd, Source: SourceMeshage, Namespace: ns.Name}}).Error
	}

	hc := capTHead(t, ns, filepath.Join(t.TempDir(), "good"), nil)
	if err := clearMesh("clear capture netflow"); err != "" || nsHeads.get(ns.Name, hc.id) != hc {
		t.Errorf("clear capture netflow stopped a namespace capture, error %q", err)
	}
	if err := clearMesh("clear capture"); err != "" || nsHeads.get(ns.Name, hc.id) != nil {
		t.Errorf("clear capture kept the namespace capture, error %q", err)
	}

	for _, cmd := range []string{"clear capture", "clear capture pcap"} {
		hc = capTHead(t, ns, filepath.Join(t.TempDir(), "closed"), nil)
		if err := hc.file.Close(); err != nil {
			t.Fatal(err)
		}
		if err := clearMesh(cmd); !strings.HasPrefix(err, "namespace capture 1 failed while it stopped: ") {
			t.Errorf("%v: %q, want the error of the close", cmd, err)
		}
	}
}

// Bug: "ns run clear capture" stopped the namespace captures of the other hosts and
// kept those of this node.
func TestClearCaptureNSRun(t *testing.T) {
	capTShort(t, 500*time.Millisecond, 5*time.Second)
	ns := capTNamespace(t, "nscapture-clear-run")

	hc := capTHead(t, ns, filepath.Join(t.TempDir(), "good"), nil)
	runCmdOK(t, ns, "ns run clear capture netflow")
	if nsHeads.get(ns.Name, hc.id) != hc {
		t.Error("ns run clear capture netflow stopped a namespace capture")
	}
	runCmdOK(t, ns, "ns run clear capture")
	if nsHeads.get(ns.Name, hc.id) != nil {
		t.Error("ns run clear capture kept the namespace capture")
	}

	// a plain clear also runs its command on this node, which is not a second stop
	for _, cmd := range []string{"ns run clear capture", "clear capture"} {
		hc = capTHead(t, ns, filepath.Join(t.TempDir(), "closed"), nil)
		if err := hc.file.Close(); err != nil {
			t.Fatal(err)
		}
		if got := runCmdErr(t, ns, cmd); !strings.HasPrefix(got, "namespace capture 1 failed while it stopped: ") {
			t.Errorf("%v: %q, want the error of the close", cmd, got)
		}
		if nsHeads.get(ns.Name, hc.id) != hc {
			t.Errorf("%v removed the capture that failed while it stopped", cmd)
		}
	}
}

// Bug: after a delete of a capture whose file does not answer, "ns del-hosts" waited
// for the end of the capture and held the lock of its namespace.
func TestNSCaptureDelHostsLate(t *testing.T) {
	capTShort(t, 50*time.Millisecond, 0)
	ns := capTNamespace(t, "nscapture-delhosts-late")

	// nothing reads the channels, as when the merger waits for its file
	hc := &headCapture{ns: ns.Name, id: 1, hosts: []string{hostname, "ghost"},
		stop: make(chan struct{}), done: make(chan struct{}), late: make(chan struct{})}
	nsHeads.add(hc)
	t.Cleanup(func() {
		nsHeads.remove(ns.Name, hc.id)
		hc.waitSends()
	})
	end := sync.OnceFunc(func() { close(hc.done) })
	t.Cleanup(end)

	for range 2 {
		if got := runCmdErr(t, ns, "capture pcap delete namespace 1"); got != "namespace capture 1 did not stop in time" {
			t.Errorf("delete: %q, want the timeout", got)
		}
	}
	var got string
	polltest.Within(t, "ns del-hosts", func() { got = runCmd(t, ns, "ns del-hosts localhost,ghost")[0].Error })
	if hosts := hc.getHosts(); got != "" || len(hosts) != 0 {
		t.Errorf("ns del-hosts: %q, and the capture has the hosts %v, want none", got, hosts)
	}

	end()
	runCmdOK(t, ns, "capture pcap delete namespace 1")
	if nsHeads.get(ns.Name, hc.id) != nil {
		t.Error("a delete after the end of the capture kept it")
	}
}

// Bug: a member that did not get the stop of its capture continued after a delete
// that failed, because the head still knew the capture.
func TestNSCaptureLostStop(t *testing.T) {
	old := nsHeadSender
	nsHeadSender = &flakySender{} // the stops do not reach the member
	t.Cleanup(func() { nsHeadSender = old })
	ns := capTNamespace(t, "nscapture-lost-stop")
	hc := capTHead(t, ns, filepath.Join(t.TempDir(), "closed"), nil)
	m := newTestMember(t, hc)

	if err := hc.file.Close(); err != nil {
		t.Fatal(err)
	}
	runCmdErr(t, ns, "capture pcap delete namespace 1")
	if nsHeads.get(ns.Name, hc.id) != hc {
		t.Fatal("the delete that failed removed the capture")
	}

	nsCaptureInbox <- headBatch(hc, 0, 1, time.Now())
	polltest.Within(t, "the stop of the member after its next batch", func() { <-m.done })
	m.wait()
}
