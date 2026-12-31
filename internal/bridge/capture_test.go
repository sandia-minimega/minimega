// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package bridge

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/pcapfile"
	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/internal/testenv"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"

	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/pcap"
	"github.com/gopacket/gopacket/pcapgo"
	"github.com/vishvananda/netlink"
)

// fakeSource gives the frames sent on ch, a timeout when none is ready, and
// err (if set) after ch is closed.
type fakeSource struct {
	ch     chan []byte
	err    error
	block  chan struct{} // when set, reads wait until it is closed
	mu     sync.Mutex
	closed bool
}

func newFakeSource() *fakeSource {
	return &fakeSource{ch: make(chan []byte, 1024)}
}

func (s *fakeSource) ReadPacketData() ([]byte, gopacket.CaptureInfo, error) {
	if s.block != nil {
		<-s.block
	}

	select {
	case data, ok := <-s.ch:
		if !ok {
			if s.err != nil {
				return nil, gopacket.CaptureInfo{}, s.err
			}
			time.Sleep(time.Millisecond)
			return nil, gopacket.CaptureInfo{}, errSourceTimeout
		}
		ci := gopacket.CaptureInfo{
			Timestamp:     time.Unix(1762351353, 123456789),
			CaptureLength: len(data),
			Length:        len(data) + 10,
		}
		return data, ci, nil
	case <-time.After(5 * time.Millisecond):
		return nil, gopacket.CaptureInfo{}, errSourceTimeout
	}
}

func (s *fakeSource) Stats() (*pcap.Stats, error) {
	return &pcap.Stats{PacketsDropped: 2, PacketsIfDropped: 1}, nil
}

func (s *fakeSource) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
}

func (s *fakeSource) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

// ovsReaper runs the ovs-vsctl commands of systemReaper but does not delete
// devices.
type ovsReaper struct{ systemReaper }

func (ovsReaper) delLinks(names []string) ([]string, error) { return names, nil }

func testBridge() *Bridge {
	return &Bridge{
		Name:         "test_bridge",
		taps:         map[string]*Tap{"tap0": {Name: "tap0", Bridge: "test_bridge"}},
		trunks:       map[string]bool{},
		tunnels:      map[string]bool{},
		mirrors:      map[string]bool{},
		bonds:        map[string]map[string]int{},
		captures:     map[int]*capture{},
		edgeCaptures: map[string]*edgeCapture{},
		captureID:    new(int),
		config:       map[string]string{},
		reaper:       ovsReaper{},
	}
}

// useFakeSources makes captures read from the returned sources, in order.
func useFakeSources(t *testing.T, srcs ...*fakeSource) {
	t.Helper()

	old := openCaptureSource
	t.Cleanup(func() { openCaptureSource = old })

	var mu sync.Mutex
	openCaptureSource = func(string, CaptureConfig) (packetSource, error) {
		mu.Lock()
		defer mu.Unlock()

		s := srcs[0]
		srcs = srcs[1:]
		return s, nil
	}
}

func readFrames(t *testing.T, path string) [][]byte {
	t.Helper()

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	if magic := binary.LittleEndian.Uint32(data); magic != 0xa1b23c4d {
		t.Fatalf("magic %#x, want nanosecond pcap", magic)
	}

	r, err := pcapgo.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}

	var res [][]byte
	for {
		d, ci, err := r.ReadPacketData()
		if errors.Is(err, io.EOF) {
			return res
		} else if err != nil {
			t.Fatal(err)
		}
		if ci.Timestamp.Nanosecond() != 123456789 {
			t.Errorf("timestamp %v lost nanoseconds", ci.Timestamp)
		}
		res = append(res, d)
	}
}

func TestCaptureTapStopFlushes(t *testing.T) {
	src := newFakeSource()
	useFakeSources(t, src)

	b := testBridge()
	path := filepath.Join(t.TempDir(), "sub", "dir", "a.pcap")

	id, err := b.CaptureTap("tap0", path, CaptureConfig{SnapLen: 100})
	if err != nil {
		t.Fatal(err)
	}

	for i := 0; i < 10; i++ {
		src.ch <- bytes.Repeat([]byte{byte(i)}, 60)
	}

	polltest.Until(t, "packets", func() bool {
		info, _ := b.CaptureInfo(id)
		return info.Packets == 10
	})

	info, ok := b.CaptureInfo(id)
	if !ok || info.State != CaptureRunning || info.Bytes != 700 || info.Config.SnapLen != 100 || info.Format != "pcap" {
		t.Errorf("unexpected info: %+v", info)
	}

	polltest.Until(t, "kernel drops", func() bool {
		info, _ := b.CaptureInfo(id)
		return info.KernelDrops == 3
	})

	if err := b.StopCapture(id); err != nil {
		t.Fatal(err)
	}

	if !src.isClosed() {
		t.Error("source not closed after stop")
	}

	if _, ok := b.CaptureInfo(id); ok {
		t.Error("capture still listed after stop")
	}

	if got := readFrames(t, path); len(got) != 10 {
		t.Errorf("file has %d frames, want 10", len(got))
	}

	if err := b.StopCapture(id); !errors.Is(err, ErrUnknownCapture) || err.Error() != "unknown capture ID: 0" {
		t.Errorf("second stop: got error %v, want unknown capture ID: 0", err)
	}
}

// busySource gives a frame stamped with the current time on every read, like
// a tap with steady traffic, so that a read never times out.
type busySource struct{ fakeSource }

func (s *busySource) ReadPacketData() ([]byte, gopacket.CaptureInfo, error) {
	time.Sleep(100 * time.Microsecond)

	return make([]byte, 60), gopacket.CaptureInfo{Timestamp: time.Now(), CaptureLength: 60, Length: 60}, nil
}

// TestCaptureStopBusyTap checks that a stop on a tap with steady traffic ends
// at the first frame after the stop, not at the drain limit.
func TestCaptureStopBusyTap(t *testing.T) {
	old := openCaptureSource
	t.Cleanup(func() { openCaptureSource = old })
	openCaptureSource = func(string, CaptureConfig) (packetSource, error) {
		return &busySource{}, nil
	}

	b := testBridge()
	path := filepath.Join(t.TempDir(), "busy.pcap")

	id, err := b.CaptureTap("tap0", path, CaptureConfig{})
	if err != nil {
		t.Fatal(err)
	}

	polltest.Until(t, "packets", func() bool {
		info, _ := b.CaptureInfo(id)
		return info.Packets > 10
	})

	bridgeLock.Lock()
	e := b.captures[id].engine
	bridgeLock.Unlock()

	start := time.Now()
	if err := b.StopCapture(id); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d >= drainLimit/2 {
		t.Errorf("stop took %v on a busy tap", d)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	r, err := pcapgo.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	for {
		_, ci, err := r.ReadPacketData()
		if err != nil {
			break
		}
		// a frame can be stamped between stopAt and the close of stop
		if ci.Timestamp.After(e.stopAt.Add(50 * time.Millisecond)) {
			t.Fatalf("frame at %v written after the stop at %v", ci.Timestamp, e.stopAt)
		}
	}
}

func TestCaptureIDsNotReused(t *testing.T) {
	useFakeSources(t, newFakeSource(), newFakeSource(), newFakeSource())

	b := testBridge()
	dir := t.TempDir()

	var ids []int
	for i, name := range []string{"a", "b", "c"} {
		id, err := b.CaptureTap("tap0", filepath.Join(dir, name), CaptureConfig{})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)

		if i == 0 {
			if err := b.StopCapture(id); err != nil {
				t.Fatal(err)
			}
		}
	}

	if ids[0] != 0 || ids[1] != 1 || ids[2] != 2 {
		t.Errorf("IDs %v, want 0 1 2", ids)
	}

	for id, want := range []bool{false, true, true} {
		if info, ok := b.CaptureInfo(id); ok != want || ok && info.ID != id {
			t.Errorf("CaptureInfo(%d) = %+v, %v, want found %v", id, info, ok, want)
		}
	}

	for _, id := range ids[1:] {
		b.StopCapture(id)
	}
}

func TestCaptureMaxSizeFull(t *testing.T) {
	src := newFakeSource()
	useFakeSources(t, src)

	b := testBridge()
	path := filepath.Join(t.TempDir(), "full.pcap")

	// header (24) + 2 records of 16+100 bytes
	id, err := b.CaptureTap("tap0", path, CaptureConfig{MaxSize: 24 + 2*116})
	if err != nil {
		t.Fatal(err)
	}

	for i := 0; i < 5; i++ {
		src.ch <- make([]byte, 100)
	}

	polltest.Until(t, "full", func() bool {
		info, _ := b.CaptureInfo(id)
		return info.State == CaptureFull
	})

	info, _ := b.CaptureInfo(id)
	if info.Packets != 2 || info.Size != 24+2*116 || info.Error == "" {
		t.Errorf("unexpected info: %+v", info)
	}

	// the path is free again for a new capture
	polltest.Until(t, "path release", func() bool {
		release, err := ClaimCapturePath(path)
		if err == nil {
			release()
		}
		return err == nil
	})

	// the capture is full before the file is complete, and frees the path after
	if fi, err := os.Stat(path); err != nil || fi.Size() != 24+2*116 {
		t.Errorf("file size: %v %v", fi, err)
	}

	if err := b.StopCapture(id); err != nil {
		t.Fatal(err)
	}
}

func TestCaptureReadErrorFails(t *testing.T) {
	src := newFakeSource()
	src.err = errors.New("The interface went down")
	useFakeSources(t, src)

	b := testBridge()

	id, err := b.CaptureTap("tap0", filepath.Join(t.TempDir(), "e.pcap"), CaptureConfig{})
	if err != nil {
		t.Fatal(err)
	}

	close(src.ch)

	polltest.Until(t, "failed", func() bool {
		info, _ := b.CaptureInfo(id)
		return info.State == CaptureFailed
	})

	info, _ := b.CaptureInfo(id)
	if !strings.Contains(info.Error, "went down") {
		t.Errorf("error %q", info.Error)
	}

	if err := b.StopCapture(id); err != nil {
		t.Fatal(err)
	}
}

func TestCaptureTapRemovedFails(t *testing.T) {
	useFakeSources(t, newFakeSource())

	b := testBridge()

	id, err := b.CaptureTap("tap0", filepath.Join(t.TempDir(), "t.pcap"))
	if err != nil {
		t.Fatal(err)
	}

	bridgeLock.Lock()
	b.failTapCaptures("tap0")
	bridgeLock.Unlock()

	polltest.Until(t, "failed", func() bool {
		info, _ := b.CaptureInfo(id)
		return info.State == CaptureFailed && info.Error == "tap tap0 removed"
	})

	if err := b.StopCapture(id); err != nil {
		t.Fatal(err)
	}
}

func TestCapturePathInUse(t *testing.T) {
	useFakeSources(t, newFakeSource(), newFakeSource(), newFakeSource(), newFakeSource())

	b := testBridge()
	path := filepath.Join(t.TempDir(), "same.pcap")

	id, err := b.CaptureTap("tap0", path, CaptureConfig{})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := b.CaptureTap("tap0", path, CaptureConfig{}); err == nil || !strings.Contains(err.Error(), "in use") {
		t.Errorf("second capture to the same file: %v", err)
	}

	// device files can be used more than once
	id2, err := b.CaptureTap("tap0", os.DevNull, CaptureConfig{})
	if err != nil {
		t.Fatal(err)
	}
	id3, err := b.CaptureTap("tap0", os.DevNull, CaptureConfig{})
	if err != nil {
		t.Errorf("second capture to %v: %v", os.DevNull, err)
	}

	for _, v := range []int{id, id2, id3} {
		b.StopCapture(v)
	}
}

func TestStopCaptureReleasesLock(t *testing.T) {
	src := newFakeSource()
	src.block = make(chan struct{})
	useFakeSources(t, src)

	// frames that are in the queue at the stop
	const queued = 10
	for range queued {
		src.ch <- make([]byte, 60)
	}

	b := testBridge()
	path := filepath.Join(t.TempDir(), "l.pcap")

	id, err := b.CaptureTap("tap0", path, CaptureConfig{})
	if err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	go func() {
		b.StopCapture(id)
		close(done)
	}()

	// the reader is blocked, so the stop waits; bridgeLock must be free
	polltest.Until(t, "capture removed", func() bool {
		if !bridgeLock.TryLock() {
			return false
		}
		_, ok := b.captures[id]
		bridgeLock.Unlock()
		return !ok
	})

	select {
	case <-done:
		t.Fatal("stop returned before the reader ended")
	default:
	}

	close(src.block)
	<-done

	if got := readFrames(t, path); len(got) != queued {
		t.Errorf("file has %d frames, want the %d queued frames", len(got), queued)
	}
}

// TestCaptureFlushesWhileRunning checks that the frames get to the file before
// the stop, also after a read that takes longer than flushInterval.
func TestCaptureFlushesWhileRunning(t *testing.T) {
	src := newFakeSource()
	src.block = make(chan struct{})
	useFakeSources(t, src)

	const frames = 10
	for range frames {
		src.ch <- make([]byte, 60)
	}

	b := testBridge()
	path := filepath.Join(t.TempDir(), "live.pcap")
	id, err := b.CaptureTap("tap0", path, CaptureConfig{})
	if err != nil {
		t.Fatal(err)
	}

	time.Sleep(2 * flushInterval)
	close(src.block)

	// header (24) + records of 16+60 bytes
	polltest.Until(t, "the frames are in the file", func() bool {
		fi, err := os.Stat(path)
		return err == nil && fi.Size() == 24+frames*76
	})

	if err := b.StopCapture(id); err != nil {
		t.Fatal(err)
	}
}

func TestCaptureConfigValidate(t *testing.T) {
	tests := []struct {
		c  CaptureConfig
		ok bool
	}{
		{CaptureConfig{}, true},
		{CaptureConfig{SnapLen: 14, Filter: "tcp port 80", Direction: "in"}, true},
		{CaptureConfig{SnapLen: 262144, Direction: "both"}, true},
		{CaptureConfig{SnapLen: 13}, false},
		{CaptureConfig{SnapLen: 262145}, false},
		{CaptureConfig{Filter: "tcp port eighty"}, false},
		{CaptureConfig{Direction: "sideways"}, false},
		{CaptureConfig{MaxSize: -1}, false},
		{CaptureConfig{Ports: PortsAll}, true},
		{CaptureConfig{Ports: "some"}, false},
		{CaptureConfig{Ports: PortsEdge, Namespace: "exp", VMs: []string{"web"}}, true},
		{CaptureConfig{Namespace: "exp", VMs: []string{"web"}}, false},
		{CaptureConfig{Ports: PortsEdge}, false},
		{CaptureConfig{Format: "pcapng"}, true},
		{CaptureConfig{Format: "txt"}, false},
	}

	for _, tc := range tests {
		if err := tc.c.Validate(); (err == nil) != tc.ok {
			t.Errorf("Validate(%+v) = %v, want ok=%v", tc.c, err, tc.ok)
		}
	}
}

func TestParseSize(t *testing.T) {
	tests := map[string]int64{
		"0":      0,
		"1000":   1000,
		"2K":     2048,
		"10240M": 10240 << 20,
		"1g":     1 << 30,

		// the largest size
		"4611686018427387904": 1 << 62,
		"4294967296G":         1 << 62,
	}

	for in, want := range tests {
		if got, err := ParseSize(in); err != nil || got != want {
			t.Errorf("ParseSize(%q) = %v, %v; want %v", in, got, err, want)
		}
	}

	for _, in := range []string{"", "M", "-1", "1T", "1.5G", "99999999999G", "4611686018427387905", "4294967297G"} {
		if _, err := ParseSize(in); err == nil {
			t.Errorf("ParseSize(%q) did not fail", in)
		}
	}
}

// fakeCommands records the ovs-vsctl and other commands that the bridge runs.
type fakeCommands struct {
	mu   sync.Mutex
	cmds []string
}

func useFakeCommands(t *testing.T) *fakeCommands {
	t.Helper()

	f := &fakeCommands{}
	oldOVS, oldProc, oldUp := ovsExec, processExec, upInterface
	t.Cleanup(func() { ovsExec, processExec, upInterface = oldOVS, oldProc, oldUp })

	ovsExec = func(args []string) (string, error) {
		f.add("ovs-vsctl " + strings.Join(args, " "))
		return "", nil
	}
	processExec = func(args []string) (string, error) {
		f.add(strings.Join(args, " "))
		return "", nil
	}
	upInterface = func(name string, promisc bool) error {
		f.add(fmt.Sprintf("up interface %v promisc=%v", name, promisc))
		return nil
	}

	return f
}

func (f *fakeCommands) add(s string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cmds = append(f.cmds, s)
}

func (f *fakeCommands) has(sub string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()

	for _, v := range f.cmds {
		if strings.Contains(v, sub) {
			return true
		}
	}

	return false
}

// recordLog records the log from now on. The function that it returns gives the
// lines that contain sub.
func recordLog(t *testing.T, level log.Level) func(sub string) []string {
	t.Helper()

	ring := log.NewRing(64)
	log.AddLogRing(t.Name(), ring, level)
	t.Cleanup(func() { log.DelLogger(t.Name()) })

	return func(sub string) []string {
		return slices.DeleteFunc(ring.Dump(), func(s string) bool { return !strings.Contains(s, sub) })
	}
}

func testTapChan() chan string {
	ch := make(chan string, 4)
	for _, v := range []string{"mega_tap42", "mega_tap43", "mega_tap44", "mega_tap45"} {
		ch <- v
	}
	return ch
}

func TestBridgeCaptureRemovesTap(t *testing.T) {
	cmds := useFakeCommands(t)
	useFakeSources(t, newFakeSource())

	b := testBridge()
	b.tapChan = testTapChan()

	var got CaptureConfig
	old := openCaptureSource
	openCaptureSource = func(dev string, c CaptureConfig) (packetSource, error) {
		got = c
		return old(dev, c)
	}

	id, err := b.Capture(filepath.Join(t.TempDir(), "br.pcap"), CaptureConfig{})
	if err != nil {
		t.Fatal(err)
	}

	if got.Direction != DirectionIn {
		t.Errorf("bridge capture direction %q, want in", got.Direction)
	}

	// the port and its mirror are made in one transaction
	for _, want := range []string{
		`ovs-vsctl add-port test_bridge mega_tap42 external_ids:minimega-namespace="" external_ids:minimega-kind="capture-bridge"`,
		"-- set Interface mega_tap42 type=internal -- --id=@dst get port mega_tap42 -- --id=@m create mirror name=mirror-mega_tap42 output-port=@dst select-all=true",
		"up interface mega_tap42 promisc=true",
	} {
		if !cmds.has(want) {
			t.Errorf("missing command %q in %q", want, cmds.cmds)
		}
	}

	// the capture has no VLANs and no ID of a namespace capture
	for _, bad := range []string{"select-vlan", "minimega-capture"} {
		if cmds.has(bad) {
			t.Errorf("%q in the commands %q", bad, cmds.cmds)
		}
	}

	if err := b.StopCapture(id); err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{
		"get mirror mirror-mega_tap42 -- remove bridge test_bridge mirrors @m",
		"del-port test_bridge mega_tap42",
	} {
		if !cmds.has(want) {
			t.Errorf("missing command %q after stop in %q", want, cmds.cmds)
		}
	}

	if len(b.taps) != 1 || len(b.mirrors) != 0 {
		t.Errorf("taps %v, mirrors %v left after stop", b.taps, b.mirrors)
	}
}

func TestDestroyRemovesMirrors(t *testing.T) {
	cmds := useFakeCommands(t)
	useFakeSources(t, newFakeSource())

	b := testBridge()
	b.preExist = true
	b.tapChan = testTapChan()
	b.mirrors["tap0"] = true // a tap mirror

	path := filepath.Join(t.TempDir(), "d.pcap")
	if _, err := b.Capture(path, CaptureConfig{}); err != nil {
		t.Fatal(err)
	}

	bridgeLock.Lock()
	err := b.destroy()
	bridgeLock.Unlock()
	if err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{"get mirror mirror-mega_tap42", "get mirror mirror-tap0"} {
		if !cmds.has(want) {
			t.Errorf("missing command %q in %q", want, cmds.cmds)
		}
	}

	if len(b.captures) != 0 || len(b.mirrors) != 0 {
		t.Errorf("captures %v, mirrors %v left after destroy", b.captures, b.mirrors)
	}

	if cmds.has("del-br") {
		t.Error("deleted a pre-existing bridge")
	}

	if got := readFrames(t, path); len(got) != 0 {
		t.Errorf("file has %d frames", len(got))
	}
}

// TestDestroyStopsCapturesTogether checks that destroy tells every capture to
// stop before it waits for one, so that their drains do not add up.
func TestDestroyStopsCapturesTogether(t *testing.T) {
	useFakeCommands(t)

	block := make(chan struct{})
	var srcs []*fakeSource
	for i := 0; i < 3; i++ {
		src := newFakeSource()
		src.block = block
		srcs = append(srcs, src)
	}
	useFakeSources(t, srcs...)

	b := testBridge()
	b.preExist = true

	var ids []int
	var engines []*engine
	for i := 0; i < 3; i++ {
		id, err := b.CaptureTap("tap0", os.DevNull, CaptureConfig{})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
		engines = append(engines, b.captures[id].engine)
	}

	done := make(chan error, 1)
	go func() {
		bridgeLock.Lock()
		defer bridgeLock.Unlock()
		done <- b.destroy()
	}()

	var once sync.Once
	unblock := func() { once.Do(func() { close(block) }) }
	t.Cleanup(unblock)

	// the readers are blocked, so destroy waits; all must be told to stop
	polltest.Until(t, "all captures told to stop", func() bool {
		for _, e := range engines {
			if !e.stopped() {
				return false
			}
		}
		return true
	})

	unblock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	for _, id := range ids {
		if err := b.StopCapture(id); !errors.Is(err, ErrUnknownCapture) {
			t.Errorf("StopCapture(%v) after destroy: got error %v, want %v", id, err, ErrUnknownCapture)
		}
	}
}

// closeSource is a fakeSource that runs onClose when the engine closes it.
type closeSource struct {
	*fakeSource
	onClose func()
}

func (s closeSource) Close() {
	s.onClose()
	s.fakeSource.Close()
}

// TestStopCaptureKeepsMirror checks that a stop removes the mirror only after
// the engine ends: without the mirror, the capture tap gets flooded frames.
func TestStopCaptureKeepsMirror(t *testing.T) {
	cmds := useFakeCommands(t)

	old := openCaptureSource
	t.Cleanup(func() { openCaptureSource = old })
	openCaptureSource = func(string, CaptureConfig) (packetSource, error) {
		return closeSource{newFakeSource(), func() { cmds.add("source closed") }}, nil
	}

	b := testBridge()
	b.tapChan = testTapChan()

	id, err := b.Capture(filepath.Join(t.TempDir(), "m.pcap"), CaptureConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.StopCapture(id); err != nil {
		t.Fatal(err)
	}

	closed, removed := -1, -1
	for i, v := range cmds.cmds {
		switch {
		case v == "source closed":
			closed = i
		case strings.Contains(v, "remove bridge test_bridge mirrors"):
			removed = i
		}
	}
	if closed < 0 || removed < closed {
		t.Errorf("mirror removed at %d, source closed at %d: %q", removed, closed, cmds.cmds)
	}
}

func TestCapturePcapng(t *testing.T) {
	src := newFakeSource()
	useFakeSources(t, src)

	b := testBridge()
	path := filepath.Join(t.TempDir(), "a.pcapng")

	id, err := b.CaptureTap("tap0", path, CaptureConfig{
		Format:      "pcapng",
		Direction:   DirectionIn,
		Filter:      "tcp",
		Description: "web01 interface 0, VLAN EXP_1 (101)",
		Names:       []pcapfile.Name{{Addr: "10.0.0.7", Names: []string{"web01"}}},
	})
	if err != nil {
		t.Fatal(err)
	}

	for i := 0; i < 3; i++ {
		src.ch <- make([]byte, 60)
	}

	polltest.Until(t, "packets", func() bool {
		info, _ := b.CaptureInfo(id)
		return info.Packets == 3 && info.Format == "pcapng"
	})

	if err := b.StopCapture(id); err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if name := "\x0a\x00\x00\x07web01\x00"; !bytes.Contains(data, []byte(name)) {
		t.Errorf("no name record %q in the file", name)
	}

	r, err := pcapgo.NewNgReader(bytes.NewReader(data), pcapgo.DefaultNgReaderOptions)
	if err != nil {
		t.Fatal(err)
	}

	var n int
	for {
		_, ci, err := r.ReadPacketData()
		if errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		if ci.Timestamp.Nanosecond() != 123456789 {
			t.Errorf("timestamp %v", ci.Timestamp)
		}
		n++
	}

	if n != 3 {
		t.Errorf("read %d frames, want 3", n)
	}

	intf, err := r.Interface(0)
	if err != nil {
		t.Fatal(err)
	}
	if intf.Name != "tap0" || intf.Description != "web01 interface 0, VLAN EXP_1 (101)" || intf.Filter != "tcp" {
		t.Errorf("interface %+v", intf)
	}
	// fakeSource drops 3 frames
	if s := intf.Statistics; s.PacketsReceived != 6 || s.PacketsDropped != 3 {
		t.Errorf("statistics %+v, want 6 received and 3 dropped", s)
	}
}

func TestCapturePcapngDirection(t *testing.T) {
	for direction, want := range map[string]pcapgo.NgEpbFlag{
		DirectionIn:   pcapgo.NgEpbFlagDirectionInbound,
		DirectionOut:  pcapgo.NgEpbFlagDirectionOutbound,
		DirectionBoth: 0,
	} {
		src := newFakeSource()
		useFakeSources(t, src)
		src.ch <- make([]byte, 60)

		b := testBridge()
		path := filepath.Join(t.TempDir(), "d.pcapng")
		id, err := b.CaptureTap("tap0", path, CaptureConfig{Format: pcapfile.FormatPcapng, Direction: direction})
		if err != nil {
			t.Fatal(err)
		}
		if err := b.StopCapture(id); err != nil {
			t.Fatal(err)
		}

		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		r, err := pcapgo.NewNgReader(bytes.NewReader(data), pcapgo.DefaultNgReaderOptions)
		if err != nil {
			t.Fatal(err)
		}
		_, _, opts, err := r.ReadPacketDataWithOptions()
		if err != nil {
			t.Fatalf("direction %v: %v", direction, err)
		}
		var got pcapgo.NgEpbFlag
		if opts.Flags != nil {
			got = opts.Flags.Direction
		}
		if got != want {
			t.Errorf("direction %v: the frame has the direction flag %v, want %v", direction, got, want)
		}
	}
}

// TestCreateFileSinkReleasesPath checks that createFileSink, which runs with
// bridgeLock held, releases its path when it fails, and that closing a sink
// frees its path at once.
func TestCreateFileSinkReleasesPath(t *testing.T) {
	dir := t.TempDir()

	// the directory of bad cannot be made because its parent is a file
	parent := filepath.Join(dir, "file")
	if err := os.WriteFile(parent, nil, 0644); err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(parent, "sub", "x.pcap")

	done := make(chan error, 1)
	go func() {
		bridgeLock.Lock()
		defer bridgeLock.Unlock()

		_, err := createFileSink(bad, "tap0", CaptureConfig{})
		done <- err
	}()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("createFileSink() = nil error for a path under a file")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("createFileSink() did not return after an error")
	}

	release, err := ClaimCapturePath(bad)
	if err != nil {
		t.Fatalf("path is still claimed after the failed sink: %v", err)
	}
	release()

	good := filepath.Join(dir, "good.pcap")

	bridgeLock.Lock()
	sink, err := createFileSink(good, "tap0", CaptureConfig{})
	bridgeLock.Unlock()
	if err != nil {
		t.Fatal(err)
	}

	if err := sink.close(); err != nil {
		t.Fatal(err)
	}

	release, err = ClaimCapturePath(good)
	if err != nil {
		t.Fatalf("path is still claimed after close: %v", err)
	}
	release()
}

type closerFunc func() error

func (f closerFunc) Close() error { return f() }

// TestFileSinkCloseError checks that close returns the first error of the
// writer and the file.
func TestFileSinkCloseError(t *testing.T) {
	writer, file := errors.New("writer"), errors.New("file")

	for _, tc := range []struct{ writer, file, want error }{
		{nil, nil, nil},
		{writer, nil, writer},
		{nil, file, file},
		{writer, file, writer},
	} {
		w := newFailWriter(t)
		w.close = tc.writer
		s := &fileSink{w: w, f: closerFunc(func() error { return tc.file })}
		if err := s.close(); err != tc.want {
			t.Errorf("close with the errors %v and %v = %v, want %v", tc.writer, tc.file, err, tc.want)
		}
	}
}

// TestCaptureMaxSizePcapng checks that a pcapng capture stays within maxsize,
// with its larger packet blocks and the statistics block at the end.
func TestCaptureMaxSizePcapng(t *testing.T) {
	src := newFakeSource()
	useFakeSources(t, src)

	b := testBridge()
	path := filepath.Join(t.TempDir(), "full.pcapng")

	c := CaptureConfig{Format: pcapfile.FormatPcapng}

	// the header blocks, as createFileSink writes them
	var buf bytes.Buffer
	w, err := NewCaptureWriter(&buf, c.format(), c.snapLen(), c.Comment)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.AddInterface(pcapfile.Interface{Name: "tap0", SnapLen: c.snapLen()}); err != nil {
		t.Fatal(err)
	}

	// one byte too few for two packets of 100 bytes and the statistics
	epb := int64(pcapfile.RecordSize(pcapfile.FormatPcapng, 100, pcapfile.RecordOptions{}))
	isb := int64(pcapfile.StatsSize(pcapfile.FormatPcapng, pcapfile.Stats{Start: time.Now(), End: time.Now()}, ""))
	c.MaxSize = w.Size() + 2*epb + isb - 1

	id, err := b.CaptureTap("tap0", path, c)
	if err != nil {
		t.Fatal(err)
	}

	for i := 0; i < 5; i++ {
		src.ch <- make([]byte, 100)
	}

	polltest.Until(t, "full", func() bool {
		info, _ := b.CaptureInfo(id)
		return info.State == CaptureFull
	})

	if info, _ := b.CaptureInfo(id); info.Packets != 1 {
		t.Errorf("packets = %d, want 1", info.Packets)
	}

	if err := b.StopCapture(id); err != nil {
		t.Fatal(err)
	}

	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Size() > c.MaxSize {
		t.Errorf("file size = %d, more than maxsize %d", fi.Size(), c.MaxSize)
	}
}

// TestDestroyWaitsForStoppingCapture checks that destroy waits for a capture
// that StopCapture stops, so that the capture does not read a removed tap.
func TestDestroyWaitsForStoppingCapture(t *testing.T) {
	useFakeCommands(t)

	src := newFakeSource()
	src.block = make(chan struct{})
	useFakeSources(t, src)

	var once sync.Once
	unblock := func() { once.Do(func() { close(src.block) }) }
	t.Cleanup(unblock)

	b := testBridge()
	b.preExist = true

	id, err := b.CaptureTap("tap0", os.DevNull, CaptureConfig{})
	if err != nil {
		t.Fatal(err)
	}
	e := b.captures[id].engine

	stopped := make(chan struct{})
	go func() {
		b.StopCapture(id)
		close(stopped)
	}()
	polltest.Until(t, "stop signaled", e.stopped)

	destroyed := make(chan error, 1)
	go func() {
		bridgeLock.Lock()
		defer bridgeLock.Unlock()
		destroyed <- b.destroy()
	}()

	select {
	case <-destroyed:
		t.Fatal("destroy returned while a stopping capture still reads its tap")
	case <-time.After(100 * time.Millisecond):
	}

	unblock()
	if err := <-destroyed; err != nil {
		t.Fatal(err)
	}

	select {
	case <-e.done:
	default:
		t.Error("destroy returned before the stopping capture ended")
	}

	<-stopped
}

// TestCaptureTapSetupFails checks that a capture tap that does not come up
// loses its mirror and its port, and that the edge mirrors forget the old
// port of the same name.
func TestCaptureTapSetupFails(t *testing.T) {
	for _, step := range []string{"disable IPv6", "up"} {
		t.Run(step, func(t *testing.T) {
			cmds := useFakeCommands(t)

			oldIPv6 := disableIPv6
			t.Cleanup(func() { disableIPv6 = oldIPv6 })
			disableIPv6 = func(string) error { return nil }

			fail := errors.New(step + " failed")
			if step == "disable IPv6" {
				disableIPv6 = func(string) error { return fail }
			} else {
				upInterface = func(name string, promisc bool) error {
					cmds.add(fmt.Sprintf("up interface %v promisc=%v", name, promisc))
					return fail
				}
			}

			b := testBridge()
			b.tapChan = testTapChan()

			// an edge mirror that had an old port with the name of the new tap
			ec := &edgeCapture{ports: map[string]bool{"mega_tap42": true}, done: make(chan struct{})}
			b.edgeCaptures["mega_tapX"] = ec

			bridgeLock.Lock()
			err := b.createCaptureTap("mega_tap42", MirrorTags{Kind: MirrorKindBridge}, func(port []string) error {
				return b.createMirrorVLANs("", "mega_tap42", nil, MirrorTags{Kind: MirrorKindBridge}, port)
			})
			_, tap := b.taps["mega_tap42"]
			mirror := b.mirrors["mega_tap42"]
			forgot := !ec.ports["mega_tap42"]
			bridgeLock.Unlock()

			if !errors.Is(err, fail) && (err == nil || !strings.Contains(err.Error(), fail.Error())) {
				t.Errorf("createCaptureTap = %v, want %v", err, fail)
			}
			if tap || mirror {
				t.Errorf("after the failure: tap %v, mirror %v, want neither", tap, mirror)
			}
			if !forgot {
				t.Error("the edge mirror keeps the old port of the capture tap")
			}
			for _, want := range []string{"get mirror mirror-mega_tap42 -- remove bridge test_bridge mirrors @m", "del-port test_bridge mega_tap42"} {
				if !cmds.has(want) {
					t.Errorf("missing command %q in %q", want, cmds.cmds)
				}
			}
		})
	}
}

// Nothing removed the mirror of a capture when ovs-vsctl failed at the stop.
func TestStopCaptureRetriesMirror(t *testing.T) {
	const (
		row   = "mega_tap42"
		noRow = `ovs-vsctl: no row "mirror-mega_tap42" in table Mirror`
	)

	for name, tc := range map[string]struct {
		text  string // what ovs-vsctl prints when it cannot delete the mirror
		last  string // what it prints at the last retry, or "" when it deletes the mirror
		start bool   // the start of the capture fails, not the stop
		gone  bool   // the mirror is gone without a retry
	}{
		"stop":                     {text: "ovs-vsctl: timeout"},
		"row is gone":              {text: noRow, gone: true},
		"row is gone at the retry": {text: "ovs-vsctl: timeout", last: noRow},
		"start failure":            {text: "ovs-vsctl: timeout", start: true},
	} {
		t.Run(name, func(t *testing.T) {
			useFakeCommands(t)
			useFakeSources(t, newFakeSource())
			lines := recordLog(t, log.ERROR)

			b := edgeBridge()
			b.tapChan = testTapChan()
			brs := bridgesWith(b)

			// the reconcile loop runs ovs-vsctl with bridgeLock held
			setFail := func(text string) {
				bridgeLock.Lock()
				defer bridgeLock.Unlock()

				ovsExec = func(args []string) (string, error) {
					if text != "" && strings.Contains(strings.Join(args, " "), "get mirror") {
						return text, errors.New("exit status 1")
					}
					return "", nil
				}
			}

			if tc.start {
				setFail(tc.text)
				openCaptureSource = func(string, CaptureConfig) (packetSource, error) {
					return nil, errors.New("no such device")
				}
			}

			id, err := b.Capture(filepath.Join(t.TempDir(), "a.pcap"), CaptureConfig{Namespace: "exp", Ports: PortsEdge})
			if (err != nil) != tc.start {
				t.Fatalf("Capture error: %v", err)
			}

			if !tc.start {
				setFail(tc.text)
				if err := b.StopCapture(id); err != nil {
					t.Fatal(err)
				}
			}

			if gone := !slices.Contains(brs.Info()[0].Mirrors, row); gone != tc.gone {
				t.Errorf("mirror is gone after the failure: %v, want %v", gone, tc.gone)
			}

			// a retry that fails keeps the mirror for the next one, and is not in
			// the log again
			for range 2 {
				if err := brs.ReapTaps(); err != nil {
					t.Fatal(err)
				}
			}
			want := 1
			if tc.gone {
				want = 0
			}
			if got := lines("unable to remove mirror"); len(got) != want {
				t.Errorf("lines about the mirror in the log: %q, want %d", got, want)
			}

			setFail(tc.last)
			if err := brs.ReapTaps(); err != nil {
				t.Fatal(err)
			}
			if got := brs.Info()[0].Mirrors; slices.Contains(got, row) {
				t.Errorf("mirrors after the retry: %v", got)
			}

			bridgeLock.Lock()
			defer bridgeLock.Unlock()
			if len(b.edgeCaptures) != 0 || len(b.leftMirrors) != 0 {
				t.Errorf("after the retry: edge captures %v, left mirrors %v", b.edgeCaptures, b.leftMirrors)
			}
		})
	}
}

// failWriter is a pcapfile.Writer whose calls return the errors that are set.
// It records the text that Fail gets.
type failWriter struct {
	pcapfile.Writer

	record, flush, stats, close error

	block chan struct{} // when set, Close waits until it is closed

	mu     sync.Mutex
	failed string
}

func newFailWriter(t *testing.T) *failWriter {
	t.Helper()

	w, err := pcapfile.NewClassic(&bytes.Buffer{}, DefaultSnapLen)
	if err != nil {
		t.Fatal(err)
	}

	return &failWriter{Writer: w}
}

func (w *failWriter) WriteRecord(iface uint32, rec []byte, opt pcapfile.RecordOptions) error {
	if w.record != nil {
		return w.record
	}
	return w.Writer.WriteRecord(iface, rec, opt)
}

func (w *failWriter) Flush() error {
	if w.flush != nil {
		return w.flush
	}
	return w.Writer.Flush()
}

func (w *failWriter) WriteStats(iface uint32, s pcapfile.Stats, comment string) error {
	if w.stats != nil {
		return w.stats
	}
	return w.Writer.WriteStats(iface, s, comment)
}

func (w *failWriter) Close() error {
	if w.block != nil {
		<-w.block
	}
	if w.close != nil {
		return w.close
	}
	return w.Writer.Close()
}

func (w *failWriter) Fail(err string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.failed = err
}

func (w *failWriter) failText() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.failed
}

// StopCapture said success when the last write or the close failed, so nobody
// saw that the file is not complete.
func TestStopCaptureReportsCloseError(t *testing.T) {
	useFakeCommands(t)
	useFakeSources(t, newFakeSource())

	b := edgeBridge()
	b.tapChan = testTapChan()

	w := newFailWriter(t)
	w.close = errors.New("no space left")

	id, err := b.StartEdgeStream(EdgeSelector{Namespace: "exp"}, CaptureConfig{}, w, MirrorTags{Namespace: "exp"})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.StopCapture(id); err == nil || !strings.Contains(err.Error(), "no space left") {
		t.Errorf("StopCapture = %v, want the error of the close", err)
	}

	// the failed stop still removes the capture, its tap, and its mirror
	if _, ok := b.CaptureInfo(id); ok || b.taps["mega_tap42"] != nil || b.mirrors["mega_tap42"] {
		t.Errorf("left after the stop: capture %v, taps %v, mirrors %v", ok, tapNames(b), b.mirrors)
	}
}

// A full capture hid the error of its last write or its close.
func TestFullCaptureReportsWriteError(t *testing.T) {
	fail := errors.New("no space left")

	for name, tc := range map[string]struct {
		set      func(*failWriter)
		told     string // the text that Fail gets before the close
		stopping bool   // StopCapture runs between the last frame and the close
	}{
		"stats":               {set: func(w *failWriter) { w.stats, w.close = fail, errors.New("a later error") }, told: fail.Error()},
		"close":               {set: func(w *failWriter) { w.close = fail }, told: "file reached maxsize"},
		"close during a stop": {set: func(w *failWriter) { w.close, w.block = fail, make(chan struct{}) }, told: "file reached maxsize", stopping: true},
	} {
		t.Run(name, func(t *testing.T) {
			useFakeCommands(t)
			src := newFakeSource()
			useFakeSources(t, src)

			b := edgeBridge()
			b.tapChan = testTapChan()
			w := newFailWriter(t)
			tc.set(w)

			defer func() {
				if got := w.failText(); !strings.Contains(got, tc.told) {
					t.Errorf("the writer got Fail(%q), want %q", got, tc.told)
				}
			}()

			c := CaptureConfig{MaxSize: w.Size() + 1}
			id, err := b.StartEdgeStream(EdgeSelector{Namespace: "exp"}, c, w, MirrorTags{Namespace: "exp"})
			if err != nil {
				t.Fatal(err)
			}
			e := b.captures[id].engine
			src.ch <- make([]byte, 60)

			if !tc.stopping {
				polltest.Until(t, "the capture fails", func() bool {
					info, _ := b.CaptureInfo(id)
					return info.State == CaptureFailed && info.Error == fail.Error()
				})
				// CaptureInfo gave the error already
				if err := b.StopCapture(id); err != nil {
					t.Errorf("StopCapture = %v, want nil", err)
				}
				return
			}

			polltest.Until(t, "the capture is full", func() bool {
				state, _ := e.status()
				return state == CaptureFull
			})
			stopped := make(chan error, 1)
			go func() { stopped <- b.StopCapture(id) }()
			polltest.Until(t, "the stop", e.stopped)
			close(w.block)
			if err := <-stopped; err == nil || !strings.Contains(err.Error(), fail.Error()) {
				t.Errorf("StopCapture = %v, want %v", err, fail)
			}
		})
	}
}

func TestCaptureWriterErrors(t *testing.T) {
	fail := errors.New("disk is broken")

	for step, tc := range map[string]struct {
		set    func(*failWriter)
		atStop bool // the write is the last one, so StopCapture returns the error
	}{
		"record": {set: func(w *failWriter) { w.record = fail }},
		"flush":  {set: func(w *failWriter) { w.flush = fail }},
		"stats":  {set: func(w *failWriter) { w.stats = fail }, atStop: true},
	} {
		t.Run(step, func(t *testing.T) {
			useFakeCommands(t)
			src := newFakeSource()
			useFakeSources(t, src)
			src.ch <- make([]byte, 60)

			b := edgeBridge()
			b.tapChan = testTapChan()
			w := newFailWriter(t)
			tc.set(w)

			id, err := b.StartEdgeStream(EdgeSelector{Namespace: "exp"}, CaptureConfig{}, w, MirrorTags{Namespace: "exp"})
			if err != nil {
				t.Fatal(err)
			}

			if !tc.atStop {
				polltest.Until(t, "the capture fails", func() bool {
					info, _ := b.CaptureInfo(id)
					return info.State == CaptureFailed && strings.Contains(info.Error, fail.Error())
				})
				// the capture ended on its own, so it gives back its tap
				polltest.Until(t, "the capture tap is gone", func() bool {
					_, err := bridgesWith(b).FindTap("mega_tap42")
					return err != nil
				})
			}

			err = b.StopCapture(id)
			if tc.atStop != (err != nil) || tc.atStop && !strings.Contains(err.Error(), fail.Error()) {
				t.Errorf("StopCapture = %v, want an error: %v", err, tc.atStop)
			}
			if got := w.failText(); got != fail.Error() {
				t.Errorf("the writer got Fail(%q), want %q", got, fail)
			}
		})
	}
}

// endlessSource gives an old frame on every read, like a queue that never ends.
type endlessSource struct{ fakeSource }

func (s *endlessSource) ReadPacketData() ([]byte, gopacket.CaptureInfo, error) {
	time.Sleep(100 * time.Microsecond)

	return make([]byte, 60), gopacket.CaptureInfo{Timestamp: time.Unix(1, 0), CaptureLength: 60, Length: 60}, nil
}

func TestCaptureDrainLimit(t *testing.T) {
	oldLimit, oldSource := drainLimit, openCaptureSource
	t.Cleanup(func() { drainLimit, openCaptureSource = oldLimit, oldSource })
	drainLimit = 50 * time.Millisecond
	openCaptureSource = func(string, CaptureConfig) (packetSource, error) { return &endlessSource{}, nil }

	b := testBridge()
	id, err := b.CaptureTap("tap0", os.DevNull, CaptureConfig{})
	if err != nil {
		t.Fatal(err)
	}

	polltest.Within(t, "the stop of a capture with an endless queue", func() {
		if err := b.StopCapture(id); err != nil {
			t.Error(err)
		}
	})
}

// Bug: after its reader left a FIFO, a capture to the FIFO blocked in a write, and
// the stop never returned.
func TestStopCaptureFIFO(t *testing.T) {
	oldLimit := drainLimit
	t.Cleanup(func() { drainLimit = oldLimit })
	drainLimit = 50 * time.Millisecond
	src := newFakeSource()
	useFakeSources(t, src)

	path := filepath.Join(t.TempDir(), "fifo")
	if err := syscall.Mkfifo(path, 0o644); err != nil {
		t.Fatal(err)
	}
	b := testBridge()
	id, err := b.CaptureTap("tap0", path, CaptureConfig{})
	if err != nil {
		t.Fatal(err)
	}

	// more than the FIFO and the buffer of the writer hold
	const frames = 1000
	for range frames {
		src.ch <- make([]byte, 1500)
	}
	polltest.Until(t, "the capture writes", func() bool { return len(src.ch) < frames-40 })

	polltest.Within(t, "the stop of a capture to a FIFO that nobody reads", func() { err = b.StopCapture(id) })
	if err == nil || !strings.Contains(err.Error(), "i/o timeout") {
		t.Errorf("StopCapture = %v, want the timeout of the write", err)
	}
}

func TestCreateFileSinkErrors(t *testing.T) {
	names := []pcapfile.Name{{Addr: "10.0.0.7", Names: []string{"web01"}}}

	for name, tc := range map[string]struct {
		path string
		want error
	}{
		"folder":  {t.TempDir(), syscall.EISDIR},
		"no room": {"/dev/full", syscall.ENOSPC},

		// only a regular file can stay claimed
		"long name":    {filepath.Join(t.TempDir(), strings.Repeat("a", 256)), syscall.ENAMETOOLONG},
		"failed write": {"/proc/self/oom_score_adj", syscall.EINVAL},
	} {
		sink, err := createFileSink(tc.path, "tap0", CaptureConfig{Format: pcapfile.FormatPcapng, Names: names})
		if !errors.Is(err, tc.want) || sink != nil {
			t.Errorf("%v: createFileSink = %v, %v, want %v", name, sink, err, tc.want)
		}

		release, err := ClaimCapturePath(tc.path)
		if err != nil {
			t.Fatalf("%v: the path is still claimed: %v", name, err)
		}
		release()
	}
}

func TestCaptureStartErrors(t *testing.T) {
	edge := func(b *Bridge, c CaptureConfig) (int, error) {
		return b.StartEdgeStream(EdgeSelector{Namespace: "exp"}, c, newFailWriter(t), MirrorTags{Namespace: "exp"})
	}
	bridge := func(b *Bridge, c CaptureConfig) (int, error) { return b.Capture(os.DevNull, c) }
	tap := func(name string) func(*Bridge, CaptureConfig) (int, error) {
		return func(b *Bridge, c CaptureConfig) (int, error) { return b.CaptureTap(name, os.DevNull, c) }
	}

	for name, tc := range map[string]struct {
		start  func(*Bridge, CaptureConfig) (int, error)
		config CaptureConfig
		port   string // the next generated tap name
		want   string
	}{
		"unknown tap":        {start: tap("none"), want: "unknown tap"},
		"defunct tap":        {start: tap("t4"), want: "unknown tap"},
		"bridge, taken name": {start: bridge, port: "t1", want: "already on bridge"},
		"stream, taken name": {start: edge, port: "t1", want: "already on bridge"},
		"bridge, bad config": {start: bridge, config: CaptureConfig{SnapLen: 5}, port: "mega_tap42", want: "snaplen"},
		"stream, bad config": {start: edge, config: CaptureConfig{SnapLen: 5}, port: "mega_tap42", want: "snaplen"},
		"tap, bad config":    {start: tap("t1"), config: CaptureConfig{SnapLen: 5}, want: "snaplen"},
	} {
		m := useOVSModel(t, "test_bridge")
		b := edgeBridge()
		for _, port := range b.edgePorts(EdgeSelector{Namespace: "exp"}) {
			m.ports[port] = modelPort{ifaces: []string{port}}
		}
		ports := m.portNames()
		b.tapChan = make(chan string, 1)
		b.tapChan <- tc.port

		if _, err := tc.start(b, tc.config); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%v: got %v, want %q", name, err, tc.want)
		}
		if got := m.portNames(); !slices.Equal(got, ports) || len(m.mirrorNames()) != 0 {
			t.Errorf("%v: ports %v and mirrors %v after the failure, want ports %v", name, got, m.mirrorNames(), ports)
		}
		if len(b.mirrors) != 1 || len(b.captures) != 0 || b.taps["mega_tap42"] != nil {
			t.Errorf("%v: mirrors %v, captures %v, taps %v after the failure", name, b.mirrors, b.captures, tapNames(b))
		}
	}
}

// TestCaptureEndsDuringDestroy checks that a capture that ended on its own
// leaves its tap and mirror to destroy.
func TestCaptureEndsDuringDestroy(t *testing.T) {
	useFakeCommands(t)
	useFakeSources(t, newFakeSource())

	b := testBridge()
	b.tapChan = testTapChan()
	id, err := b.Capture(os.DevNull, CaptureConfig{})
	if err != nil {
		t.Fatal(err)
	}
	c := b.captures[id]

	b.setDestroyed()
	b.captureEnded(c)
	if c.released || !b.mirrors["mega_tap42"] || b.taps["mega_tap42"].Defunct {
		t.Errorf("captureEnded released the tap or the mirror of a destroyed bridge: %v, %+v", b.mirrors, b.taps["mega_tap42"])
	}

	bridgeLock.Lock()
	b.stopCapturesLocked()
	bridgeLock.Unlock()
	if !c.released || b.mirrors["mega_tap42"] {
		t.Errorf("mirrors after the stop: %v", b.mirrors)
	}
}

// FuzzParseSize checks that a size is in range and reads back as itself.
func FuzzParseSize(f *testing.F) {
	for _, s := range []string{"0", "1000", "2K", "10240M", "1g", "", "M", "-1", "1T", "1.5G", "99999999999G", "1\u212a", "4611686018427387904"} {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, s string) {
		n, err := ParseSize(s)
		if err != nil {
			return
		}
		if n < 0 || n > 1<<62 {
			t.Fatalf("ParseSize(%q) = %d", s, n)
		}
		if again, err := ParseSize(strconv.FormatInt(n, 10)); err != nil || again != n {
			t.Fatalf("ParseSize of the result %d of %q = %d, %v", n, s, again, err)
		}
	})
}

func TestBridgeCaptureVLANs(t *testing.T) {
	cmds := useFakeCommands(t)
	useFakeSources(t, newFakeSource())

	b := testBridge()
	b.tapChan = testTapChan()
	id, err := b.Capture(os.DevNull, CaptureConfig{VLANs: []int{101, 102}})
	if err != nil {
		t.Fatal(err)
	}
	defer b.StopCapture(id)

	if want := "create mirror name=mirror-mega_tap42 output-port=@dst select-all=true select-vlan=101,102"; !cmds.has(want) {
		t.Errorf("missing %q in %q", want, cmds.cmds)
	}
}

// The tap of a capture was in the host taps and gave the bridge VLAN 0.
func TestCaptureTapIsNotHostTap(t *testing.T) {
	for name, start := range map[string]func(*testing.T, *Bridge) (int, error){
		"bridge": func(t *testing.T, b *Bridge) (int, error) {
			return b.Capture(os.DevNull, CaptureConfig{})
		},
		"edge stream": func(t *testing.T, b *Bridge) (int, error) {
			return b.StartEdgeStream(EdgeSelector{Namespace: "exp"}, CaptureConfig{}, newFailWriter(t), MirrorTags{})
		},
	} {
		t.Run(name, func(t *testing.T) {
			useFakeCommands(t)
			useFakeSources(t, newFakeSource())

			b := testBridge()
			b.tapChan = testTapChan()
			b.taps = map[string]*Tap{
				"host": {Name: "host", VLAN: 5, Host: true, Namespace: "exp"},
				"vm":   {Name: "vm", VLAN: 7, Namespace: "exp"},
			}
			bs := bridgesWith(b)

			check := func(vlans ...int) {
				t.Helper()
				if got := bs.HostTaps(); len(got) != 1 || got[0].Name != "host" {
					t.Errorf("HostTaps() = %+v, want only host", got)
				}
				if got := bs.Info()[0].VLANs; !slices.Equal(got, vlans) {
					t.Errorf("active VLANs %v, want %v", got, vlans)
				}
			}

			id, err := start(t, b)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := bs.FindTap("mega_tap42"); err != nil {
				t.Errorf("FindTap of the capture tap: %v", err)
			}
			check(5, 7)

			// a tap that a user made with no VLAN stays in the list
			bridgeLock.Lock()
			b.taps["host"].VLAN = 0
			bridgeLock.Unlock()
			check(0, 7)

			if err := b.StopCapture(id); err != nil {
				t.Fatal(err)
			}
			check(0, 7)
		})
	}
}

func TestOpenSourceMissingDevice(t *testing.T) {
	if src, err := openSource("mmtmissing", CaptureConfig{}); err == nil {
		src.Close()
		t.Error("openSource of a missing device did not fail")
	}
}

func TestOpenSourceDirections(t *testing.T) {
	testenv.RequirePrivileged(t)
	testenv.NetNS(t)

	const name, peer = "mmtdir0", "mmtdir1"
	cleanupLinks(t, name)
	if err := netlink.LinkAdd(&netlink.Veth{LinkAttrs: netlink.LinkAttrs{Name: name}, PeerName: peer}); err != nil {
		t.Fatal(err)
	}

	// send sends a frame out of link, with v as the last byte of its source
	send := func(link string, v byte) {
		t.Helper()
		h, err := pcap.OpenLive(link, 1600, false, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close()

		frame := make([]byte, 60)
		copy(frame, []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 2, 0, 0, 0, 0, v, 0x88, 0xb5})
		if err := h.WritePacketData(frame); err != nil {
			t.Fatal(err)
		}
	}
	for _, link := range []string{name, peer} {
		if err := upInterface(link, false); err != nil {
			t.Fatal(err)
		}
	}

	const in, out = 1, 2
	for direction, want := range map[string][]byte{DirectionIn: {in}, DirectionOut: {out}, DirectionBoth: {in, out}} {
		src, err := openSource(name, CaptureConfig{Direction: direction, Filter: "ether proto 0x88b5"})
		if err != nil {
			t.Fatal(err)
		}
		send(peer, in)
		send(name, out)

		// a read that times out when all the frames are here ends the capture
		var got []byte
		for timeouts := 0; timeouts < 20; {
			data, _, err := src.ReadPacketData()
			if err == errSourceTimeout {
				if timeouts++; len(got) >= len(want) {
					break
				}
				continue
			} else if err != nil {
				t.Fatal(err)
			}
			got = append(got, data[11])
		}
		src.Close()

		slices.Sort(got)
		if !bytes.Equal(got, want) {
			t.Errorf("direction %v: frames %v, want %v", direction, got, want)
		}
	}

	if src, err := openSource(name, CaptureConfig{Filter: "tcp port eighty"}); err == nil {
		src.Close()
		t.Error("openSource with a bad filter did not fail")
	}
}

// Bug: a bridge capture that started after the destroy of its bridge succeeded,
// and nothing stopped it.
func TestCaptureDestroyedBridge(t *testing.T) {
	cmds := useFakeCommands(t)
	useFakeSources(t, newFakeSource(), newFakeSource())

	b := testBridge()
	b.preExist = true // the bridge stays in Open vSwitch
	b.tapChan = testTapChan()
	if err := bridgesWith(b).DestroyBridge(b.Name); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(t.TempDir(), "f")
	for _, c := range []CaptureConfig{{}, {Ports: PortsEdge, Namespace: "exp"}} {
		if id, err := b.Capture(path, c); err == nil || err.Error() != "bridge test_bridge is destroyed" {
			t.Errorf("Capture with ports %q = %v, %v, want an error", c.Ports, id, err)
		}
	}
	if cmds.has("add-port") || len(b.captures) != 0 {
		t.Errorf("the destroyed bridge has %d captures after the commands %q", len(b.captures), cmds.cmds)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the refused capture made its file: %v", err)
	}
}
