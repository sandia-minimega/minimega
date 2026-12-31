// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/internal/bridge"
	"github.com/sandia-minimega/minimega/v2/internal/gonetflow"
	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/internal/testenv"
	"github.com/sandia-minimega/minimega/v2/internal/vlans"
)

// capTNamespace registers a namespace with an empty list of captures. The IDs of
// its namespace captures start at 1.
func capTNamespace(t *testing.T, name string) *Namespace {
	t.Helper()

	ns := cliTNamespace(t, name)
	capTCaptures(t, ns)
	t.Cleanup(func() {
		nsHeads.mu.Lock()
		defer nsHeads.mu.Unlock()
		delete(nsHeads.next, name)
	})

	return ns
}

// capTBase gives the test a base folder, where a failed bridge command writes the
// bridges file, and an Open vSwitch with no bridge.
func capTBase(t *testing.T) {
	t.Helper()

	nsTTool(t, "ovs-vsctl", "exit 2")

	old := *f_base
	*f_base = t.TempDir()
	t.Cleanup(func() { *f_base = old })
}

// capTCaptures gives ns an empty list of captures.
func capTCaptures(t *testing.T, ns *Namespace) {
	t.Helper()

	ns.captures.m = map[int]capture{}
	ns.captures.counter = NewCounter()
	t.Cleanup(ns.captures.counter.Stop)
}

// capTBridge is a bridge with one capture and one netflow object. getErr and
// destroyErr are the errors of GetNetflow and DestroyNetflow.
type capTBridge struct {
	bridgeCaptures
	info               bridge.CaptureInfo
	nf                 *gonetflow.Netflow
	getErr, destroyErr error
}

func (b capTBridge) CaptureInfo(int) (bridge.CaptureInfo, bool) { return b.info, true }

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
	capTBase(t)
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
				if err := nf.NewFileWriter(path, gonetflow.RAW, false, nil); err != nil {
					t.Fatal(err)
				}
			}
			capTUseBridge(t, capTBridge{nf: nf, getErr: tc.getErr, destroyErr: tc.destroyErr})

			c := newTestCaptures(t)
			c.addCapture(&netflowCapture{Bridge: "br", Path: path, nf: nf})
			if err := c.StopAll(); !errors.Is(err, tc.want) {
				t.Errorf("StopAll = %v, want %v", err, tc.want)
			}
		})
	}
}

// Bug: a netflow capture whose bridge was destroyed while it opened its output
// started, and its writer never ended.
func TestNetflowStartDuringDestroy(t *testing.T) {
	capTNewOVS(t)
	ns := capTNamespace(t, "netflow-start-destroy")
	path := filepath.Join(t.TempDir(), "f")

	err := startNetflow("lo", func(nf *gonetflow.Netflow) error {
		runCmdOK(t, ns, "bridge destroy lo")
		return nf.NewFileWriter(path, gonetflow.RAW, false, nil)
	})
	if want := "netflow writer " + path + ": netflow object is stopped"; err == nil || err.Error() != want {
		t.Errorf("start = %v, want %v", err, want)
	}

	// capTNewOVS destroys the bridge at the end
	if _, err := bridges.Get("lo"); err != nil {
		t.Fatal(err)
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
	var object *gonetflow.Netflow
	if err := startNetflow("lo", func(nf *gonetflow.Netflow) error {
		object = nf
		runCmdOK(t, ns, "capture netflow delete bridge lo")
		return nf.NewFileWriter(second, gonetflow.RAW, false, nil)
	}); err != nil {
		t.Fatal(err)
	}

	if nf, err := o.br.GetNetflow(); err != nil || !nf.HasWriter() {
		t.Errorf("the netflow object of the new capture is gone: %v", err)
	}
	if err := (&netflowCapture{Bridge: "lo", Path: second, nf: object}).Stop(); err != nil {
		t.Errorf("stop of the new capture: %v", err)
	}
	if _, err := o.br.GetNetflow(); !errors.Is(err, bridge.ErrNoNetflow) {
		t.Errorf("GetNetflow after the last stop = %v, want %v", err, bridge.ErrNoNetflow)
	}
}

// Bug: after a bridge was destroyed and made again, the delete of an old capture
// ended the capture of a different namespace to the same file.
func TestNetflowStopAfterNewBridge(t *testing.T) {
	capTNewOVS(t)
	old, other := capTNamespace(t, "netflow-old-bridge"), capTNamespace(t, "netflow-new-bridge")
	path := filepath.Join(t.TempDir(), "f")

	runCmdOK(t, old, "capture netflow bridge lo "+path)
	runCmdOK(t, old, "bridge destroy lo")
	if _, err := bridges.Get("lo"); err != nil {
		t.Fatal(err)
	}
	runCmdOK(t, other, "capture netflow bridge lo "+path)

	runCmdOK(t, old, "clear capture netflow")
	rows := runCmd(t, other, "capture")[0].Tabular
	if len(rows) != 1 || rows[0][6] != "running" {
		t.Errorf("captures of the other namespace = %q, want one that runs", rows)
	}
	runCmdOK(t, other, "clear capture netflow")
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

	path := filepath.Join(os.DevNull, "x", "f")
	want := "mkdir /dev/null: not a directory"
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
		ns.addCapture(&netflowCapture{Bridge: "br", Path: "f", nf: &gonetflow.Netflow{}})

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

// Bug: on a node that is not a host of the namespace, the list, the delete, and the
// clear of captures skipped the captures of the node.
func TestCaptureHeadNotHost(t *testing.T) {
	noBridges(t)

	for _, isHost := range []bool{true, false} {
		t.Run(fmt.Sprintf("host=%v", isHost), func(t *testing.T) {
			ns := nsTNew(t, "capture-head")
			net := meshTStart(t)
			other := meshTHost(t, net, ns, "kn1")
			near, far := captureTestVM("near"), captureTestVM("far")
			ns.VMs.m[1], other.VMs.m[1] = near, far
			ns.addCapture(&pcapVMCapture{pcapCapture: pcapCapture{Bridge: "br"}, VM: near})
			ns.addCapture(&pcapBridgeCapture{pcapCapture: pcapCapture{Bridge: "br"}})
			ns.addCapture(&netflowCapture{Bridge: "br", Path: "f", nf: &gonetflow.Netflow{}})
			other.addCapture(&pcapVMCapture{pcapCapture: pcapCapture{Bridge: "br"}, VM: far})
			if !isHost {
				runCmdOK(t, ns, "ns del-hosts "+hostname)
			}

			run := func(cmd string, want ...string) {
				t.Helper()

				if diff := cmp.Diff(want, meshTRows(runCmd(t, ns, cmd))); diff != "" {
					t.Errorf("%v: responses (-want +got):\n%v", cmd, diff)
				}
			}
			list := func(want ...string) {
				t.Helper()

				var got []string
				for _, r := range runCmdOK(t, ns, "capture") {
					for _, row := range r.Tabular {
						got = append(got, r.Host+" "+row[1]+" "+row[2])
					}
				}
				slices.Sort(got)
				if diff := cmp.Diff(want, got); diff != "" {
					t.Errorf("captures (-want +got):\n%v", diff)
				}
			}
			me := hostname

			list("kn1 pcap far:0", me+" netflow ", me+" pcap ", me+" pcap near:0")
			run("capture pcap delete vm none", me+"||vm not found: none")
			run("capture pcap delete vm near 0", me+"||")
			run("capture pcap delete vm near", me+"||no capture for VM near")
			run("capture pcap delete vm far", "kn1||")
			list(me+" netflow ", me+" pcap ")
			run("clear capture pcap", "kn1||", me+"||")
			list(me + " netflow ")
			run("clear capture", "kn1||", me+"||")
			list()
			if isHost {
				return
			}

			// only the hosts answer when this node has no captures
			run("capture", "kn1||")
			run("clear capture", "kn1||")
			run("capture pcap delete vm near", me+"||vm not found: near")

			// a start is only for the VMs of the hosts
			ns.addCapture(&pcapVMCapture{pcapCapture: pcapCapture{Bridge: "br"}, VM: near})
			run("capture pcap vm near 0 f", me+"||vm not found: near")

			ns.setHosts(nil)
			list(me + " pcap near:0")
			run("capture pcap delete vm near", me+"||")
			run("capture pcap delete vm near", me+"||namespace has no hosts")
		})
	}
}

func TestCaptureRowsRunning(t *testing.T) {
	capTUseBridge(t, capTBridge{info: bridge.CaptureInfo{
		Path: "/f.pcapng", Format: "pcapng", State: bridge.CaptureRunning, Start: time.Unix(1, 0),
		Config:  bridge.CaptureConfig{SnapLen: 99, Filter: "tcp"},
		Packets: 1, Bytes: 2, KernelDrops: 3, Size: 4,
	}})
	ns := capTNamespace(t, "capture-rows")
	ns.addCapture(&pcapVMCapture{pcapCapture: pcapCapture{Bridge: "br"}, VM: captureTestVM("vm0"), Interface: 2})
	nf, _, err := gonetflow.NewNetflow()
	if err != nil {
		t.Fatal(err)
	}
	defer nf.Stop()
	if err := nf.NewFileWriter(os.DevNull, gonetflow.ASCII, true, nil); err != nil {
		t.Fatal(err)
	}
	ns.addCapture(&netflowCapture{Bridge: "br", Path: os.DevNull, netflowConfig: netflowConfig{Mode: gonetflow.ASCII, Compress: true}, nf: nf})

	want := [][]string{
		{"br", "pcap", "vm0:2", "", "", "0", "running", "pcapng", "99", "tcp", "1", "2", "3", "4", "1970-01-01T00:00:01Z", "", "/f.pcapng"},
		{"br", "netflow", "", "ascii", "true", "1", "running", "", "", "", "", "", "", "", "", "", os.DevNull},
	}
	r := runCmdOK(t, ns, "capture")[0]
	if diff := cmp.Diff(want, r.Tabular); diff != "" {
		t.Errorf("rows (-want +got):\n%v", diff)
	}
	if diff := cmp.Diff(captureHeader, r.Header); diff != "" {
		t.Errorf("header (-want +got):\n%v", diff)
	}
}

func TestCaptureCommandErrors(t *testing.T) {
	noBridges(t)
	capTBase(t)
	ns := capTNamespace(t, "capture-errors")
	ns.VMs.m = map[int]VM{0: captureTestVM("vm0")}
	ns.addCapture(&netflowCapture{Bridge: "br", Path: "f", nf: &gonetflow.Netflow{}})

	for _, tc := range []struct{ cmd, err string }{
		{"capture pcap delete id x", "invalid capture ID: `x`"},
		{"capture pcap delete id 4", "no capture with ID 4"},
		{"capture pcap delete id 0", "capture 0 is not a pcap capture"},
		{"capture pcap delete bridge br", "no pcap capture on bridge br"},
		{"capture netflow delete bridge other", "no netflow capture on bridge other"},
		{"capture pcap delete vm vm0 x", "invalid interface: `x`"},
		{"capture pcap delete vm vm0 1", "no capture on interface 1 of VM vm0"},
		{"capture pcap delete vm vm0", "no capture for VM vm0"},
		{"capture pcap delete vm 0", "no capture for VM 0"},
		{"capture pcap delete vm 7", "vm not found: 7"},
		{"capture pcap vm vm0 x f", "invalid interface: `x`"},
		{"capture pcap vm nope 0 f", "vm not found: nope"},
		{"capture pcap vm vm0 0 snaplen=99", errFilenameOption.Error()},
		{"capture pcap vm vm0 0 f ports=edge", "option ports is not supported for vm captures"},
		{"capture pcap bridge br snaplen=99", errFilenameOption.Error()},
		{"capture pcap bridge br f direction=in", "option direction is not supported for bridge captures"},
		{"capture pcap bridge capt_none f", `bridge "capt_none" does not exist`},
		{"capture netflow bridge capt_none udp 127.0.0.1:1", `bridge "capt_none" does not exist`},
		{"capture netflow timeout x", `strconv.ParseUint: parsing "x": invalid syntax`},
	} {
		if got := runCmd(t, ns, tc.cmd)[0].Error; got != tc.err {
			t.Errorf("%v: error %q, want %q", tc.cmd, got, tc.err)
		}
	}

	// "all" can match no capture
	runCmdOK(t, ns, "capture pcap delete vm all")
	runCmdOK(t, ns, "capture pcap delete bridge all")
	if rows := runCmdOK(t, ns, "capture")[0].Tabular; len(rows) != 1 {
		t.Errorf("captures %q, want the netflow capture", rows)
	}
}

func TestCaptureOnBridge(t *testing.T) {
	testenv.RequirePrivileged(t, "ovs-vsctl")

	const name = "mmcap_br"
	br, err := bridges.Get(name)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := bridges.DestroyBridge(name); err != nil {
			t.Errorf("destroy %v: %v", name, err)
		}
	})
	tap, err := br.CreateHostTap("mmcap_tap0", 101)
	if err != nil {
		t.Fatal(err)
	}

	ns := vmcTNamespace(t, vmTKVM(t, 1, "vm0",
		NetConfig{Alias: "lan1", VLAN: 101, Bridge: name, Tap: tap, IP4: "10.0.0.1"},
		NetConfig{VLAN: DisconnectedVLAN},
		NetConfig{VLAN: 101, Bridge: name, Tap: "gone"},
	))
	capTCaptures(t, ns)
	dir := t.TempDir()
	vmFile, brFile := filepath.Join(dir, "vm.pcapng"), filepath.Join(dir, "br.pcap")

	runCmdOK(t, ns, "capture pcap vm vm0 0 "+vmFile+" format=pcapng")
	runCmdOK(t, ns, "capture pcap bridge "+name+" "+brFile)
	list := func() (res []string) {
		for _, row := range runCmdOK(t, ns, "capture")[0].Tabular {
			res = append(res, fmt.Sprintf("%v %v %q %v %v", row[5], row[0], row[2], row[6], row[16]))
		}
		return res
	}
	want := []string{
		fmt.Sprintf("0 %v %q running %v", name, "vm0:0", vmFile),
		fmt.Sprintf("1 %v %q running %v", name, "", brFile),
	}
	if diff := cmp.Diff(want, list()); diff != "" {
		t.Errorf("captures (-want +got):\n%v", diff)
	}

	for _, tc := range []struct{ cmd, err string }{
		{"capture pcap vm vm0 1 " + dir + "/x", "interface 1 of vm0 is disconnected"},
		{"capture pcap vm vm0 2 " + dir + "/x", "unknown tap on bridge mmcap_br: gone"},
		{"capture pcap vm vm0 9 " + dir + "/x", "no such interface"},
		{"capture pcap bridge " + name + " " + brFile, "file " + brFile + " is in use by another capture"},
	} {
		if got := runCmd(t, ns, tc.cmd)[0].Error; !strings.Contains(got, tc.err) {
			t.Errorf("%v: error %q, want %q", tc.cmd, got, tc.err)
		}
	}
	if diff := cmp.Diff([]string{name}, cliTSuggest("capture pcap bridge mmcap")); diff != "" {
		t.Errorf("suggestions for the bridge (-want +got):\n%v", diff)
	}
	if got := cliTSuggest("capture pcap delete id "); len(got) != 0 {
		t.Errorf("suggestions for the ID: %q, want none", got)
	}

	runCmdOK(t, ns, "capture pcap delete vm vm0 0")
	if diff := cmp.Diff(want[1:], list()); diff != "" {
		t.Errorf("captures after the delete of the VM (-want +got):\n%v", diff)
	}
	runCmdOK(t, ns, "capture pcap delete id 1")
	if got := list(); len(got) != 0 {
		t.Errorf("captures after the deletes: %q", got)
	}

	b, err := os.ReadFile(vmFile)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"vm0 interface 0, VLAN lan1 (101)", "minimega capture of VM vm0 in namespace vmc-test", "\x0a\x00\x00\x01vm0\x00"} {
		if !strings.Contains(string(b), s) {
			t.Errorf("the file of the VM capture does not have %q", s)
		}
	}
}

// Bug: a VM capture made the destroyed bridge of its VM again and then failed.
func TestCaptureVMNoBridge(t *testing.T) {
	o := capTNewOVS(t)
	ns := capTNamespace(t, "capture-vm-no-bridge")
	ns.VMs.m = map[int]VM{1: vmTKVM(t, 1, "vm0", NetConfig{VLAN: 101, Bridge: "capt_br", Tap: "t0"})}

	o.fail(t, "br-exists")
	o.calls(t)
	if got, want := runCmd(t, ns, "capture pcap vm vm0 0 f")[0].Error, `bridge "capt_br" does not exist`; got != want {
		t.Errorf("start with no bridge: %q, want %q", got, want)
	}
	if calls := o.calls(t); strings.Contains(calls, "add-br") {
		t.Errorf("the start made the bridge: %q", calls)
	}
	if rows := runCmdOK(t, ns, "capture")[0].Tabular; len(rows) != 0 {
		t.Errorf("captures %q, want none", rows)
	}
}

func TestNetflowCaptureCommands(t *testing.T) {
	o := capTNewOVS(t)
	capTTimeout(t)
	ns := capTNamespace(t, "netflow-commands")
	path := filepath.Join(t.TempDir(), "f")

	collector, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer collector.Close()

	runCmdOK(t, ns, "capture netflow timeout 33")
	runCmdOK(t, ns, "capture netflow mode ascii")
	o.fail(t, "create NetFlow")
	if got := runCmd(t, ns, "capture netflow bridge lo "+path)[0].Error; !strings.HasPrefix(got, "enable netflow failed") {
		t.Errorf("start with a failed ovs-vsctl: %q", got)
	}
	o.fail(t, "")

	o.calls(t)
	runCmdOK(t, ns, "capture netflow bridge lo udp "+collector.LocalAddr().String())
	runCmdOK(t, ns, "capture netflow bridge lo "+path)
	calls := o.calls(t)
	if strings.Count(calls, "create NetFlow") != 1 || !strings.Contains(calls, "active-timeout=33") {
		t.Errorf("ovs-vsctl calls %q, want one netflow object with the timeout 33", calls)
	}
	var got []string
	for _, row := range runCmdOK(t, ns, "capture")[0].Tabular {
		got = append(got, strings.Join([]string{row[5], row[0], row[1], row[3], row[16]}, " "))
	}
	want := []string{"0 lo netflow ascii udp:" + collector.LocalAddr().String(), "1 lo netflow ascii " + path}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("captures (-want +got):\n%v", diff)
	}

	// a flow goes to both writers
	nf, err := o.br.GetNetflow()
	if err != nil {
		t.Fatal(err)
	}
	c, err := net.Dial("udp", fmt.Sprintf("127.0.0.1:%d", nf.GetPort()))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	flow := make([]byte, gonetflow.NETFLOW_HEADER_LEN+gonetflow.NETFLOW_RECORD_LEN)
	flow[1], flow[3] = 5, 1
	if _, err := c.Write(flow); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 1024)
	if err := collector.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	n, _, err := collector.ReadFrom(buf)
	if err != nil || !strings.Contains(string(buf[:n]), "0.0.0.0:0\t<->\t0.0.0.0:0") {
		t.Errorf("the collector got %q, %v, want one flow", buf[:n], err)
	}

	// the captures leave the list, also when the bridge keeps the object
	o.fail(t, "clear Bridge")
	if got := runCmd(t, ns, "capture netflow delete bridge lo")[0].Error; !strings.HasPrefix(got, "destroy netflow failed") {
		t.Errorf("delete with a failed ovs-vsctl: %q", got)
	}
	o.fail(t, "")
	if rows := runCmdOK(t, ns, "capture")[0].Tabular; len(rows) != 0 {
		t.Errorf("captures after the delete: %q", rows)
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != string(buf[:n]) {
		t.Errorf("the file has %q, %v, want %q", b, err, buf[:n])
	}

	// a delete gives the error of the file, and the object goes
	runCmdOK(t, ns, "capture netflow gzip true")
	runCmdOK(t, ns, "capture netflow bridge lo /dev/full")
	if got := runCmd(t, ns, "capture netflow delete bridge lo")[0].Error; got != "write /dev/full: no space left on device" {
		t.Errorf("delete of a capture to a full disk: %q", got)
	}
	if _, err := o.br.GetNetflow(); !errors.Is(err, bridge.ErrNoNetflow) {
		t.Errorf("GetNetflow after the last delete = %v, want %v", err, bridge.ErrNoNetflow)
	}
}

func TestParseCaptureVLANs(t *testing.T) {
	vmTVLANs(t)
	if err := vlans.Default.AddAlias("capture-vlans", "lan1", 101); err != nil {
		t.Fatal(err)
	}

	for in, want := range map[string]struct {
		ids []int
		err string
	}{
		"lan1,,102": {ids: []int{101, 102}},
		",":         {err: "vlans= needs one or more VLANs"},
		"lan2":      {err: "unknown VLAN lan2 in namespace capture-vlans"},
		"4096":      {err: "invalid VLAN 4096: use 1 to 4095"},
	} {
		ids, err := parseCaptureVLANs("capture-vlans", in)
		if diff := cmp.Diff(want.ids, ids); diff != "" || (err == nil) != (want.err == "") || (err != nil && err.Error() != want.err) {
			t.Errorf("%q: %v, %v, want %v, %q", in, ids, err, want.ids, want.err)
		}
	}
}

// capTFlow sends one flow to the netflow object nf.
func capTFlow(t *testing.T, nf *gonetflow.Netflow) {
	t.Helper()

	c, err := net.Dial("udp", fmt.Sprintf("127.0.0.1:%d", nf.GetPort()))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	flow := make([]byte, gonetflow.NETFLOW_HEADER_LEN+gonetflow.NETFLOW_RECORD_LEN)
	flow[1], flow[3] = 5, 1
	if _, err := c.Write(flow); err != nil {
		t.Fatal(err)
	}
}

// Bug: a netflow row was "running" after a write error and after the destroy of
// its bridge.
func TestNetflowRowFailed(t *testing.T) {
	o := capTNewOVS(t)
	ns := capTNamespace(t, "netflow-row-failed")
	path := filepath.Join(t.TempDir(), "f")
	rows := func() (res []string) {
		for _, row := range runCmdOK(t, ns, "capture")[0].Tabular {
			res = append(res, strings.Join([]string{row[16], row[6], row[15]}, "|"))
		}
		return res
	}

	runCmdOK(t, ns, "capture netflow bridge lo "+path)
	runCmdOK(t, ns, "capture netflow bridge lo /dev/full")
	if diff := cmp.Diff([]string{path + "|running|", "/dev/full|running|"}, rows()); diff != "" {
		t.Errorf("captures after the start (-want +got):\n%v", diff)
	}

	nf, err := o.br.GetNetflow()
	if err != nil {
		t.Fatal(err)
	}
	capTFlow(t, nf)
	polltest.Until(t, "the write to /dev/full fails", func() bool { return nf.WriterError("/dev/full") != nil })
	want := []string{path + "|running|", "/dev/full|failed|write /dev/full: no space left on device"}
	if diff := cmp.Diff(want, rows()); diff != "" {
		t.Errorf("captures after the write error (-want +got):\n%v", diff)
	}

	// the destroy gives the error of /dev/full
	if got := runCmd(t, ns, "bridge destroy lo")[0].Error; got != "write /dev/full: no space left on device" {
		t.Errorf("bridge destroy: %q", got)
	}
	gone := []string{path + "|failed|bridge lo is gone", "/dev/full|failed|bridge lo is gone"}
	if diff := cmp.Diff(gone, rows()); diff != "" {
		t.Errorf("captures after the destroy (-want +got):\n%v", diff)
	}

	// the file is free, and a new capture does not change the old rows
	if o.br, err = bridges.Get("lo"); err != nil {
		t.Fatal(err)
	}
	runCmdOK(t, ns, "capture netflow bridge lo "+path)
	if diff := cmp.Diff(append(gone, path+"|running|"), rows()); diff != "" {
		t.Errorf("captures after a new start (-want +got):\n%v", diff)
	}
	runCmdOK(t, ns, "capture netflow delete bridge lo")
}

// Bug: the row of a netflow socket said that the output is compressed.
func TestNetflowSocketCompress(t *testing.T) {
	capTNewOVS(t)
	ns := capTNamespace(t, "netflow-socket-compress")

	runCmdOK(t, ns, "capture netflow gzip true")
	runCmdOK(t, ns, "capture netflow bridge lo udp 127.0.0.1:9")
	runCmdOK(t, ns, "capture netflow bridge lo "+filepath.Join(t.TempDir(), "f"))
	var got []string
	for _, row := range runCmdOK(t, ns, "capture")[0].Tabular {
		got = append(got, row[4])
	}
	if diff := cmp.Diff([]string{"false", "true"}, got); diff != "" {
		t.Errorf("compress of the socket and the file (-want +got):\n%v", diff)
	}
	runCmdOK(t, ns, "clear capture netflow")
}

// Bug: a netflow capture emptied the file of a running capture, and it did not
// make the folder of its file.
func TestNetflowFileInUse(t *testing.T) {
	o := capTNewOVS(t)
	ns := capTNamespace(t, "netflow-file-in-use")
	path := filepath.Join(t.TempDir(), "new", "f")
	start := "capture netflow bridge lo " + path

	runCmdOK(t, ns, start)
	want := "file " + path + " is in use by another capture"
	if got := runCmdErr(t, ns, start); got != want {
		t.Errorf("second start: %q, want %q", got, want)
	}
	if _, err := bridge.ClaimCapturePath(path); err == nil || err.Error() != want {
		t.Errorf("a pcap capture to the file: %v, want %v", err, want)
	}
	runCmdOK(t, ns, "capture netflow delete bridge lo")

	// the file of a pcap capture
	release, err := bridge.ClaimCapturePath(path)
	if err != nil {
		t.Fatalf("the file is not free after the delete: %v", err)
	}
	if err := os.WriteFile(path, []byte("pcap"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := runCmdErr(t, ns, start); got != want {
		t.Errorf("start to the file of a pcap capture: %q, want %q", got, want)
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "pcap" {
		t.Errorf("the file of the pcap capture has %q, %v", b, err)
	}
	if _, err := o.br.GetNetflow(); !errors.Is(err, bridge.ErrNoNetflow) {
		t.Errorf("GetNetflow after the refused start = %v, want %v", err, bridge.ErrNoNetflow)
	}
	release()

	// a start that fails does not keep the file
	o.fail(t, "create NetFlow")
	runCmdErr(t, ns, start)
	o.fail(t, "")
	long := filepath.Join(filepath.Dir(path), strings.Repeat("a", 256))
	for _, tc := range []struct{ bad, want string }{
		{filepath.Join(path, "x"), "mkdir " + path + ": not a directory"},
		{long, "open " + long + ": file name too long"},
	} {
		for range 2 {
			if got := runCmdErr(t, ns, "capture netflow bridge lo "+tc.bad); got != tc.want {
				t.Errorf("start with a bad file: %q, want %q", got, tc.want)
			}
		}
	}
	runCmdOK(t, ns, start)
	runCmdOK(t, ns, "capture netflow delete bridge lo")
}

// Bug: a delete of a VM capture did not take the ID or the UUID of the VM. With
// no interface, a delete stops each capture of the VM.
func TestCaptureDeleteVMID(t *testing.T) {
	noBridges(t)
	ns := capTNamespace(t, "capture-delete-vm-id")
	ns.VMs.m = map[int]VM{}
	for id := 3; id <= 5; id++ {
		vm := vmTKVM(t, id, fmt.Sprintf("vm%d", id))
		vm.UUID = fmt.Sprintf("uuid-%d", id)
		ns.VMs.m[id] = vm
		for iface := range 2 {
			ns.addCapture(&pcapVMCapture{pcapCapture: pcapCapture{Bridge: "br"}, VM: vm, Interface: iface})
		}
	}
	left := func() (res []string) {
		for _, row := range runCmdOK(t, ns, "capture")[0].Tabular {
			res = append(res, row[2])
		}
		return res
	}

	for _, tc := range []struct {
		target string
		want   []string
	}{
		{"3 1", []string{"vm3:0", "vm4:0", "vm4:1", "vm5:0", "vm5:1"}},
		{"4 0", []string{"vm3:0", "vm4:1", "vm5:0", "vm5:1"}},
		{"uuid-4", []string{"vm3:0", "vm5:0", "vm5:1"}},
		{"vm5", []string{"vm3:0"}},
		{"vm3 0", nil},
	} {
		runCmdOK(t, ns, "capture pcap delete vm "+tc.target)
		if diff := cmp.Diff(tc.want, left()); diff != "" {
			t.Errorf("captures after the delete of %v (-want +got):\n%v", tc.target, diff)
		}
	}
}

// The list, a delete, and a clear of captures see only their own namespace, also
// for equal VM names. The IDs of each namespace start at 0, and none comes back.
func TestCapturePerNamespace(t *testing.T) {
	noBridges(t)
	old := captureVM
	t.Cleanup(func() { captureVM = old })
	captureVM = func(c *captures, vm VM, iface int, _ string, _ bridge.CaptureConfig) (int, error) {
		return c.addCapture(&pcapVMCapture{pcapCapture: pcapCapture{Bridge: "br"}, VM: vm, Interface: iface}), nil
	}

	foo := nsTNew(t, "foo")
	bar := GetOrCreateNamespace("bar")
	for _, ns := range []*Namespace{foo, bar} {
		ns.VMs.m = map[int]VM{0: captureTestVM(ns.Name), 1: captureTestVM("car")}
	}
	list := func(ns *Namespace) (res []string) {
		for _, row := range runCmdOK(t, ns, "capture")[0].Tabular {
			res = append(res, row[5]+" "+row[2])
		}
		return res
	}

	for _, tc := range []struct {
		ns       *Namespace
		cmd      string
		foo, bar []string // the ID and the interface of each capture
	}{
		{foo, "capture pcap vm car 0 f", []string{"0 car:0"}, nil},
		{foo, "capture pcap vm foo 0 f", []string{"0 car:0", "1 foo:0"}, nil},
		{bar, "capture pcap vm car 0 f", []string{"0 car:0", "1 foo:0"}, []string{"0 car:0"}},
		{bar, "capture pcap vm bar 0 f", []string{"0 car:0", "1 foo:0"}, []string{"0 car:0", "1 bar:0"}},
		{foo, "capture pcap delete vm car", []string{"1 foo:0"}, []string{"0 car:0", "1 bar:0"}},
		{foo, "capture pcap vm car 0 f", []string{"1 foo:0", "2 car:0"}, []string{"0 car:0", "1 bar:0"}},
		{bar, "capture pcap delete id 1", []string{"1 foo:0", "2 car:0"}, []string{"0 car:0"}},
		{foo, "clear capture", nil, []string{"0 car:0"}},
		{foo, "capture pcap vm car 0 f", []string{"3 car:0"}, []string{"0 car:0"}},
		{bar, "capture pcap vm bar 0 f", []string{"3 car:0"}, []string{"0 car:0", "2 bar:0"}},
		{bar, "capture pcap delete vm all", []string{"3 car:0"}, nil},
	} {
		runCmdOK(t, tc.ns, tc.cmd)
		if diff := cmp.Diff([][]string{tc.foo, tc.bar}, [][]string{list(foo), list(bar)}); diff != "" {
			t.Errorf("captures of foo and bar after %q in %v (-want +got):\n%v", tc.cmd, tc.ns, diff)
		}
	}
}
