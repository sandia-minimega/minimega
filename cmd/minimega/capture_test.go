package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/sandia-minimega/minimega/v2/internal/bridge"
	"github.com/sandia-minimega/minimega/v2/internal/pcapfile"
	"github.com/sandia-minimega/minimega/v2/internal/ron"
	"github.com/sandia-minimega/minimega/v2/internal/testenv"
	"github.com/sandia-minimega/minimega/v2/internal/vnc"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

type stopTestCapture struct {
	err   error
	stops *int
}

func (c stopTestCapture) Type() string {
	return "pcap"
}

func (c stopTestCapture) Row(int) []string {
	return nil
}

func (c stopTestCapture) Stop() error {
	(*c.stops)++

	return c.err
}

func TestCapturesStopContinuesAfterError(t *testing.T) {
	stopErr := errors.New("stop failed")
	var stops int
	captures := captures{
		m: map[int]capture{
			0: stopTestCapture{err: stopErr, stops: &stops},
			1: stopTestCapture{stops: &stops},
		},
	}

	err := captures.stop(func(capture) bool {
		return true
	})
	if !errors.Is(err, stopErr) {
		t.Fatalf("expected joined stop error, got %v", err)
	}
	if stops != 2 {
		t.Fatalf("expected both captures to be stopped, got %d stops", stops)
	}
	if len(captures.m) != 0 {
		t.Fatalf("expected all stopped captures to be removed, got %d entries", len(captures.m))
	}
}

func captureTestVM(name string) VM {
	return &KvmVM{BaseVM: &BaseVM{Name: name}}
}

func noBridges(t *testing.T) {
	t.Helper()

	old := lookupBridge
	t.Cleanup(func() { lookupBridge = old })

	lookupBridge = func(string) (bridgeCaptures, bool) { return nil, false }
}

// destroyedBridge is a bridge whose destroy runs after CaptureInfo and before
// StopCapture. err is the error of StopCapture.
type destroyedBridge struct {
	bridgeCaptures
	err error
}

func (b destroyedBridge) CaptureInfo(int) (bridge.CaptureInfo, bool) {
	return bridge.CaptureInfo{State: bridge.CaptureRunning}, true
}

func (b destroyedBridge) StopCapture(int) error { return b.err }

// Bug: a stop returned "unknown capture ID" when a bridge destroy stopped the
// capture at the same time.
func TestCaptureStopWhileBridgeDestroyed(t *testing.T) {
	old := lookupBridge
	t.Cleanup(func() { lookupBridge = old })

	full := errors.New("no space left on device")

	for _, tt := range []struct {
		name      string
		err, want error
	}{
		{"destroyed", fmt.Errorf("%w: 0", bridge.ErrUnknownCapture), nil},
		{"failed", full, full},
	} {
		lookupBridge = func(string) (bridgeCaptures, bool) { return destroyedBridge{err: tt.err}, true }

		for name, stop := range map[string]func(c *captures) error{
			"capture pcap delete 0": func(c *captures) error { return c.StopID(0) },
			"clear capture":         (*captures).StopAll,
		} {
			t.Run(tt.name+", "+name, func(t *testing.T) {
				c := newTestCaptures(t)
				c.addCapture(&pcapBridgeCapture{pcapCapture: pcapCapture{Bridge: "br"}})

				if err := stop(c); !errors.Is(err, tt.want) {
					t.Errorf("got error %v, want %v", err, tt.want)
				}
				if len(c.m) != 0 {
					t.Errorf("captures left: %v", c.m)
				}
				if err := c.StopID(0); err == nil || err.Error() != "no capture with ID 0" {
					t.Errorf("second StopID(0) = %v", err)
				}
			})
		}
	}
}

func newTestCaptures(t *testing.T) *captures {
	t.Helper()

	c := &captures{m: map[int]capture{}, counter: NewCounter()}
	t.Cleanup(c.counter.Stop)

	return c
}

func TestCaptureStopErrors(t *testing.T) {
	noBridges(t)

	c := newTestCaptures(t)
	c.addCapture(&pcapVMCapture{pcapCapture: pcapCapture{Bridge: "br"}, VM: captureTestVM("foo"), Interface: 0})
	c.addCapture(&pcapBridgeCapture{pcapCapture: pcapCapture{Bridge: "br"}})
	c.addCapture(&netflowCapture{Bridge: "br", Path: "x"})

	exists := func(s string) bool { return s == "foo" || s == "bar" }
	one := 1

	if err := c.StopVM("bar", nil, exists); err == nil || err.Error() != "no capture for VM bar" {
		t.Errorf("StopVM(bar) = %v", err)
	}
	if err := c.StopVM("foo", &one, exists); err == nil || err.Error() != "no capture on interface 1 of VM foo" {
		t.Errorf("StopVM(foo, 1) = %v", err)
	}
	if err := c.StopVM("baz", nil, exists); err == nil || !isVMNotFound(err.Error()) {
		t.Errorf("StopVM(baz) = %v", err)
	}
	if err := c.StopBridge("other", "pcap"); err == nil || err.Error() != "no pcap capture on bridge other" {
		t.Errorf("StopBridge(other) = %v", err)
	}
	if err := c.StopID(2); err == nil {
		t.Error("StopID on a netflow capture did not fail")
	}
	if err := c.StopID(9); err == nil {
		t.Error("StopID on an unknown ID did not fail")
	}

	// without bridges, stops succeed and do not create a bridge
	if err := c.StopVM("foo", nil, exists); err != nil {
		t.Errorf("StopVM(foo) = %v", err)
	}
	if err := c.StopID(1); err != nil {
		t.Errorf("StopID(1) = %v", err)
	}
	if len(c.m) != 1 {
		t.Errorf("captures left: %v", c.m)
	}
}

func TestCaptureStopType(t *testing.T) {
	noBridges(t)

	c := newTestCaptures(t)
	c.addCapture(&pcapBridgeCapture{pcapCapture: pcapCapture{Bridge: "br"}})
	c.addCapture(&netflowCapture{Bridge: "br", Path: "x"})

	if err := c.StopType("pcap"); err != nil {
		t.Fatal(err)
	}

	if len(c.m) != 1 || c.m[1].Type() != "netflow" {
		t.Errorf("clear capture pcap left %v", c.m)
	}
}

func TestCaptureRows(t *testing.T) {
	noBridges(t)

	c := newTestCaptures(t)
	for i := 0; i < 20; i++ {
		c.addCapture(&pcapBridgeCapture{pcapCapture: pcapCapture{Bridge: "br", Path: "/f"}})
	}
	c.addCapture(&netflowCapture{Bridge: "br", Path: "tcp:host:1"})

	rows := c.Rows()
	if len(rows) != 21 {
		t.Fatalf("got %d rows", len(rows))
	}

	for i, row := range rows {
		if len(row) != len(captureHeader) {
			t.Fatalf("row %d has %d columns", i, len(row))
		}
		if row[5] != strconv.Itoa(i) {
			t.Errorf("row %d has ID %v", i, row[5])
		}
	}

	if captureHeader[len(captureHeader)-1] != "path" || rows[0][len(rows[0])-1] != "/f" {
		t.Error("path is not the last column")
	}

	if rows[0][6] != "failed" || rows[0][15] != "bridge br is gone" {
		t.Errorf("capture without bridge: %v", rows[0])
	}

	if rows[20][6] != "running" || rows[20][1] != "netflow" {
		t.Errorf("netflow row: %v", rows[20])
	}
}

func TestParseCaptureOptions(t *testing.T) {
	base := bridge.CaptureConfig{Filter: "udp", SnapLen: 200}

	c, err := parseCaptureOptions(captureKindVM, "", base, []string{"snaplen=128", "filter=tcp port 80", "maxsize=10240M", "direction=in", "format=pcapng"})
	if err != nil {
		t.Fatal(err)
	}

	want := bridge.CaptureConfig{Filter: "tcp port 80", SnapLen: 128, MaxSize: 10240 << 20, Direction: "in", Format: "pcapng"}
	c.Namespace = ""
	if !reflect.DeepEqual(c, want) {
		t.Errorf("got %+v, want %+v", c, want)
	}

	if c, err := parseCaptureOptions(captureKindBridge, "", base, nil); err != nil || !reflect.DeepEqual(c, base) {
		t.Errorf("no options: %+v %v", c, err)
	}

	if c, err := parseCaptureOptions(captureKindVM, "", base, []string{"filter="}); err != nil || c.Filter != "" {
		t.Errorf("empty filter: %+v %v", c, err)
	}

	for _, opts := range [][]string{
		{"snaplen=13"},
		{"snaplen=262145"},
		{"snaplen=x"},
		{"filter=tcp port eighty"},
		{"maxsize=1T"},
		{"direction=up"},
		{"direction="},
		{"format=pcapx"},
		{"format="},
		{"colour=blue"},
		{"novalue"},
		{"snaplen=100", "snaplen=200"},
	} {
		if _, err := parseCaptureOptions(captureKindVM, "", base, opts); err == nil {
			t.Errorf("options %q did not fail", opts)
		}
	}

	if _, err := parseCaptureOptions(captureKindBridge, "", base, []string{"direction=in"}); err == nil {
		t.Error("direction on a bridge capture did not fail")
	}

	c, err = parseCaptureOptions(captureKindBridge, "exp", base, []string{"ports=edge", "vlans=101,102", "vms=a,b"})
	if err != nil || c.Ports != "edge" || !reflect.DeepEqual(c.VLANs, []int{101, 102}) || !reflect.DeepEqual(c.VMs, []string{"a", "b"}) || c.Namespace != "exp" {
		t.Errorf("edge options: %+v %v", c, err)
	}

	for _, opts := range [][]string{
		{"ports=trunk"},
		{"vlans=0"},
		{"vlans=4096"},
		{"vlans=NOPE"},
		{"vms=a"},
		{"ports="},
		{"ports=edge", "vms="},
		{"ports=edge", "vms=,"},
	} {
		if _, err := parseCaptureOptions(captureKindBridge, "exp", base, opts); err == nil {
			t.Errorf("bridge options %q did not fail", opts)
		}
	}

	for _, fname := range []string{"snaplen=100", "window=1s"} {
		if err := checkCaptureFilename(fname); err != errFilenameOption {
			t.Errorf("file name %q: %v", fname, err)
		}
	}

	for _, fname := range []string{"date=2026-11-19/x.pcap", "dir/snaplen=100.pcap", "a=b"} {
		if err := checkCaptureFilename(fname); err != nil {
			t.Errorf("file name %q: %v", fname, err)
		}
	}
}

func TestParseNSCaptureOptionsEmpty(t *testing.T) {
	ns := &Namespace{Name: "nscapture-test"}

	for _, opts := range [][]string{
		{"format="},
		{"vms="},
		{"vms=,"},
		{"bridges="},
		{"bridges=,"},
	} {
		if _, err := parseNSCaptureOptions(ns, opts, false); err == nil {
			t.Errorf("options %q did not fail", opts)
		}
	}

	if o, err := parseNSCaptureOptions(ns, []string{"filter="}, false); err != nil || o.filter != "" {
		t.Errorf("empty filter: %+v %v", o, err)
	}
}

func TestCapturePatterns(t *testing.T) {
	tests := []struct {
		in   string
		args map[string]string
		opts []string
	}{
		{"capture pcap bridge foo foo.pcap", map[string]string{"bridge": "foo", "filename": "foo.pcap"}, nil},
		{`capture pcap vm web 0 web.pcap filter="tcp port 80" snaplen=128`,
			map[string]string{"vm": "web", "interface": "0", "filename": "web.pcap"},
			[]string{"filter=tcp port 80", "snaplen=128"}},
		{"capture pcap delete id 3", map[string]string{"id": "3"}, nil},
		{`capture pcap filter ""`, map[string]string{"bpf": ""}, nil},
	}

	for _, tc := range tests {
		c, err := minicli.Compile(tc.in)
		if err != nil || c == nil {
			t.Fatalf("Compile(%q): %v", tc.in, err)
		}

		for k, v := range tc.args {
			if got, ok := c.StringArgs[k]; !ok || got != v {
				t.Errorf("%q: arg %v = %q, want %q", tc.in, k, got, v)
			}
		}

		if len(tc.opts) != len(c.ListArgs["option"]) {
			t.Errorf("%q: options %q, want %q", tc.in, c.ListArgs["option"], tc.opts)
		}
		for i := range tc.opts {
			if c.ListArgs["option"][i] != tc.opts[i] {
				t.Errorf("%q: options %q, want %q", tc.in, c.ListArgs["option"], tc.opts)
			}
		}

		// the command written again for another host compiles the same
		c2, err := minicli.Compile(c.Original)
		if err != nil || c2 == nil || len(c2.ListArgs["option"]) != len(tc.opts) {
			t.Errorf("Compile(%q) after round trip: %v", c.Original, err)
		}
	}
}

func TestCaptureBridgeRefusesMissingBridge(t *testing.T) {
	const name = "mm_no_such_bridge"
	for _, f := range []func() error{
		func() error {
			_, err := (&captures{}).CaptureBridge(name, "x.pcap", bridge.CaptureConfig{})
			return err
		},
		func() error { return (&captures{}).CaptureNetflowFile(name, "x.nf") },
	} {
		err := f()
		if err == nil || !strings.Contains(err.Error(), `bridge "`+name+`" does not exist`) {
			t.Fatalf("expected missing bridge error, got %v", err)
		}
	}
	if _, ok := bridges.Lookup(name); ok {
		t.Fatal("bridge was created")
	}
}

// Destroy of a namespace dropped the error of a capture that it stopped.
func TestNamespaceDestroyLogsCaptureError(t *testing.T) {
	originalBase := *f_base
	*f_base = t.TempDir()
	t.Cleanup(func() { *f_base = originalBase })

	ring := log.NewRing(256)
	log.AddLogRing(t.Name(), ring, log.ERROR)
	t.Cleanup(func() { log.DelLogger(t.Name()) })

	ccServer, err := ron.NewServer(t.TempDir(), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	ns := &Namespace{
		Name: "capture_error",
		vmID: NewCounter(),
		captures: captures{
			m:       map[int]capture{0: stopTestCapture{err: errors.New("no space left"), stops: new(int)}},
			counter: NewCounter(),
		},
		Recorder: vnc.NewRecorder(),
		Player:   vnc.NewPlayer(t.TempDir()),
		ccServer: ccServer,
	}

	if err := ns.Destroy(); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(ring.Dump(), ""); !strings.Contains(got, "no space left") {
		t.Errorf("errors in the log: %q, want the error of the capture", got)
	}
}

// closeErrWriter is a pcapfile.Writer whose Close fails.
type closeErrWriter struct {
	pcapfile.Writer
	err error
}

func (w closeErrWriter) Close() error { return w.err }

// Stop hid the error of a capture whose file is not complete.
func TestPcapCaptureStopReportsError(t *testing.T) {
	testenv.RequirePrivileged(t, "ovs-vsctl")

	const name = "mmstop_br"
	t.Cleanup(func() {
		if _, ok := bridges.Lookup(name); !ok {
			return
		}
		if err := bridges.DestroyBridge(name); err != nil {
			t.Errorf("destroy %v: %v", name, err)
		}
	})

	br, err := bridges.Get(name)
	if err != nil {
		t.Fatal(err)
	}
	tap, err := br.CreateHostTap("mmstop_tap0", 101)
	if err != nil {
		t.Fatal(err)
	}
	br.SetTapOwner(tap, "exp", "")

	w, err := pcapfile.NewClassic(&bytes.Buffer{}, bridge.DefaultSnapLen)
	if err != nil {
		t.Fatal(err)
	}
	id, err := br.StartEdgeStream(bridge.EdgeSelector{Namespace: "exp"}, bridge.CaptureConfig{},
		closeErrWriter{w, errors.New("no space left")}, bridge.MirrorTags{Namespace: "exp", Kind: bridge.MirrorKindNamespace})
	if err != nil {
		t.Fatal(err)
	}

	c := &pcapCapture{Bridge: name, ID: id}
	if err := c.Stop(); err == nil || !strings.Contains(err.Error(), "no space left") {
		t.Errorf("Stop() = %v, want the error of the close", err)
	}
	if err := c.Stop(); err != nil {
		t.Errorf("Stop() of a capture that ended = %v, want nil", err)
	}
}

// tap create wrote the tap of a running capture to the taps file.
func TestTapsFileWithoutCaptureTap(t *testing.T) {
	testenv.RequirePrivileged(t, "ovs-vsctl")

	originalBase := *f_base
	*f_base = t.TempDir()
	t.Cleanup(func() { *f_base = originalBase })

	const name = "mmtaps_br"
	t.Cleanup(func() {
		if _, ok := bridges.Lookup(name); !ok {
			return
		}
		if err := bridges.DestroyBridge(name); err != nil {
			t.Errorf("destroy %v: %v", name, err)
		}
	})

	br, err := bridges.Get(name)
	if err != nil {
		t.Fatal(err)
	}
	id, err := br.Capture(filepath.Join(*f_base, "all.pcap"))
	if err != nil {
		t.Fatal(err)
	}

	// taps returns the names of the taps on the bridge in the taps file.
	taps := func() []string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(*f_base, "taps"))
		if err != nil {
			t.Fatal(err)
		}
		var res []string
		for _, line := range strings.Split(string(data), "\n") {
			if f := strings.Fields(line); len(f) > 1 && f[0] == name {
				res = append(res, f[1])
			}
		}
		return res
	}

	ns := &Namespace{Name: "exp", Taps: map[string]bool{}}
	want := []string{"mmtaps_tap0", "mmtaps_tap1"}
	for _, tap := range want {
		if _, err := hostTapCreate(ns.Name, name, tap, 101); err != nil {
			t.Fatal(err)
		}
		ns.Taps[tap] = true
	}
	got := taps()
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("taps file after tap create: %v, want %v", got, want)
	}

	if err := hostTapDelete(ns, want[0]); err != nil {
		t.Fatal(err)
	}
	if got := taps(); !slices.Equal(got, want[1:]) {
		t.Errorf("taps file after tap delete: %v, want %v", got, want[1:])
	}

	if err := br.StopCapture(id); err != nil {
		t.Fatal(err)
	}
}
