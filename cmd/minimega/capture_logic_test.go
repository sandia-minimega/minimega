// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/internal/bridge"
	"github.com/sandia-minimega/minimega/v2/internal/gonetflow"
	"github.com/sandia-minimega/minimega/v2/internal/polltest"
)

// capTNamespace registers a namespace with an empty list of captures. The IDs of
// its namespace captures start at 1.
func capTNamespace(t *testing.T, name string) *Namespace {
	t.Helper()

	ns := cliTNamespace(t, name)
	ns.captures.m = map[int]capture{}
	ns.captures.counter = NewCounter()
	t.Cleanup(ns.captures.counter.Stop)
	t.Cleanup(func() {
		nsHeads.mu.Lock()
		defer nsHeads.mu.Unlock()
		delete(nsHeads.next, name)
	})

	return ns
}

// capTBridge is a bridge with one netflow object. getErr and destroyErr are the
// errors of GetNetflow and DestroyNetflow.
type capTBridge struct {
	bridgeCaptures
	nf                 *gonetflow.Netflow
	getErr, destroyErr error
}

func (b capTBridge) GetNetflow() (*gonetflow.Netflow, error) { return b.nf, b.getErr }
func (b capTBridge) DestroyNetflow() error                   { return b.destroyErr }

// capTUseBridge makes br each bridge that a capture looks up.
func capTUseBridge(t *testing.T, br capTBridge) {
	t.Helper()

	old := lookupBridge
	t.Cleanup(func() { lookupBridge = old })
	lookupBridge = func(string) (bridgeCaptures, bool) { return br, true }
}

// capTNewOVS is vmTNewOVS with a base folder of the test: a missing base folder
// ends the process.
func capTNewOVS(t *testing.T) *vmTOVS {
	t.Helper()

	old := *f_base
	*f_base = t.TempDir()
	t.Cleanup(func() { *f_base = old })

	return vmTNewOVS(t)
}

// capTTimeout restores the netflow timeout when the test ends.
func capTTimeout(t *testing.T) {
	t.Helper()

	old := captureNFTimeout
	t.Cleanup(func() { captureNFTimeout = old })
}

// Bug: the commands of a namespace used its list of captures with no lock.
func TestCaptureConcurrentCommands(t *testing.T) {
	noBridges(t)
	ns := capTNamespace(t, "capture-concurrent")

	deleted := 0
	nsTRace(
		func(int) { ns.addCapture(&pcapBridgeCapture{pcapCapture: pcapCapture{Bridge: "br"}}) },
		func(int) {
			if err := runCmd(t, ns, "capture")[0].Error; err != "" {
				t.Errorf("capture: %v", err)
			}
		},
		func(i int) {
			if runCmd(t, ns, fmt.Sprintf("capture pcap delete id %d", i))[0].Error == "" {
				deleted++
			}
		},
	)

	if got, want := len(runCmdOK(t, ns, "capture")[0].Tabular), 200-deleted; got != want {
		t.Errorf("%d captures after %d deletes of 200, want %d", got, deleted, want)
	}
}

// capTBlocked is a capture whose stop and row close called and then wait for
// release.
type capTBlocked struct{ called, release chan struct{} }

func (c capTBlocked) Type() string { return "pcap" }

func (c capTBlocked) Stop() error {
	close(c.called)
	<-c.release
	return nil
}

func (c capTBlocked) Row(int) []string {
	close(c.called)
	<-c.release
	return nil
}

// A capture that waits for a drain or a disk does not block the other commands of
// its namespace.
func TestCaptureBlockedCapture(t *testing.T) {
	for name, use := range map[string]func(*captures){
		"stop": func(c *captures) { c.StopAll() },
		"rows": func(c *captures) { c.Rows() },
	} {
		t.Run(name, func(t *testing.T) {
			c := newTestCaptures(t)
			blocked := capTBlocked{make(chan struct{}), make(chan struct{})}
			c.addCapture(blocked)

			done := make(chan struct{})
			go func() {
				defer close(done)
				use(c)
			}()
			defer func() {
				close(blocked.release)
				<-done
			}()

			polltest.Within(t, "the call of the capture", func() { <-blocked.called })
			polltest.Within(t, "the start of another capture", func() { c.addCapture(&pcapBridgeCapture{}) })
		})
	}
}

// Bug: the commands used the capture settings of a namespace with no lock.
func TestCaptureConfigConcurrent(t *testing.T) {
	ns := capTNamespace(t, "capture-config-concurrent")
	ns.VMs.m = map[int]VM{0: captureTestVM("vm0")}
	runCmdOK(t, ns, "capture pcap snaplen 100")

	check := func(who string, snaplen uint32) {
		if snaplen != 100 && snaplen != 200 {
			t.Errorf("%v uses the snaplen %v, want 100 or 200", who, snaplen)
		}
	}

	oldVM, oldBridge := captureVM, captureBridge
	t.Cleanup(func() { captureVM, captureBridge = oldVM, oldBridge })
	captureVM = func(_ *captures, _ VM, _ int, _ string, c bridge.CaptureConfig) (int, error) {
		check("a VM capture", c.SnapLen)
		return 0, nil
	}
	captureBridge = func(_ *captures, _, _ string, c bridge.CaptureConfig) (int, error) {
		check("a bridge capture", c.SnapLen)
		return 0, nil
	}

	run := func(want string, cmds ...string) func(int) {
		return func(i int) {
			cmd := cmds[i%len(cmds)]
			r := runCmd(t, ns, cmd)[0]
			if r.Error != want || (r.Response != "" && !slices.Contains([]string{"100", "200", "raw", "ascii"}, r.Response)) {
				t.Errorf("%v: %q, error %q", cmd, r.Response, r.Error)
			}
		}
	}
	nsTRace(
		run("", "capture pcap snaplen 100", "capture pcap snaplen 200"),
		run("", "capture netflow mode raw", "capture netflow mode ascii"),
		run("", "capture pcap snaplen", "capture netflow mode"),
		run("", "capture pcap vm vm0 0 f", "capture pcap bridge br f"),
		run(`bridge "capt_none" does not exist`, "capture netflow bridge capt_none f", "capture netflow bridge capt_none udp 127.0.0.1:1"),
		func(int) {
			o, err := parseNSCaptureOptions(ns, nil, false)
			if err != nil {
				t.Error(err)
			}
			check("a namespace capture", o.snaplen)
		},
	)
}

// Bug: a second netflow capture to the same socket replaced the writer of the
// first one, and the stop of both then failed.
func TestNetflowSocketTwice(t *testing.T) {
	o := capTNewOVS(t)
	ns := capTNamespace(t, "netflow-socket-twice")

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	cmd := "capture netflow bridge lo tcp " + ln.Addr().String()
	runCmdOK(t, ns, cmd)
	want := fmt.Sprintf("netflow writer tcp:%v already exists", ln.Addr())
	if got := runCmd(t, ns, cmd)[0].Error; got != want {
		t.Errorf("second start: %q, want %q", got, want)
	}
	if rows := runCmdOK(t, ns, "capture")[0].Tabular; len(rows) != 1 {
		t.Errorf("captures %q, want one", rows)
	}

	if got := runCmd(t, ns, "capture netflow delete bridge lo")[0].Error; got != "" {
		t.Errorf("delete: %v", got)
	}
	if _, err := o.br.GetNetflow(); !errors.Is(err, bridge.ErrNoNetflow) {
		t.Errorf("GetNetflow after the delete = %v, want %v", err, bridge.ErrNoNetflow)
	}
}

// Bug: a stop of a netflow capture failed when a bridge destroy had already ended
// the capture.
func TestNetflowStopAlreadyEnded(t *testing.T) {
	refused := errors.New("refused")

	for _, tc := range []struct {
		name               string
		getErr, destroyErr error
		writer             bool // the netflow object has the writer of the capture
		want               error
	}{
		{"no netflow object", bridge.ErrNoNetflow, nil, false, nil},
		{"no writer", nil, nil, false, nil},
		{"the object goes after the writer", nil, bridge.ErrNoNetflow, true, nil},
		{"the destroy fails", nil, refused, true, refused},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nf, _, err := gonetflow.NewNetflow()
			if err != nil {
				t.Fatal(err)
			}
			defer nf.Stop()
			path := filepath.Join(t.TempDir(), "f")
			if tc.writer {
				if err := nf.NewFileWriter(path, gonetflow.RAW, false); err != nil {
					t.Fatal(err)
				}
			}
			capTUseBridge(t, capTBridge{nf: nf, getErr: tc.getErr, destroyErr: tc.destroyErr})

			c := newTestCaptures(t)
			c.addCapture(&netflowCapture{Bridge: "br", Path: path})
			if err := c.StopAll(); !errors.Is(err, tc.want) {
				t.Errorf("StopAll = %v, want %v", err, tc.want)
			}
		})
	}
}

// A stop does not destroy a netflow object that replaced the object of its capture.
func TestNetflowReleaseReplaced(t *testing.T) {
	var objects []*gonetflow.Netflow
	for range 2 {
		nf, _, err := gonetflow.NewNetflow()
		if err != nil {
			t.Fatal(err)
		}
		defer nf.Stop()
		objects = append(objects, nf)
	}

	br := capTBridge{nf: objects[1], destroyErr: errors.New("the new object was destroyed")}
	if err := releaseNetflow(br, objects[0]); err != nil {
		t.Error(err)
	}
}

// Bug: the stop of the last capture on a bridge destroyed the netflow object of a
// capture that started at the same time.
func TestNetflowStartKeepsObject(t *testing.T) {
	o := capTNewOVS(t)
	ns := capTNamespace(t, "netflow-start-keeps")
	dir := t.TempDir()
	second := filepath.Join(dir, "second")

	runCmdOK(t, ns, "capture netflow bridge lo "+filepath.Join(dir, "first"))
	if err := startNetflow("lo", func(nf *gonetflow.Netflow) error {
		runCmdOK(t, ns, "capture netflow delete bridge lo")
		return nf.NewFileWriter(second, gonetflow.RAW, false)
	}); err != nil {
		t.Fatal(err)
	}

	if nf, err := o.br.GetNetflow(); err != nil || !nf.HasWriter() {
		t.Errorf("the netflow object of the new capture is gone: %v", err)
	}
	if err := (&netflowCapture{Bridge: "lo", Path: second}).Stop(); err != nil {
		t.Errorf("stop of the new capture: %v", err)
	}
	if _, err := o.br.GetNetflow(); !errors.Is(err, bridge.ErrNoNetflow) {
		t.Errorf("GetNetflow after the last stop = %v, want %v", err, bridge.ErrNoNetflow)
	}
}

// Captures that start and stop at the same time share the netflow object.
func TestNetflowParallelStarts(t *testing.T) {
	o := capTNewOVS(t)
	ns := capTNamespace(t, "netflow-parallel-starts")
	dir := t.TempDir()

	cliTParallel(8, func(i int) {
		if got := runCmd(t, ns, fmt.Sprintf("capture netflow bridge lo %v/%d", dir, i))[0].Error; got != "" {
			t.Errorf("start %d: %v", i, got)
		}
	})
	if n := strings.Count(o.calls(t), "create NetFlow"); n != 1 {
		t.Errorf("%d netflow objects, want 1", n)
	}

	var stops []capture
	for _, c := range ns.captures.m {
		stops = append(stops, c)
	}
	if len(stops) != 8 {
		t.Fatalf("%d captures, want 8", len(stops))
	}
	cliTParallel(len(stops), func(i int) {
		if err := stops[i].Stop(); err != nil {
			t.Errorf("stop %d: %v", i, err)
		}
	})
	if _, err := o.br.GetNetflow(); !errors.Is(err, bridge.ErrNoNetflow) {
		t.Errorf("GetNetflow after the last stop = %v, want %v", err, bridge.ErrNoNetflow)
	}
}

// Bug: a netflow capture whose file did not open left the netflow object of the
// bridge with its socket and its reader.
func TestNetflowStartFailure(t *testing.T) {
	o := capTNewOVS(t)
	ns := capTNamespace(t, "netflow-start-failure")

	path := filepath.Join(t.TempDir(), "nosuch", "f")
	want := fmt.Sprintf("open %v: no such file or directory", path)
	if got := runCmd(t, ns, "capture netflow bridge lo "+path)[0].Error; got != want {
		t.Errorf("start: %q, want %q", got, want)
	}
	if _, err := o.br.GetNetflow(); !errors.Is(err, bridge.ErrNoNetflow) {
		t.Errorf("GetNetflow = %v, want no netflow object", err)
	}
	if rows := runCmdOK(t, ns, "capture")[0].Tabular; len(rows) != 0 {
		t.Errorf("captures %q, want none", rows)
	}
}

// Bug: "capture netflow timeout" succeeded when Open vSwitch refused the timeout.
func TestNetflowTimeoutError(t *testing.T) {
	o := capTNewOVS(t)
	capTTimeout(t)
	ns := capTNamespace(t, "netflow-timeout-error")
	runCmdOK(t, ns, "capture netflow bridge lo "+filepath.Join(t.TempDir(), "f"))
	t.Cleanup(func() { runCmdOK(t, ns, "clear capture netflow") })

	o.fail(t, "active_timeout")
	got := runCmd(t, ns, "capture netflow timeout 20")[0].Error
	if !strings.HasPrefix(got, "bridge lo: set netflow timeout failed") || !strings.Contains(got, "refused") {
		t.Errorf("timeout 20: %q, want the error of ovs-vsctl", got)
	}

	// a later netflow object uses the timeout
	o.fail(t, "")
	if got := runCmdOK(t, ns, "capture netflow timeout")[0].Response; got != "20" {
		t.Errorf("timeout = %v, want 20", got)
	}
}

// The settings of new captures: a value that is not valid keeps the present one.
func TestCaptureConfigCommands(t *testing.T) {
	ns := capTNamespace(t, "capture-config")

	for get, want := range map[string]string{
		"capture pcap snaplen": "0",
		"capture pcap filter":  "",
		"capture pcap format":  "pcap",
		"capture netflow mode": "raw",
		"capture netflow gzip": "false",
	} {
		if got := runCmdOK(t, ns, get)[0].Response; got != want {
			t.Errorf("default of %v = %q, want %q", get, got, want)
		}
	}

	for _, tc := range []struct{ get, value, err, want string }{
		{"capture pcap snaplen", "128", "", "128"},
		{"capture pcap snaplen", "13", "snaplen must be from 14 to 262144", "128"},
		{"capture pcap snaplen", "262145", "snaplen must be from 14 to 262144", "128"},
		{"capture pcap snaplen", "x", `invalid snaplen "x"`, "128"},
		{"capture pcap snaplen", "0", "", "0"},
		{"capture pcap filter", "tcp", "", "tcp"},
		{"capture pcap filter", `"tcp port eighty"`, "invalid filter", "tcp"},
		{"capture pcap filter", `""`, "", ""},
		{"capture pcap format", "pcapng", "", "pcapng"},
		{"capture pcap format", "text", "invalid format", "pcapng"},
		{"capture netflow mode", "ascii", "", "ascii"},
		{"capture netflow mode", "raw", "", "raw"},
		{"capture netflow gzip", "true", "", "true"},
		{"capture netflow gzip", "false", "", "false"},
	} {
		cmd := tc.get + " " + tc.value
		if got := runCmd(t, ns, cmd)[0].Error; (got == "") != (tc.err == "") || !strings.Contains(got, tc.err) {
			t.Errorf("%v: error %q, want %q", cmd, got, tc.err)
		}
		if got := runCmdOK(t, ns, tc.get)[0].Response; got != tc.want {
			t.Errorf("after %v: %q, want %q", cmd, got, tc.want)
		}
	}
}

func TestClearCapture(t *testing.T) {
	noBridges(t)

	for cmd, want := range map[string][]string{
		"clear capture pcap":    {"netflow"},
		"clear capture netflow": {"pcap", "pcap"},
		"clear capture":         nil,
	} {
		ns := capTNamespace(t, "clear-capture")
		ns.addCapture(&pcapBridgeCapture{pcapCapture: pcapCapture{Bridge: "br"}})
		ns.addCapture(&pcapVMCapture{pcapCapture: pcapCapture{Bridge: "br"}, VM: captureTestVM("vm0")})
		ns.addCapture(&netflowCapture{Bridge: "br", Path: "f"})

		runCmdOK(t, ns, cmd)
		var got []string
		for _, row := range runCmdOK(t, ns, "capture")[0].Tabular {
			got = append(got, row[1])
		}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("types of the captures after %v (-want +got):\n%v", cmd, diff)
		}
	}
}
