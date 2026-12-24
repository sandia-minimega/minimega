// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package nscapture

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/pcapfile"
	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"

	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/pcapgo"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Unix(1762351353, 0)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// frame returns a 60-byte frame with source MAC src and payload byte v.
func frame(src net.HardwareAddr, v byte) []byte {
	f := make([]byte, 60)
	copy(f[6:], src)
	f[59] = v
	return f
}

func rec(ts time.Time, data []byte) []byte {
	return pcapfile.AppendRecord(nil, ts, len(data), data)
}

// batch builds a batch of classic records at the given times.
func batch(host, bridge string, seq uint64, through time.Time, times ...time.Time) *Batch {
	b := &Batch{Host: host, Bridge: bridge, Seq: seq, Through: through.UnixNano(), Format: FormatClassic, Token: 7}
	for i, ts := range times {
		b.Data = append(b.Data, rec(ts, frame(net.HardwareAddr{0, 0, 0, 0, 0, byte(i)}, byte(seq)))...)
		b.Packets++
		b.Captured++
	}
	return b
}

// packet is one packet that readPackets reads from a capture file.
type packet struct {
	time  int64
	iface string // empty for pcap
	data  []byte
}

// readPackets returns the packets of a pcap or a pcapng file.
func readPackets(data []byte) ([]packet, error) {
	var next func() ([]byte, gopacket.CaptureInfo, error)
	iface := func(int) string { return "" }

	if bytes.HasPrefix(data, []byte{0x0a, 0x0d, 0x0d, 0x0a}) {
		r, err := pcapgo.NewNgReader(bytes.NewReader(data), pcapgo.DefaultNgReaderOptions)
		if errors.Is(err, io.EOF) {
			return nil, nil // the file has no interface
		} else if err != nil {
			return nil, err
		}
		next = r.ReadPacketData
		iface = func(i int) string {
			v, _ := r.Interface(i)
			return v.Name
		}
	} else {
		r, err := pcapgo.NewReader(bytes.NewReader(data))
		if err != nil {
			return nil, err
		}
		next = r.ReadPacketData
	}

	var res []packet
	for {
		d, ci, err := next()
		if errors.Is(err, io.EOF) {
			return res, nil
		} else if err != nil {
			return nil, err
		}
		res = append(res, packet{ci.Timestamp.UnixNano(), iface(ci.InterfaceIndex), slices.Clone(d)})
	}
}

func readTimes(t *testing.T, data []byte) []int64 {
	t.Helper()

	packets, err := readPackets(data)
	if err != nil {
		t.Fatal(err)
	}

	var res []int64
	for _, p := range packets {
		res = append(res, p.time)
	}
	return res
}

// readPayloads returns the last byte of each packet of a capture file.
func readPayloads(t *testing.T, data []byte) []byte {
	t.Helper()

	packets, err := readPackets(data)
	if err != nil {
		t.Fatal(err)
	}

	var res []byte
	for _, p := range packets {
		res = append(res, p.data[len(p.data)-1])
	}
	return res
}

// newWriter returns a writer for a file of the given format, and the file.
func newWriter(t *testing.T, format string) (pcapfile.Writer, *bytes.Buffer) {
	t.Helper()

	var buf bytes.Buffer
	var w pcapfile.Writer
	var err error
	if format == pcapfile.FormatPcapng {
		w, err = pcapfile.NewNg(&buf, pcapfile.Section{UserAppl: "minimega test"})
	} else {
		w, err = pcapfile.NewClassic(&buf, 1600)
	}
	if err != nil {
		t.Fatal(err)
	}

	return w, &buf
}

func TestSplitRecords(t *testing.T) {
	now := time.Unix(100, 5)
	good := append(rec(now, make([]byte, 60)), rec(now, make([]byte, 70))...)

	if r, err := splitRecords(good, FormatClassic, 2, 1600); err != nil || len(r) != 2 || r[0].ts != now.UnixNano() {
		t.Errorf("good batch: %v %v", r, err)
	}

	ng := appendNgRecord(nil, rec(now, make([]byte, 60)), 3, 2)
	if r, err := splitRecords(ng, FormatNg, 1, 1600); err != nil || r[0].port != 3 || r[0].dropsB4 != 2 || len(r[0].rec) != 76 {
		t.Errorf("ng batch: %v %v", r, err)
	}

	// the longest record that the snaplen allows, then a record with no data
	limit := append(rec(now, make([]byte, 60)), rec(now, nil)...)
	if r, err := splitRecords(limit, FormatClassic, 2, 60); err != nil || len(r) != 2 || len(r[1].rec) != pcapfile.RecordHeaderLen {
		t.Errorf("batch at the limits: %v %v", r, err)
	}

	badTime := rec(now, make([]byte, 60))
	binary.LittleEndian.PutUint32(badTime[4:], 1e9)

	for name, tc := range map[string]struct {
		data    []byte
		format  uint8
		packets uint32
		snaplen uint32
	}{
		"count":    {good, FormatClassic, 3, 1600},
		"more":     {good, FormatClassic, 1, 1600},
		"snaplen":  {good, FormatClassic, 2, 64},
		"short":    {good[:10], FormatClassic, 1, 1600},
		"past":     {good[:len(good)-1], FormatClassic, 2, 1600},
		"nsec":     {badTime, FormatClassic, 1, 1600},
		"format 0": {good, 0, 2, 1600},
		"format 3": {good, 3, 2, 1600},
	} {
		if _, err := splitRecords(tc.data, tc.format, tc.packets, tc.snaplen); !errors.Is(err, ErrMalformed) {
			t.Errorf("%s: got %v", name, err)
		}
	}
}

func FuzzSplitRecords(f *testing.F) {
	now := time.Unix(100, 5)
	for _, snaplen := range []uint32{0, 1600} {
		f.Add(rec(now, make([]byte, 60)), FormatClassic, uint32(1), snaplen)
		f.Add(appendNgRecord(nil, rec(now, make([]byte, 60)), 1, 0), FormatNg, uint32(1), snaplen)
	}

	f.Fuzz(func(t *testing.T, data []byte, format uint8, packets, snaplen uint32) {
		recs, err := splitRecords(data, format, packets, snaplen)
		if err != nil {
			if !errors.Is(err, ErrMalformed) {
				t.Fatalf("error = %v, want ErrMalformed", err)
			}
			return
		}
		if len(recs) != int(packets) {
			t.Fatalf("%d records, want %d", len(recs), packets)
		}

		w, err := pcapfile.NewClassic(io.Discard, snaplen)
		if err != nil {
			t.Fatal(err)
		}

		var joined []byte
		for _, r := range recs {
			if err := w.WriteRecord(0, r.rec, pcapfile.RecordOptions{}); err != nil {
				t.Fatalf("the writer does not accept a record: %v", err)
			}
			if format == FormatNg {
				joined = appendNgRecord(joined, r.rec, r.port, r.dropsB4)
			} else {
				joined = append(joined, r.rec...)
			}
		}
		if !bytes.Equal(joined, data) {
			t.Fatalf("the records are %x, want %x", joined, data)
		}
	})
}

// FuzzMergerAdd checks that a batch from one host cannot end the capture of the
// others or damage the file.
func FuzzMergerAdd(f *testing.F) {
	r := rec(newFakeClock().Now(), frame(net.HardwareAddr{2, 0, 0, 0, 0, 1}, 1))
	f.Add(r, FormatClassic, uint32(1), uint64(2), int64(0), int64(0), true, "tap", "10.0.0.1")
	f.Add(appendNgRecord(nil, r, 1, 3), FormatNg, uint32(1), uint64(1), int64(5), int64(-5), false, "tap", "x")
	f.Add([]byte("junk"), uint8(0), uint32(9), uint64(1)<<63, int64(1)<<62, int64(1)<<62, true, "", "")
	f.Add([]byte{}, FormatClassic, uint32(0), ^uint64(0), int64(0), int64(0), true, "", "")

	f.Fuzz(func(t *testing.T, data []byte, format uint8, packets uint32, seq uint64, through, skew int64, final bool, port, addr string) {
		clock := newFakeClock()
		w, buf := newWriter(t, pcapfile.FormatPcapng)
		m := NewMerger(MergerConfig{Namespace: "exp", Token: 7, SnapLen: 1600, Names: true}, w, clock)

		m.Add(batch("c1", "br", 1, clock.Now(), clock.Now().Add(-time.Millisecond)))
		m.Add(&Batch{Host: "c2", Bridge: "br", Token: 7, Data: data, Format: format, Packets: packets, Seq: seq,
			Through: through, SkewNS: skew, Final: final,
			PortTable: []PortInfo{{Index: 1, Port: port, VM: port, Addrs: []string{addr}}}})
		m.Tick()
		clock.Advance(DefaultWindow)
		m.Tick()
		m.Status()
		m.Add(&Batch{Host: "c2", Token: 7, Final: true, Finals: map[string]uint64{"br": seq}})

		if err := m.Finish([]string{"c1", "c2"}); err != nil {
			t.Fatalf("the batch of c2 ended the capture: %v", err)
		}
		file, err := readPackets(buf.Bytes())
		if err != nil {
			t.Fatalf("read the file: %v", err)
		}

		var n int
		for _, p := range file {
			if p.iface == "c1/br" {
				n++
			}
		}
		if n != 1 {
			t.Fatalf("the file has %d records of c1, want 1", n)
		}
	})
}

func newTestMerger(t *testing.T, clock Clock, maxSize int64) (*Merger, *bytes.Buffer) {
	t.Helper()

	w, buf := newWriter(t, pcapfile.FormatPcap)

	return NewMerger(MergerConfig{Namespace: "exp", Token: 7, SnapLen: 1600, MaxSize: maxSize}, w, clock), buf
}

func TestMergerOrder(t *testing.T) {
	clock := newFakeClock()
	m, buf := newTestMerger(t, clock, 0)

	t0 := clock.Now().Add(-time.Second)
	at := func(ms int) time.Time { return t0.Add(time.Duration(ms) * time.Millisecond) }

	// c2 batch 2 comes before batch 1; c1 sends a duplicate and a heartbeat
	m.Add(batch("c1", "br", 1, at(30), at(10), at(30)))
	m.Add(batch("c2", "br", 2, at(60), at(50), at(60)))
	m.Add(batch("c2", "br", 1, at(40), at(20), at(40)))
	if seq, ok := m.Add(batch("c1", "br", 1, at(30), at(10), at(30))); !ok || seq != 1 {
		t.Errorf("Add() of a duplicate = %v, %v; want 1, true", seq, ok)
	}

	// the watermark is the oldest through of the live streams: c1 at 30
	m.Tick()
	if got := readTimes(t, buf.Bytes()); len(got) != 0 {
		t.Fatalf("wrote before flush: %v", got)
	}
	m.w.Flush()
	if got := readTimes(t, buf.Bytes()); len(got) != 3 {
		t.Fatalf("wrote %d records up to the watermark, want 3", len(got))
	}

	m.Add(batch("c1", "br", 2, at(70)))
	m.Tick()

	// a record older than the last written one is late and still written
	m.Add(batch("c1", "br", 3, at(80), at(5)))

	streams, sum := m.Status()
	if len(streams) != 2 || sum.Dup != 1 || sum.Late != 1 {
		t.Errorf("status %+v %+v", streams, sum)
	}

	m.Add(&Batch{Host: "c1", Final: true, Token: 7})
	m.Add(&Batch{Host: "c2", Final: true, Token: 7})
	if !m.Done([]string{"c1", "c2"}) {
		t.Error("not done after the final batches")
	}

	if err := m.Finish([]string{"c1", "c2"}); err != nil {
		t.Fatal(err)
	}

	got := readTimes(t, buf.Bytes())
	want := []int64{at(10).UnixNano(), at(20).UnixNano(), at(30).UnixNano(), at(40).UnixNano(),
		at(50).UnixNano(), at(60).UnixNano(), at(5).UnixNano()}
	if len(got) != len(want) {
		t.Fatalf("got %d records, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("record %d at %v, want %v", i, got[i], want[i])
		}
	}
}

// TestMergerSameTime checks the order of records with the same time: by stream,
// then by batch, then by the position in the batch.
func TestMergerSameTime(t *testing.T) {
	clock := newFakeClock()
	m, buf := newTestMerger(t, clock, 0)

	now := clock.Now()
	add := func(host string, seq uint64, payload ...byte) {
		b := &Batch{Host: host, Bridge: "br", Seq: seq, Through: now.UnixNano(), Format: FormatClassic, Token: 7}
		for _, v := range payload {
			b.Data = append(b.Data, rec(now, frame(net.HardwareAddr{2, 0, 0, 0, 0, 1}, v))...)
			b.Packets++
		}
		m.Add(b)
	}

	add("c1", 1, 1, 2, 3)
	add("c2", 1, 6, 7)
	add("c2", 2, 8, 9)
	add("c1", 2, 4, 5)
	if err := m.Finish(nil); err != nil {
		t.Fatal(err)
	}

	if got, want := readPayloads(t, buf.Bytes()), []byte{1, 2, 3, 4, 5, 6, 7, 8, 9}; !slices.Equal(got, want) {
		t.Errorf("records in order %v, want %v", got, want)
	}
}

func TestMergerFlush(t *testing.T) {
	clock := newFakeClock()
	m, buf := newTestMerger(t, clock, 0)

	m.Add(batch("c1", "br", 1, clock.Now(), clock.Now().Add(-time.Second)))
	for _, tc := range []struct {
		wait time.Duration
		want int
	}{{FlushInterval - 1, 0}, {1, 1}} {
		clock.Advance(tc.wait)
		m.Tick()
		if got := readTimes(t, buf.Bytes()); len(got) != tc.want {
			t.Errorf("file has %d records %v later, want %d", len(got), tc.wait, tc.want)
		}
	}
}

func TestMergerTokenAndStall(t *testing.T) {
	clock := newFakeClock()
	m, _ := newTestMerger(t, clock, 0)

	b := batch("c1", "br", 1, clock.Now())
	b.Token = 8
	if _, ok := m.Add(b); ok {
		t.Error("batch with an unknown token accepted")
	}

	m.Add(batch("c1", "br", 1, clock.Now()))
	m.Add(batch("c2", "br", 1, clock.Now().Add(-500*time.Millisecond)))

	clock.Advance(StallTimeout)
	m.Add(batch("c1", "br", 2, clock.Now()))

	streams, sum := m.Status()
	if streams[0].State != StateRunning || streams[1].State != StateStalled {
		t.Errorf("states %v %v", streams[0].State, streams[1].State)
	}
	lag := StallTimeout + 500*time.Millisecond
	if streams[0].Lag != 0 || streams[1].Lag != lag || sum.Lag != lag {
		t.Errorf("lags %v and %v, total %v; want 0, %v and %v", streams[0].Lag, streams[1].Lag, sum.Lag, lag, lag)
	}

	// the stalled stream does not hold back the watermark
	if w := m.Watermark(); w != clock.Now().UnixNano() {
		t.Errorf("watermark %v, want %v", w, clock.Now().UnixNano())
	}

	// a stream with no batch in order has no lag yet
	m.Add(batch("c3", "br", 2, clock.Now()))
	if streams, _ := m.Status(); streams[2].Lag != 0 {
		t.Errorf("lag %v of a stream without batch 1, want 0", streams[2].Lag)
	}
}

func TestMergerGapAndWindow(t *testing.T) {
	clock := newFakeClock()
	m, buf := newTestMerger(t, clock, 0)

	now := clock.Now()
	m.Add(batch("c1", "br", 1, now.Add(-2*time.Second), now.Add(-3*time.Second)))
	m.Add(batch("c1", "br", 3, now, now.Add(-time.Millisecond)))

	// a slow stream does not hold back the others for more than the window
	m.Add(batch("c2", "br", 1, now.Add(-10*time.Second), now.Add(-10*time.Second)))
	m.Tick()
	m.w.Flush()
	if got := readTimes(t, buf.Bytes()); len(got) != 2 {
		t.Errorf("wrote %d records, want 2 within the window", len(got))
	}

	// the gap timeout is half the window
	for _, tc := range []struct {
		wait time.Duration
		want uint64
	}{{DefaultWindow/2 - 1, 0}, {1, 1}} {
		clock.Advance(tc.wait)
		m.Tick()
		if got := m.streams["c1/br"].lostBatches; got != tc.want {
			t.Errorf("lost batches %v after %v, want %v", got, tc.wait, tc.want)
		}
	}

	clock.Advance(DefaultWindow / 2)
	m.Tick()
	m.w.Flush()

	if got := readTimes(t, buf.Bytes()); len(got) != 3 {
		t.Errorf("wrote %d records after the gap timeout, want 3", len(got))
	}
}

// TestMergerGapInOrder checks that the batches after a lost batch are written
// in order and not late.
func TestMergerGapInOrder(t *testing.T) {
	clock := newFakeClock()
	m, buf := newTestMerger(t, clock, 0)

	for seq := uint64(1); seq <= 150; seq++ {
		clock.Advance(50 * time.Millisecond)
		now := clock.Now()
		for _, host := range []string{"c1", "c2"} {
			if host == "c1" && seq == 3 {
				continue // lost
			}
			m.Add(batch(host, "br", seq, now.Add(-5*time.Millisecond), now.Add(-20*time.Millisecond), now.Add(-10*time.Millisecond)))
		}
		m.Tick()
	}

	m.Add(&Batch{Host: "c1", Final: true, Token: 7})
	m.Add(&Batch{Host: "c2", Final: true, Token: 7})
	if err := m.Finish([]string{"c1", "c2"}); err != nil {
		t.Fatal(err)
	}

	if _, sum := m.Status(); sum.Late != 0 {
		t.Errorf("%d late records, want 0", sum.Late)
	}

	got := readTimes(t, buf.Bytes())
	if len(got) != 2*(2*150-1) {
		t.Errorf("file has %d records, want %d", len(got), 2*(2*150-1))
	}
	if !slices.IsSorted(got) {
		t.Error("records out of order")
	}
}

// TestMergerSkew checks that the records of a host whose clock lags more than
// the window are in order on the clock of the head, and not late. The file
// keeps the timestamps of the host.
func TestMergerSkew(t *testing.T) {
	clock := newFakeClock()
	m, buf := newTestMerger(t, clock, 0)

	const skew = 3 * time.Second
	mac := net.HardwareAddr{2, 0, 0, 0, 0, 1}

	t0 := clock.Now()
	at := func(ms int) time.Time { return t0.Add(-time.Duration(ms) * time.Millisecond) }

	// add adds a batch with a record for each time in ms before t0, on the
	// head clock. The payload of a record is its time in tens of ms.
	add := func(host string, seq uint64, through int, times ...int) {
		var hostSkew time.Duration
		if host == "c2" {
			hostSkew = skew
		}
		b := &Batch{Host: host, Bridge: "br", Seq: seq, Through: at(through).Add(-hostSkew).UnixNano(),
			Format: FormatClassic, Token: 7, SkewNS: int64(hostSkew)}
		for _, ms := range times {
			b.Data = append(b.Data, rec(at(ms).Add(-hostSkew), frame(mac, byte(ms/10)))...)
			b.Packets++
		}
		m.Add(b)
	}

	add("c1", 1, 750, 900, 800)
	add("c2", 1, 700, 850, 750)
	m.Tick()

	clock.Advance(200 * time.Millisecond)
	add("c1", 2, 550, 600)
	add("c2", 2, 500, 650)
	m.Tick()

	m.Add(&Batch{Host: "c1", Final: true, Token: 7})
	m.Add(&Batch{Host: "c2", Final: true, Token: 7})
	if err := m.Finish([]string{"c1", "c2"}); err != nil {
		t.Fatal(err)
	}

	if _, sum := m.Status(); sum.Late != 0 {
		t.Errorf("%d late records, want 0", sum.Late)
	}

	r, err := pcapgo.NewReader(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatal(err)
	}

	var order []int
	var c2 int64
	for {
		data, ci, err := r.ReadPacketData()
		if errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		order = append(order, int(data[59]))
		if data[59] == 85 {
			c2 = ci.Timestamp.UnixNano()
		}
	}

	if want := []int{90, 85, 80, 75, 65, 60}; !slices.Equal(order, want) {
		t.Errorf("records in order %v, want %v (tens of ms before the start)", order, want)
	}
	if want := at(850).Add(-skew).UnixNano(); c2 != want {
		t.Errorf("record of c2 at %v, want the host time %v", c2, want)
	}
}

// TestMergerMaxSize checks that a classic merge of three records writes each
// record that fits in maxsize, and that it is full only when one does not fit.
func TestMergerMaxSize(t *testing.T) {
	const header, record = 24, 16 + 60

	for name, tc := range map[string]struct {
		maxSize int64
		want    int
	}{
		"room for two":             {header + 2*record, 2},
		"one byte less than three": {header + 3*record - 1, 2},
		"room for three":           {header + 3*record, 3},
	} {
		t.Run(name, func(t *testing.T) {
			clock := newFakeClock()
			m, buf := newTestMerger(t, clock, tc.maxSize)

			now := clock.Now()
			m.Add(batch("c1", "br", 1, now, now.Add(-3*time.Second), now.Add(-2*time.Second), now.Add(-time.Second)))
			clock.Advance(2 * time.Second)
			m.Tick()

			if full := tc.want < 3; m.Full() != full {
				t.Errorf("Full() = %v, want %v", m.Full(), full)
			}

			m.Add(&Batch{Host: "c1", Final: true, Token: 7})
			if err := m.Finish([]string{"c1"}); err != nil {
				t.Fatal(err)
			}

			if size := header + tc.want*record; buf.Len() != size {
				t.Errorf("file size = %d, want %d", buf.Len(), size)
			}
			if got := readTimes(t, buf.Bytes()); len(got) != tc.want {
				t.Errorf("file has %d records, want %d", len(got), tc.want)
			}
		})
	}
}

func TestMergerPcapng(t *testing.T) {
	clock := newFakeClock()

	var buf bytes.Buffer
	w, err := pcapfile.NewNg(&buf, pcapfile.Section{UserAppl: "minimega test"})
	if err != nil {
		t.Fatal(err)
	}

	m := NewMerger(MergerConfig{Namespace: "exp", Token: 7, SnapLen: 1600, Names: true}, w, clock)

	mac := net.HardwareAddr{2, 0, 0, 0, 0, 1}
	now := clock.Now().Add(-time.Second)

	b := &Batch{Host: "c1", Bridge: "br", Seq: 1, Through: now.UnixNano(), Format: FormatNg, Token: 7, Packets: 2,
		PortTable: []PortInfo{{Index: 1, Port: "mega_tap3", MAC: mac.String(), VLAN: 101, VM: "web01", VMIface: 2, Addrs: []string{"10.0.0.7"}}}}
	b.Data = appendNgRecord(b.Data, rec(now, frame(mac, 1)), 1, 0)
	b.Data = appendNgRecord(b.Data, rec(now, frame(net.HardwareAddr{9, 9, 9, 9, 9, 9}, 2)), 0, 4)
	m.Add(b)
	m.Add(&Batch{Host: "c1", Final: true, Token: 7})

	if err := m.Finish([]string{"c1"}); err != nil {
		t.Fatal(err)
	}

	r, err := pcapgo.NewNgReader(bytes.NewReader(buf.Bytes()), pcapgo.DefaultNgReaderOptions)
	if err != nil {
		t.Fatal(err)
	}

	var ifaces []int
	for {
		_, ci, err := r.ReadPacketData()
		if errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		ifaces = append(ifaces, ci.InterfaceIndex)
	}

	if len(ifaces) != 2 || ifaces[0] == ifaces[1] {
		t.Fatalf("interfaces %v, want two different", ifaces)
	}

	i0, _ := r.Interface(ifaces[0])
	i1, _ := r.Interface(ifaces[1])
	if i0.Name != "c1/br/mega_tap3" || i1.Name != "c1/br" {
		t.Errorf("interface names %q %q", i0.Name, i1.Name)
	}
	if want := "web01 interface 2, VLAN 101"; i0.Description != want {
		t.Errorf("interface description %q, want %q", i0.Description, want)
	}
}

// fakeSender records the batches it gets, and fails while fail is set.
type fakeSender struct {
	mu      sync.Mutex
	batches []Batch
	fail    bool
	calls   int
	onFinal func() // if set, called in the send of a final batch
}

func (f *fakeSender) Send(host string, body interface{}) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.calls++
	if f.fail {
		return errors.New("no route")
	}
	b := body.(Batch)
	f.batches = append(f.batches, b)
	if b.Final && f.onFinal != nil {
		f.onFinal()
	}
	return nil
}

func (f *fakeSender) get() []Batch {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Batch(nil), f.batches...)
}

func TestStreamBatches(t *testing.T) {
	clock := newFakeClock()
	sender := &fakeSender{}
	s := NewStream(StreamConfig{Namespace: "exp", Head: "head", Host: "c1", Bridge: "br", ID: 1, Token: 7}, sender, clock)
	if f := s.Format(); f != pcapfile.FormatPcap {
		t.Errorf("format %q, want %q", f, pcapfile.FormatPcap)
	}

	mac := net.HardwareAddr{2, 0, 0, 0, 0, 1}

	// flush flushes the stream d later, which must then have made n batches
	flush := func(d time.Duration, n uint64) {
		t.Helper()

		clock.Advance(d)
		s.Flush()
		if got := s.FinalSeq(); got != n {
			t.Fatalf("%d batches after Flush(), want %d", got, n)
		}
	}

	// no batch without a record; the age of a batch starts at its first record
	flush(BatchAge, 0)
	s.WriteRecord(0, rec(clock.Now(), frame(mac, 1)), pcapfile.RecordOptions{})
	flush(BatchAge-1, 0)
	flush(1, 1)

	polltest.Until(t, "first batch", func() bool { return len(sender.get()) == 1 })

	b := sender.get()[0]
	if b.Seq != 1 || b.Packets != 1 || b.Captured != 1 || b.Token != 7 {
		t.Errorf("first batch %+v", b)
	}

	// an idle stream sends heartbeats
	flush(HeartbeatPeriod-1, 1)
	flush(1, 2)
	polltest.Until(t, "heartbeat", func() bool { return len(sender.get()) == 2 })
	if hb := sender.get()[1]; hb.Packets != 0 || hb.Seq != 2 || hb.Through <= b.Through {
		t.Errorf("heartbeat %+v", hb)
	}

	// a full batch goes at once
	big := make([]byte, 1500)
	copy(big[6:], mac)
	for i := 0; i < BatchTarget/1516+1; i++ {
		s.WriteRecord(0, rec(clock.Now(), big), pcapfile.RecordOptions{})
	}
	polltest.Until(t, "size flush", func() bool { return len(sender.get()) == 3 })

	s.Fail("bridge destroyed")
	s.Close()

	got := sender.get()
	last := got[len(got)-1]
	if !last.Final || last.Err != "bridge destroyed" {
		t.Errorf("final batch %+v", last)
	}
}

// TestStreamThrough checks the time up to which a batch has all records: 10 ms
// before the newest record, but at least 100 ms before the last idle time.
func TestStreamThrough(t *testing.T) {
	const ms = time.Millisecond

	for name, tc := range map[string]struct {
		records []time.Duration // from the start of the stream
		want    time.Duration
	}{
		"no record":            {nil, -100 * ms},
		"old record":           {[]time.Duration{-95 * ms}, -100 * ms},
		"new record":           {[]time.Duration{0}, -10 * ms},
		"records not in order": {[]time.Duration{0, -50 * ms}, -10 * ms},
	} {
		clock := newFakeClock()
		sender := &fakeSender{}
		s := NewStream(StreamConfig{Head: "head", Host: "c1", Bridge: "br", Token: 7}, sender, clock)

		for _, d := range tc.records {
			if err := s.WriteRecord(0, rec(clock.Now().Add(d), make([]byte, 60)), pcapfile.RecordOptions{}); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}

		if got := time.Duration(sender.get()[0].Through - clock.Now().UnixNano()); got != tc.want {
			t.Errorf("%s: through %v, want %v", name, got, tc.want)
		}
	}
}

func TestStreamWindowAndAck(t *testing.T) {
	clock := newFakeClock()
	sender := &fakeSender{}
	s := NewStream(StreamConfig{Head: "head", Host: "c1", Bridge: "br", Token: 7}, sender, clock)

	for i := 0; i < 12; i++ {
		clock.Advance(HeartbeatPeriod)
		s.Flush()
	}

	polltest.Until(t, "window", func() bool { return len(sender.get()) == DefaultAckLimit })
	time.Sleep(20 * time.Millisecond)
	if n := len(sender.get()); n != DefaultAckLimit {
		t.Fatalf("sent %d batches without acks, want %d", n, DefaultAckLimit)
	}

	s.Ack(Control{Op: OpAck, Seq: 4, Window: DefaultAckLimit})
	polltest.Until(t, "more after ack", func() bool { return len(sender.get()) == 12 })

	// an ack stall lets the stream go on
	for i := 0; i < 10; i++ {
		clock.Advance(HeartbeatPeriod)
		s.Flush()
	}
	// a second ack for the same batch does not start the stall time again
	clock.Advance(AckStall / 2)
	s.Ack(Control{Op: OpAck, Seq: 4})
	clock.Advance(AckStall / 2)
	polltest.Until(t, "after stall", func() bool { return len(sender.get()) == 20 })
	clock.Advance(AckStall)
	polltest.Until(t, "after second stall", func() bool { return len(sender.get()) == 22 })

	// an ack for the last batch that was sent opens the full window
	s.Ack(Control{Op: OpAck, Seq: 22})
	for i := 0; i < DefaultAckLimit; i++ {
		clock.Advance(HeartbeatPeriod)
		s.Flush()
	}
	polltest.Until(t, "after the ack for the last batch", func() bool { return len(sender.get()) == 22+DefaultAckLimit })

	unknown := make(chan struct{})
	s.OnUnknown = func() { close(unknown) }
	s.Ack(Control{Op: OpAck, Unknown: true})
	<-unknown

	s.Close()
}

// TestStreamStallAfterIdle checks that the stall time starts at the first batch
// without an ack, and not at the last ack.
func TestStreamStallAfterIdle(t *testing.T) {
	clock := newFakeClock()
	sender := &fakeSender{}
	s := NewStream(StreamConfig{Head: "head", Host: "c1", Bridge: "br", Token: 7}, sender, clock)

	heartbeat := func() {
		clock.Advance(HeartbeatPeriod)
		s.Flush()
	}

	s.Ack(Control{Op: OpAck, Window: 1})
	heartbeat()
	polltest.Until(t, "first batch", func() bool { return len(sender.get()) == 1 })
	s.Ack(Control{Op: OpAck, Seq: 1})

	clock.Advance(AckStall)
	heartbeat()
	heartbeat()
	polltest.Until(t, "second batch", func() bool { return len(sender.get()) == 2 })
	time.Sleep(20 * time.Millisecond)
	if n := len(sender.get()); n != 2 {
		t.Errorf("sent %d batches before the ack stall, want 2", n)
	}

	clock.Advance(AckStall)
	polltest.Until(t, "third batch", func() bool { return len(sender.get()) == 3 })

	s.Ack(Control{Op: OpAck, Seq: 3})
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestStreamRetrySameSeq(t *testing.T) {
	old := sendRetryLimit
	sendRetryLimit = 300 * time.Millisecond
	t.Cleanup(func() { sendRetryLimit = old })

	clock := newFakeClock()
	sender := &fakeSender{fail: true}
	s := NewStream(StreamConfig{Head: "head", Host: "c1", Bridge: "br", Token: 7}, sender, clock)

	s.WriteRecord(0, rec(clock.Now(), make([]byte, 60)), pcapfile.RecordOptions{})
	clock.Advance(BatchAge)
	s.Flush()

	// fails until the retry limit: the batch is dropped and counted
	polltest.Until(t, "send drop", func() bool {
		_, _, drops := s.Counters()
		return drops == 1
	})

	sender.mu.Lock()
	sender.fail = false
	sender.mu.Unlock()

	clock.Advance(HeartbeatPeriod)
	s.Flush()
	polltest.Until(t, "next batch", func() bool { return len(sender.get()) == 1 })

	if b := sender.get()[0]; b.Seq != 2 || b.SendDrops != 1 {
		t.Errorf("batch after drop %+v", b)
	}

	s.Close()
}

// TestStreamUnknownEndsRetry checks that a stream does not try to send a batch
// again when the head does not know the capture.
func TestStreamUnknownEndsRetry(t *testing.T) {
	clock := newFakeClock()
	sender := &fakeSender{fail: true}
	s := NewStream(StreamConfig{Head: "head", Host: "c1", Bridge: "br", Token: 7}, sender, clock)

	s.WriteRecord(0, rec(clock.Now(), make([]byte, 60)), pcapfile.RecordOptions{})
	clock.Advance(BatchAge)
	s.Flush()
	polltest.Until(t, "first try", func() bool {
		sender.mu.Lock()
		defer sender.mu.Unlock()
		return sender.calls > 0
	})

	s.Ack(Control{Op: OpAck, Unknown: true})
	polltest.Within(t, "the end of the sender", func() { <-s.Done() })
	if _, _, drops := s.Counters(); drops != 1 {
		t.Errorf("send drops %v, want 1", drops)
	}
	s.Close()
}

// TestStreamCloseUnknown checks that Close returns an error when the head does
// not know the capture before the stream sent all its batches, and only then.
func TestStreamCloseUnknown(t *testing.T) {
	const want = "stream br did not send all its batches: head does not know the capture"

	unknown := Control{Op: OpAck, Unknown: true}

	for name, tc := range map[string]struct {
		fail     bool // the sender fails
		flush    bool // the stream sends a batch that is not final before run
		ackFinal bool // the ack arrives during the send of the final batch
		run      func(s *Stream, sending func()) error
		want     string
	}{
		"before the close": {false, false, false, func(s *Stream, _ func()) error {
			s.Ack(unknown)
			return s.Close()
		}, want},
		"after a batch": {false, true, false, func(s *Stream, _ func()) error {
			s.Ack(unknown)
			return s.Close()
		}, want},
		"during a send": {true, false, false, func(s *Stream, sending func()) error {
			res := make(chan error, 1)
			go func() { res <- s.Close() }()
			sending()
			s.Ack(unknown)
			return <-res
		}, want},
		"during the final send": {false, false, true, func(s *Stream, _ func()) error {
			return s.Close()
		}, ""},
		"after the final batch": {false, false, false, func(s *Stream, _ func()) error {
			err := s.Close()
			s.Ack(unknown)
			return err
		}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			clock := newFakeClock()
			sender := &fakeSender{fail: tc.fail}
			s := NewStream(StreamConfig{Head: "head", Host: "c1", Bridge: "br", Token: 7}, sender, clock)
			if tc.ackFinal {
				sender.onFinal = func() { s.Ack(unknown) }
			}
			if err := s.WriteRecord(0, rec(clock.Now(), make([]byte, 60)), pcapfile.RecordOptions{}); err != nil {
				t.Fatal(err)
			}

			sending := func() {
				polltest.Until(t, "a send", func() bool {
					sender.mu.Lock()
					defer sender.mu.Unlock()
					return sender.calls > 0
				})
			}
			if tc.flush {
				clock.Advance(BatchAge)
				s.Flush()
				sending()
			}

			err := tc.run(s, sending)
			for i, err := range []error{err, s.Close()} {
				if got := errString(err); got != tc.want {
					t.Errorf("Close() %d = %q, want %q", i+1, got, tc.want)
				}
			}
		})
	}
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// TestStreamSharedMAC checks that the packets of a MAC that two ports have
// use the stream interface (index 0).
func TestStreamSharedMAC(t *testing.T) {
	clock := newFakeClock()
	sender := &fakeSender{}
	s := NewStream(StreamConfig{Head: "head", Host: "c1", Bridge: "br", Token: 7, Format: FormatNg}, sender, clock)

	shared := net.HardwareAddr{2, 0, 0, 0, 0, 1}
	other := net.HardwareAddr{2, 0, 0, 0, 0, 2}
	s.SetPorts([]PortInfo{
		{Index: 1, Port: "mega_tap1", MAC: shared.String(), VLAN: 101},
		{Index: 2, Port: "mega_tap2", MAC: other.String(), VLAN: 101},
		{Index: 3, Port: "mega_tap3", MAC: shared.String(), VLAN: 102},
		{Index: 4, Port: "mega_tap4", MAC: "not-a-mac", VLAN: 102},
	})
	if f := s.Format(); f != pcapfile.FormatPcapng {
		t.Errorf("format %q, want %q", f, pcapfile.FormatPcapng)
	}

	s.WriteRecord(0, rec(clock.Now(), frame(shared, 1)), pcapfile.RecordOptions{})
	s.WriteRecord(0, rec(clock.Now(), frame(other, 2)), pcapfile.RecordOptions{})
	// the source MAC ends at byte 12 of a frame
	for _, n := range []int{12, 11} {
		s.WriteRecord(0, slices.Clip(rec(clock.Now(), frame(other, 0)[:n])), pcapfile.RecordOptions{})
	}
	clock.Advance(BatchAge)
	s.Flush()
	polltest.Until(t, "batch", func() bool { return len(sender.get()) == 1 })
	s.Close()

	b := sender.get()[0]
	recs, err := splitRecords(b.Data, b.Format, b.Packets, 0)
	if err != nil {
		t.Fatal(err)
	}

	var ports []uint32
	for _, r := range recs {
		ports = append(ports, r.port)
	}
	if want := []uint32{0, 2, 2, 0}; !slices.Equal(ports, want) {
		t.Errorf("ports %v, want %v", ports, want)
	}
}

// TestStreamResendsPortTable checks that the port table goes in the next
// batch when the batch that has it is dropped.
func TestStreamResendsPortTable(t *testing.T) {
	old := sendRetryLimit
	sendRetryLimit = 300 * time.Millisecond
	t.Cleanup(func() { sendRetryLimit = old })

	clock := newFakeClock()
	sender := &fakeSender{fail: true}
	s := NewStream(StreamConfig{Head: "head", Host: "c1", Bridge: "br", Token: 7, Format: FormatNg}, sender, clock)

	mac := net.HardwareAddr{2, 0, 0, 0, 0, 1}
	s.SetPorts([]PortInfo{{Index: 1, Port: "mega_tap1", MAC: mac.String()}})

	s.WriteRecord(0, rec(clock.Now(), frame(mac, 1)), pcapfile.RecordOptions{})
	clock.Advance(BatchAge)
	s.Flush()
	polltest.Until(t, "send drop", func() bool {
		_, _, drops := s.Counters()
		return drops == 1
	})

	sender.mu.Lock()
	sender.fail = false
	sender.mu.Unlock()

	s.WriteRecord(0, rec(clock.Now(), frame(mac, 2)), pcapfile.RecordOptions{})
	clock.Advance(BatchAge)
	s.Flush()
	polltest.Until(t, "next batch", func() bool { return len(sender.get()) == 1 })
	s.Close()

	if b := sender.get()[0]; len(b.PortTable) != 1 || b.PortTable[0].Port != "mega_tap1" {
		t.Errorf("port table after a drop %+v", b.PortTable)
	}
}

// TestStreamQueueDrops checks that the stream drops the records that come when
// the queue has more than QueueCap bytes, and counts them in the next record.
func TestStreamQueueDrops(t *testing.T) {
	const (
		perBatch = 4
		size     = BatchTarget / perBatch // of a record in a batch
		drops    = 3
	)

	clock := newFakeClock()
	sender := &fakeSender{}
	s := NewStream(StreamConfig{Head: "head", Host: "c1", Bridge: "br", Token: 7, Format: FormatNg}, sender, clock)

	// the first batch gets no ack, so the next batches stay in the queue
	s.Ack(Control{Op: OpAck, Window: 1})
	clock.Advance(HeartbeatPeriod)
	s.Flush()
	polltest.Until(t, "first batch", func() bool { return len(sender.get()) == 1 })

	big := rec(clock.Now(), make([]byte, size-pcapfile.RecordHeaderLen-ngRecordExtra))
	write := func(n int) {
		t.Helper()

		for range n {
			if err := s.WriteRecord(0, big, pcapfile.RecordOptions{}); err != nil {
				t.Fatal(err)
			}
		}
	}

	// a full queue takes one more record
	const accepted = QueueCap/size + 1
	write(accepted + drops)
	if captured, qdrops, _ := s.Counters(); captured != accepted+drops || qdrops != drops {
		t.Errorf("captured %v, queue drops %v; want %v and %v", captured, qdrops, accepted+drops, drops)
	}

	const full = QueueCap / BatchTarget
	s.Ack(Control{Op: OpAck, Seq: 1, Window: 2 * full})
	polltest.Until(t, "the queue", func() bool { return len(sender.get()) == 1+full })
	write(2)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	got := sender.get()
	for _, b := range got[1 : 1+full] {
		if b.Packets != perBatch {
			t.Fatalf("batch %d has %d records, want %d", b.Seq, b.Packets, perBatch)
		}
	}

	last := got[len(got)-1]
	recs, err := splitRecords(last.Data, last.Format, last.Packets, 0)
	if err != nil {
		t.Fatal(err)
	}
	var before []uint32
	for _, r := range recs {
		before = append(before, r.dropsB4)
	}
	if want := []uint32{0, drops, 0}; last.QueueDrops != drops || !slices.Equal(before, want) {
		t.Errorf("last batch: queue drops %v, drops before the records %v; want %v and %v", last.QueueDrops, before, drops, want)
	}
}

// TestMergerMaxSizePcapng checks that a pcapng merge stays within maxsize with
// all its blocks, and that it is full only when a record is missing.
func TestMergerMaxSizePcapng(t *testing.T) {
	now := newFakeClock().Now()

	var times []time.Time
	for i := 10; i > 0; i-- {
		times = append(times, now.Add(-time.Duration(i)*time.Second))
	}

	ports := &Batch{Host: "c1", Bridge: "br", Seq: 1, Through: now.UnixNano(), Format: FormatNg, Token: 7,
		PortTable: []PortInfo{{Index: 1, Port: "tap1", Addrs: []string{"10.0.0.1"}}, {Index: 2, Port: "tap2"}}}
	for i := range 8 {
		r := rec(now, frame(net.HardwareAddr{2, 0, 0, 0, 0, 1}, byte(i)))
		ports.Data = appendNgRecord(ports.Data, r, uint32(i%3), 0)
		ports.Packets++
	}

	for name, tc := range map[string]struct {
		batch *Batch
		names bool
		extra int64 // the largest maxsize above the size of the empty file
	}{
		"stream interface": {batch("c1", "br", 1, now, times...), false, 1600},
		"port interfaces":  {ports, true, 1600},
	} {
		t.Run(name, func(t *testing.T) {
			w, _ := newWriter(t, pcapfile.FormatPcapng)
			empty := w.Size()
			m := NewMerger(MergerConfig{Namespace: "exp", Token: 7, SnapLen: 1600, Names: tc.names}, w, newFakeClock())
			m.Add(tc.batch)
			if err := m.Finish(nil); err != nil {
				t.Fatal(err)
			}
			whole := m.Size() - empty
			if whole >= tc.extra {
				t.Fatalf("a file with each record needs %d bytes, want less than %d", whole, tc.extra)
			}

			for extra := int64(0); extra < tc.extra; extra++ {
				w, buf := newWriter(t, pcapfile.FormatPcapng)
				maxSize := w.Size() + extra
				cfg := MergerConfig{Namespace: "exp", Token: 7, SnapLen: 1600, MaxSize: maxSize, Names: tc.names}
				m := NewMerger(cfg, w, newFakeClock())

				m.Add(tc.batch)
				m.Add(&Batch{Host: "c1", Final: true, Token: 7})
				if err := m.Finish([]string{"c1"}); err != nil {
					t.Fatal(err)
				}

				if size := int64(buf.Len()); size > maxSize || m.Size() != size {
					t.Fatalf("file size = %d with maxsize %d, and Size() = %d", size, maxSize, m.Size())
				}
				packets, err := readPackets(buf.Bytes())
				if err != nil {
					t.Fatalf("read the file with maxsize %d: %v", maxSize, err)
				}
				missing := len(packets) < int(tc.batch.Packets)
				if m.Full() != missing {
					t.Fatalf("maxsize %d: Full() = %v with %d of %d records", maxSize, m.Full(), len(packets), tc.batch.Packets)
				}
				if missing != (extra < whole) {
					t.Fatalf("%d of %d records with %d of %d bytes", len(packets), tc.batch.Packets, extra, whole)
				}
			}
		})
	}
}

// TestStreamCloseDrainTimeout checks that Close reports a queue that it could
// not send, also to a second caller.
func TestStreamCloseDrainTimeout(t *testing.T) {
	oldRetry, oldDrain := sendRetryLimit, drainLimit
	sendRetryLimit, drainLimit = 300*time.Millisecond, 50*time.Millisecond
	t.Cleanup(func() { sendRetryLimit, drainLimit = oldRetry, oldDrain })

	clock := newFakeClock()
	s := NewStream(StreamConfig{Head: "head", Host: "c1", Bridge: "br", Token: 7}, &fakeSender{fail: true}, clock)

	s.WriteRecord(0, rec(clock.Now(), make([]byte, 60)), pcapfile.RecordOptions{})

	err := s.Close()
	if err == nil {
		t.Fatal("Close() = nil with a queue that the sender cannot send")
	}
	if err2 := s.Close(); err2 != err {
		t.Errorf("second Close() = %v, want %v", err2, err)
	}
	if seq := s.FinalSeq(); seq != 1 {
		t.Errorf("FinalSeq() = %v, want 1", seq)
	}

	<-s.Done()
}

// TestMergerWaitsForStreamFinal checks that the head waits for the batches up
// to the final batch of each stream that the host-level final batch gives, and
// marks a stream failed when they do not arrive.
func TestMergerWaitsForStreamFinal(t *testing.T) {
	clock := newFakeClock()
	m, _ := newTestMerger(t, clock, 0)

	now := clock.Now()
	m.Add(batch("c1", "br", 1, now, now.Add(-time.Second)))
	m.Add(&Batch{Host: "c1", Final: true, Token: 7, Finals: map[string]uint64{"br": 3}})

	if m.Done([]string{"c1"}) {
		t.Fatal("Done() before the final batch of the stream")
	}

	b := batch("c1", "br", 3, now)
	b.Final = true
	m.Add(b)

	if m.Done([]string{"c1"}) {
		t.Fatal("Done() with batch 2 missing")
	}

	if err := m.Finish([]string{"c1"}); err != nil {
		t.Fatal(err)
	}

	streams, _ := m.Status()
	if len(streams) != 1 || streams[0].State != StateFailed || streams[0].Error != "batch 2 did not arrive" {
		t.Errorf("streams %+v, want an error for batch 2", streams)
	}

	// with every batch, the merge is done
	m, _ = newTestMerger(t, clock, 0)
	m.Add(batch("c1", "br", 1, now))
	b = batch("c1", "br", 2, now)
	b.Final = true
	m.Add(b)
	m.Add(&Batch{Host: "c1", Final: true, Token: 7, Finals: map[string]uint64{"br": 2}})

	if !m.Done([]string{"c1"}) {
		t.Error("not Done() with every batch")
	}
}

// TestMergerFinishGaps checks that Finish writes the records of the batches
// that wait behind a gap, in order with the other streams, and that the error
// names only the batches that did not arrive. The error of the member stays.
func TestMergerFinishGaps(t *testing.T) {
	for name, tc := range map[string]struct {
		arrive   []uint64
		finalSeq uint64 // 0 when no host-level final batch arrives
		finalErr string // error in the final batch of the stream
		wantErr  string
	}{
		"no gap":              {[]uint64{1, 2, 3}, 3, "", ""},
		"first batch":         {[]uint64{2, 3}, 3, "", "batch 1 did not arrive"},
		"end":                 {[]uint64{1}, 3, "", "batches 2 to 3 did not arrive"},
		"two gaps":            {[]uint64{1, 3, 5}, 5, "", "batches 2, 4 did not arrive"},
		"gaps and end":        {[]uint64{1, 3, 6}, 8, "", "batches 2, 4 to 5, 7 to 8 did not arrive"},
		"no final batch":      {[]uint64{1, 3}, 0, "", "no final batch"},
		"after the last one":  {[]uint64{1, 5}, 3, "", "batches 2 to 3 did not arrive"},
		"not in order, 1 gap": {[]uint64{4, 3, 1}, 4, "", "batch 2 did not arrive"},
		"error after a gap":   {[]uint64{1, 3}, 3, "mirror failed", "mirror failed"},
	} {
		t.Run(name, func(t *testing.T) {
			clock := newFakeClock()
			m, buf := newTestMerger(t, clock, 0)

			// batch n of c1 has a record at n*10 ms, and the one of c2 is at 35 ms
			start := clock.Now()
			at := func(ms uint64) time.Time { return start.Add(time.Duration(ms) * time.Millisecond) }
			want := []int64{at(35).UnixNano()}
			m.Add(batch("c2", "br", 1, at(35), at(35)))
			for _, seq := range tc.arrive {
				b := batch("c1", "br", seq, at(seq*10), at(seq*10))
				if tc.finalErr != "" && seq == tc.finalSeq {
					b.Final, b.Err = true, tc.finalErr
				}
				m.Add(b)
				want = append(want, at(seq*10).UnixNano())
			}
			slices.Sort(want)
			if tc.finalSeq > 0 {
				m.Add(&Batch{Host: "c1", Final: true, Token: 7, Finals: map[string]uint64{"br": tc.finalSeq}})
			}

			if err := m.Finish([]string{"c1"}); err != nil {
				t.Fatal(err)
			}
			if got := readTimes(t, buf.Bytes()); !slices.Equal(got, want) {
				t.Errorf("record times %v, want %v", got, want)
			}
			streams, sum := m.Status()
			if streams[0].Error != tc.wantErr || (streams[0].State == StateFailed) != (tc.wantErr != "") {
				t.Errorf("c1 is %v with the error %q, want the error %q", streams[0].State, streams[0].Error, tc.wantErr)
			}
			if sum.Packets != uint64(len(want)) || sum.Late != 0 {
				t.Errorf("status %+v, want %d packets and none late", sum, len(want))
			}
		})
	}
}

// TestMergerSkewThrough checks that the through time of a host with a clock
// ahead of the head is on the head clock: the head does not write the records
// of the other hosts before the records of that host.
func TestMergerSkewThrough(t *testing.T) {
	clock := newFakeClock()
	m, buf := newTestMerger(t, clock, 0)

	const ahead = 3 * time.Second
	now := clock.Now()
	mac := net.HardwareAddr{2, 0, 0, 0, 0, 1}

	// c2 batch with records at head times, on its clock that is ahead
	c2 := func(seq uint64, through time.Time, times ...time.Time) *Batch {
		b := &Batch{Host: "c2", Bridge: "br", Seq: seq, Through: through.Add(ahead).UnixNano(), Format: FormatClassic,
			Token: 7, SkewNS: -int64(ahead)}
		for _, ts := range times {
			b.Data = append(b.Data, rec(ts.Add(ahead), frame(mac, 2))...)
			b.Packets++
		}
		return b
	}

	m.Add(batch("c1", "br", 1, now, now.Add(-100*time.Millisecond)))
	m.Add(c2(1, now.Add(-500*time.Millisecond)))
	m.Tick()

	m.Add(c2(2, now.Add(-200*time.Millisecond), now.Add(-300*time.Millisecond)))
	m.Tick()

	m.Add(&Batch{Host: "c1", Final: true, Token: 7})
	m.Add(&Batch{Host: "c2", Final: true, Token: 7})
	if err := m.Finish([]string{"c1", "c2"}); err != nil {
		t.Fatal(err)
	}

	if _, sum := m.Status(); sum.Late != 0 {
		t.Errorf("%d late records, want 0", sum.Late)
	}

	want := []int64{now.Add(-300 * time.Millisecond).Add(ahead).UnixNano(), now.Add(-100 * time.Millisecond).UnixNano()}
	if got := readTimes(t, buf.Bytes()); !slices.Equal(got, want) {
		t.Errorf("record times %v, want %v (c2, then c1)", got, want)
	}
}

// TestMergerSkewSmaller checks that a smaller skew estimate does not put the
// records of a stream out of order, also when two records have the same time.
func TestMergerSkewSmaller(t *testing.T) {
	clock := newFakeClock()
	m, buf := newTestMerger(t, clock, 0)

	now := clock.Now()
	low := now.Add(-5 * time.Second)

	b1 := batch("c1", "br", 1, low, now.Add(-500*time.Millisecond))
	b2 := batch("c1", "br", 2, low, now.Add(-500*time.Millisecond), now.Add(-400*time.Millisecond))
	b2.SkewNS = -int64(200 * time.Millisecond)
	m.Add(b1)
	m.Add(b2)

	m.Add(&Batch{Host: "c1", Final: true, Token: 7})
	if err := m.Finish([]string{"c1"}); err != nil {
		t.Fatal(err)
	}

	want := []int64{now.Add(-500 * time.Millisecond).UnixNano(), now.Add(-500 * time.Millisecond).UnixNano(),
		now.Add(-400 * time.Millisecond).UnixNano()}
	if got := readTimes(t, buf.Bytes()); !slices.Equal(got, want) {
		t.Errorf("record times %v, want %v", got, want)
	}
	// the payload of a record is the number of its batch
	if got := readPayloads(t, buf.Bytes()); !slices.Equal(got, []byte{1, 2, 2}) {
		t.Errorf("records of the batches %v, want [1 2 2]", got)
	}
}

// TestStreamAckSkew checks the estimate of the clock offset of the head that
// the stream makes from the acks and puts in its batches.
func TestStreamAckSkew(t *testing.T) {
	clock := newFakeClock()
	sender := &fakeSender{}
	s := NewStream(StreamConfig{Head: "head", Host: "c1", Bridge: "br", Token: 7}, sender, clock)
	defer s.Close()

	// heartbeat returns the next batch of the idle stream
	heartbeat := func() Batch {
		t.Helper()

		n := len(sender.get())
		clock.Advance(HeartbeatPeriod)
		s.Flush()
		polltest.Until(t, "a heartbeat", func() bool { return len(sender.get()) == n+1 })
		return sender.get()[n]
	}

	for _, tc := range []struct {
		name        string
		wait        time.Duration // before the round trip
		offset      time.Duration // head clock minus member clock
		there, back time.Duration
		step        time.Duration // of the head clock between HeadRecv and HeadSend
		want        time.Duration
	}{
		{"first ack", 0, 3 * time.Second, 10 * time.Millisecond, 10 * time.Millisecond, 0, 3 * time.Second},
		{"longer round trip", 0, 3 * time.Second, 90 * time.Millisecond, 10 * time.Millisecond, 0, 3 * time.Second},
		{"the same round trip", 0, 3500 * time.Millisecond, 10 * time.Millisecond, 10 * time.Millisecond, 0, 3500 * time.Millisecond},
		// two heartbeats and the round trip are part of the 30 s
		{"longer round trip at 30 s", 30*time.Second - 2*HeartbeatPeriod - 100*time.Millisecond, 4 * time.Second,
			50 * time.Millisecond, 50 * time.Millisecond, 0, 3500 * time.Millisecond},
		{"longer round trip after 30 s", 31 * time.Second, 4 * time.Second, 50 * time.Millisecond, 50 * time.Millisecond, 0, 4 * time.Second},
		{"negative round trip", 0, 5 * time.Second, 5 * time.Millisecond, 5 * time.Millisecond, time.Second, 4 * time.Second},
		{"shorter round trip with time at the head", 0, 4500 * time.Millisecond, 5 * time.Millisecond, 95 * time.Millisecond,
			90 * time.Millisecond, 4500 * time.Millisecond},
		{"zero round trip", 0, 6 * time.Second, 0, 0, 0, 6 * time.Second},
	} {
		clock.Advance(tc.wait)
		b := heartbeat()
		recv := b.SentAt + int64(tc.offset+tc.there)
		clock.Advance(tc.there + tc.back)
		s.Ack(Control{Op: OpAck, Seq: b.Seq, HeadRecv: recv, HeadSend: recv + int64(tc.step)})

		b = heartbeat()
		if got := time.Duration(b.SkewNS); got != tc.want {
			t.Errorf("%s: skew %v, want %v", tc.name, got, tc.want)
		}
		s.Ack(Control{Op: OpAck, Seq: b.Seq})
	}

	// a second ack for a batch gives no estimate
	b := heartbeat()
	s.Ack(Control{Op: OpAck, Seq: b.Seq})
	s.Ack(Control{Op: OpAck, Seq: b.Seq, HeadRecv: b.SentAt + int64(9*time.Second), HeadSend: b.SentAt + int64(9*time.Second)})
	if got := time.Duration(heartbeat().SkewNS); got != 6*time.Second {
		t.Errorf("skew %v after a second ack, want %v", got, 6*time.Second)
	}
}

// TestMergerForgetAndAddHost checks that a host that ns del-hosts removes
// does not show or stall the capture, and that a new member of the host
// starts its streams again from Seq 1 while the merger drops the batches of
// the old member.
func TestMergerForgetAndAddHost(t *testing.T) {
	clock := newFakeClock()
	m, buf := newTestMerger(t, clock, 0)

	now := clock.Now()
	m.Add(batch("c1", "br", 1, now, now.Add(-3*time.Second)))
	m.Add(batch("c1", "br", 2, now, now.Add(-2900*time.Millisecond)))
	m.Add(batch("c2", "br", 1, now, now.Add(-2800*time.Millisecond)))

	// c2 is gone; c1 still sends
	clock.Advance(StallTimeout)
	now = clock.Now()
	m.Add(batch("c1", "br", 3, now))

	states := func() map[string]string {
		res := map[string]string{}
		streams, _ := m.Status()
		for _, s := range streams {
			res[s.Host] = s.State
		}
		return res
	}

	if got := states(); got["c2"] != StateStalled {
		t.Fatalf("states %v, want c2 stalled", got)
	}

	m.ForgetHost("c2")
	if got := states(); len(got) != 1 || got["c1"] != StateRunning {
		t.Errorf("states %v after c2 is removed, want only c1 running", got)
	}

	// c1 is removed and added again with a new member
	m.ForgetHost("c1")
	if _, ok := m.Add(batch("c1", "br", 4, now)); ok {
		t.Error("batch of a removed host accepted")
	}

	m.AddHost("c1", 1)

	if _, ok := m.Add(batch("c1", "br", 5, now, now.Add(-time.Second))); ok {
		t.Error("late batch of the old member accepted")
	}
	if _, ok := m.Add(&Batch{Host: "c1", Final: true, Token: 7}); ok {
		t.Error("late final batch of the old member accepted")
	}

	for name, tc := range map[string]struct {
		b    Batch
		want bool
	}{
		"removed host": {Batch{Host: "c2", Token: 7}, true},
		"old member":   {Batch{Host: "c1", Token: 7}, true},
		"wrong token":  {Batch{Host: "c2", Token: 8}, false},
		"new member":   {Batch{Host: "c1", Token: 7, Gen: 1}, false},
	} {
		if got := m.Stale(&tc.b); got != tc.want {
			t.Errorf("Stale() of a batch from the %s = %v, want %v", name, got, tc.want)
		}
	}

	b := batch("c1", "br", 1, now, now.Add(-500*time.Millisecond))
	b.Gen = 1
	if seq, ok := m.Add(b); !ok || seq != 1 {
		t.Errorf("first batch of the new member: ack %v %v, want 1", seq, ok)
	}

	if got := states(); len(got) != 1 || got["c1"] != StateRunning {
		t.Errorf("states %v, want c1 running", got)
	}
	if m.Done([]string{"c1"}) {
		t.Error("Done() before the final batch of the new member")
	}

	m.Add(&Batch{Host: "c1", Final: true, Token: 7, Gen: 1})
	if !m.Done([]string{"c1"}) {
		t.Error("not Done() after the final batch of the new member")
	}
	if err := m.Finish([]string{"c1"}); err != nil {
		t.Fatal(err)
	}
	if got := states(); len(got) != 1 || got["c1"] != StateStopped {
		t.Errorf("states %v after Finish, want only c1 stopped", got)
	}

	if got := readTimes(t, buf.Bytes()); len(got) != 4 {
		t.Errorf("file has %d records, want 4", len(got))
	}
	if _, sum := m.Status(); sum.Packets != 4 {
		t.Errorf("total packets %v, want 4", sum.Packets)
	}
}

// TestMergerPcapngNoVMIface checks that a port of a VM without a known
// interface gets the port description.
func TestMergerPcapngNoVMIface(t *testing.T) {
	clock := newFakeClock()

	var buf bytes.Buffer
	w, err := pcapfile.NewNg(&buf, pcapfile.Section{UserAppl: "minimega test"})
	if err != nil {
		t.Fatal(err)
	}

	m := NewMerger(MergerConfig{Namespace: "exp", Token: 7, SnapLen: 1600}, w, clock)

	mac := net.HardwareAddr{2, 0, 0, 0, 0, 1}
	now := clock.Now().Add(-time.Second)

	b := &Batch{Host: "c1", Bridge: "br", Seq: 1, Through: now.UnixNano(), Format: FormatNg, Token: 7, Packets: 1,
		PortTable: []PortInfo{{Index: 1, Port: "mega_tap3", MAC: mac.String(), VLAN: 101, VM: "web01", VMIface: -1}}}
	b.Data = appendNgRecord(b.Data, rec(now, frame(mac, 1)), 1, 0)
	m.Add(b)
	m.Add(&Batch{Host: "c1", Final: true, Token: 7})

	if err := m.Finish([]string{"c1"}); err != nil {
		t.Fatal(err)
	}

	r, err := pcapgo.NewNgReader(bytes.NewReader(buf.Bytes()), pcapgo.DefaultNgReaderOptions)
	if err != nil {
		t.Fatal(err)
	}
	_, ci, err := r.ReadPacketData()
	if err != nil {
		t.Fatal(err)
	}

	i, _ := r.Interface(ci.InterfaceIndex)
	if want := "c1 port mega_tap3, VLAN 101"; i.Description != want {
		t.Errorf("interface description %q, want %q", i.Description, want)
	}
}

// TestMergerAddHostPorts checks that the new member of a host that ns
// add-hosts added again gets new port interfaces, because its port indexes
// start again from 1, and that the records of the old member keep theirs.
func TestMergerAddHostPorts(t *testing.T) {
	clock := newFakeClock()

	var buf bytes.Buffer
	w, err := pcapfile.NewNg(&buf, pcapfile.Section{UserAppl: "minimega test"})
	if err != nil {
		t.Fatal(err)
	}

	m := NewMerger(MergerConfig{Namespace: "exp", Token: 7, SnapLen: 1600}, w, clock)

	now := clock.Now().Add(-time.Second)
	portBatch := func(gen uint64, p PortInfo, ts time.Time) *Batch {
		b := &Batch{Host: "c1", Bridge: "br", Gen: gen, Seq: 1, Through: ts.UnixNano(), Format: FormatNg, Token: 7,
			Packets: 1, PortTable: []PortInfo{p}}
		b.Data = appendNgRecord(nil, rec(ts, frame(net.HardwareAddr{2, 0, 0, 0, 0, byte(gen)}, 1)), 1, 0)
		return b
	}

	m.Add(portBatch(0, PortInfo{Index: 1, Port: "mega_tap3", VLAN: 101, VM: "web01", VMIface: 0}, now))
	m.ForgetHost("c1")
	m.AddHost("c1", 1)
	m.Add(portBatch(1, PortInfo{Index: 1, Port: "mega_tap7", VLAN: 102, VM: "db01", VMIface: 1}, now.Add(time.Millisecond)))
	m.Add(&Batch{Host: "c1", Final: true, Token: 7, Gen: 1})

	if err := m.Finish([]string{"c1"}); err != nil {
		t.Fatal(err)
	}

	r, err := pcapgo.NewNgReader(bytes.NewReader(buf.Bytes()), pcapgo.DefaultNgReaderOptions)
	if err != nil {
		t.Fatal(err)
	}

	var got []string
	for {
		_, ci, err := r.ReadPacketData()
		if errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		i, _ := r.Interface(ci.InterfaceIndex)
		got = append(got, i.Name+": "+i.Description)
	}

	want := []string{"c1/br/mega_tap3: web01 interface 0, VLAN 101", "c1/br/mega_tap7: db01 interface 1, VLAN 102"}
	if !slices.Equal(got, want) {
		t.Errorf("record interfaces %q, want %q", got, want)
	}
}

// TestMergerAddHostCounters checks that the counters of the old member of a
// host that ns add-hosts added again stay in the drops, and that the lost
// count compares the frames that all members read with all records.
func TestMergerAddHostCounters(t *testing.T) {
	clock := newFakeClock()
	m, _ := newTestMerger(t, clock, 0)

	now := clock.Now()
	times := func(n int) []time.Time {
		var res []time.Time
		for i := 0; i < n; i++ {
			res = append(res, now.Add(-3*time.Second+time.Duration(i)*time.Millisecond))
		}
		return res
	}

	b := batch("c1", "br", 1, now, times(100)...)
	b.Captured = 102
	b.KernelDrops, b.IfDrops, b.PathDrops, b.QueueDrops, b.SendDrops = 3, 1, 2, 1, 1
	m.Add(b)

	m.ForgetHost("c1")
	m.AddHost("c1", 1)

	b = batch("c1", "br", 1, now, times(5)...)
	b.Gen, b.Captured, b.KernelDrops = 1, 10, 4
	m.Add(b)
	m.Add(&Batch{Host: "c1", Final: true, Token: 7, Gen: 1})
	m.Tick()

	streams, sum := m.Status()
	if len(streams) != 1 {
		t.Fatalf("streams %+v, want one", streams)
	}

	want := StreamStatus{Packets: 105, KDrops: 8, PDrops: 2, QDrops: 2, Lost: 5}
	for _, st := range []StreamStatus{streams[0], sum} {
		got := StreamStatus{Packets: st.Packets, KDrops: st.KDrops, PDrops: st.PDrops, QDrops: st.QDrops, Lost: st.Lost}
		if got != want {
			t.Errorf("counters %+v, want %+v", got, want)
		}
	}
}

// TestStreamAckNotSent checks that an ack for a batch that the stream did not
// send does not stop the stream. Bug: the count of the batches in flight
// wrapped, and the stream sent nothing until the ack stall ended.
func TestStreamAckNotSent(t *testing.T) {
	old := drainLimit
	drainLimit = 50 * time.Millisecond
	t.Cleanup(func() { drainLimit = old })

	clock := newFakeClock()
	sender := &fakeSender{}
	s := NewStream(StreamConfig{Head: "head", Host: "c1", Bridge: "br", Token: 7}, sender, clock)
	defer s.Close()

	s.Ack(Control{Op: OpAck, Seq: 100})
	clock.Advance(HeartbeatPeriod)
	s.Flush()
	polltest.Until(t, "a batch after the ack", func() bool { return len(sender.get()) == 1 })
}

// TestMergerAddHostLostStream checks that the status shows the stream of a host
// that was added again when no batch of the stream arrives from its new member.
// Bug: the stream did not show, so the capture looked complete.
func TestMergerAddHostLostStream(t *testing.T) {
	clock := newFakeClock()
	m, _ := newTestMerger(t, clock, 0)

	now := clock.Now()
	m.Add(batch("c1", "br", 1, now, now.Add(-time.Second)))
	m.ForgetHost("c1")
	m.AddHost("c1", 1)
	m.Add(&Batch{Host: "c1", Final: true, Token: 7, Gen: 1, Finals: map[string]uint64{"br": 2}})
	if err := m.Finish([]string{"c1"}); err != nil {
		t.Fatal(err)
	}

	streams, _ := m.Status()
	if len(streams) != 1 || streams[0].Host != "c1" || streams[0].Bridge != "br" ||
		streams[0].State != StateFailed || !strings.Contains(streams[0].Error, "batches 1 to 2 did not arrive") {
		t.Errorf("streams %+v, want c1/br failed with an error for batches 1 to 2", streams)
	}
}

func TestStreamDiscard(t *testing.T) {
	sender := &fakeSender{}
	s := NewStream(StreamConfig{Head: "head", Host: "c1", Bridge: "br", Token: 7}, sender, newFakeClock())

	polltest.Within(t, "Discard", func() {
		s.Discard()
		s.Discard()
	})

	if err := s.Close(); err != nil {
		t.Errorf("Close() after Discard() = %v, want nil", err)
	}
	if err := s.WriteRecord(0, rec(time.Unix(1, 0), make([]byte, 60)), pcapfile.RecordOptions{}); !errors.Is(err, pcapfile.ErrClosed) {
		t.Errorf("WriteRecord() after Discard() = %v, want %v", err, pcapfile.ErrClosed)
	}
	if got := sender.get(); len(got) != 0 {
		t.Errorf("sent %+v, want no batch", got)
	}
}

func TestStreamBadRecord(t *testing.T) {
	clock := newFakeClock()
	sender := &fakeSender{}
	s := NewStream(StreamConfig{Head: "head", Host: "c1", Bridge: "br", Token: 7}, sender, clock)

	good := rec(clock.Now(), make([]byte, 60))
	badTime := slices.Clone(good)
	binary.LittleEndian.PutUint32(badTime[4:], 1e9)

	for name, bad := range map[string][]byte{"short": good[:10], "nsec": badTime} {
		if err := s.WriteRecord(0, bad, pcapfile.RecordOptions{}); !errors.Is(err, pcapfile.ErrBadRecord) {
			t.Errorf("%s: WriteRecord() = %v, want %v", name, err, pcapfile.ErrBadRecord)
		}
	}
	if err := s.WriteRecord(0, good, pcapfile.RecordOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	if got := sender.get(); len(got) != 1 || got[0].Captured != 1 || !bytes.Equal(got[0].Data, good) {
		t.Errorf("batches %+v, want one with the good record", got)
	}
}

func TestStreamDrops(t *testing.T) {
	clock := newFakeClock()
	sender := &fakeSender{}
	s := NewStream(StreamConfig{Head: "head", Host: "c1", Bridge: "br", Token: 7}, sender, clock)

	s.SetDrops(5, 3, 2)
	if err := s.WriteRecord(0, rec(clock.Now(), make([]byte, 60)), pcapfile.RecordOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	b := sender.get()[0]
	if b.KernelDrops != 5 || b.IfDrops != 3 || b.PathDrops != 2 {
		t.Errorf("drops of the batch: kernel %v, interface %v, path %v; want 5, 3, 2", b.KernelDrops, b.IfDrops, b.PathDrops)
	}

	m, _ := newTestMerger(t, clock, 0)
	m.Add(&b)
	if _, sum := m.Status(); sum.KDrops != 8 || sum.PDrops != 2 {
		t.Errorf("status %+v, want KDrops 8 and PDrops 2", sum)
	}
}

// TestStreamFinalStats checks that the kernel drops after the last SetDrops
// are in the final batch, the status and the file, also when an older count
// arrives after the final counters.
func TestStreamFinalStats(t *testing.T) {
	clock := newFakeClock()
	sender := &fakeSender{}
	s := NewStream(StreamConfig{Head: "head", Host: "c1", Bridge: "br", Token: 7}, sender, clock)

	s.SetDrops(5, 0, 0)
	if err := s.WriteRecord(0, rec(clock.Now(), make([]byte, 60)), pcapfile.RecordOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := s.WriteStats(0, pcapfile.Stats{Received: 10, IfDrop: 9, Delivered: 1}, ""); err != nil {
		t.Fatal(err)
	}
	s.SetDrops(6, 0, 0)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	got := sender.get()
	if len(got) != 1 || !got[0].Final || got[0].KernelDrops != 9 {
		t.Fatalf("batches %+v, want a final batch with 9 kernel drops", got)
	}

	ng, _ := newWriter(t, pcapfile.FormatPcapng)
	w := &statsWriter{Writer: ng}
	m := NewMerger(MergerConfig{Namespace: "exp", Token: 7, SnapLen: 1600}, w, clock)
	m.Add(&got[0])
	if err := m.Finish(nil); err != nil {
		t.Fatal(err)
	}
	if _, sum := m.Status(); sum.KDrops != 9 {
		t.Errorf("status %+v, want KDrops 9", sum)
	}
	if len(w.stats) != 1 || w.stats[0].IfDrop != 9 {
		t.Errorf("statistics of the file %+v, want IfDrop 9", w.stats)
	}
}

// TestDefaultClock checks that a stream and a merger with no clock use the
// system clock.
func TestDefaultClock(t *testing.T) {
	before := time.Now()

	sender := &fakeSender{}
	s := NewStream(StreamConfig{Head: "head", Host: "c1", Bridge: "br", Token: 7}, sender, nil)
	if err := s.WriteRecord(0, rec(before, make([]byte, 60)), pcapfile.RecordOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	b := sender.get()[0]
	if after := time.Now(); b.SentAt < before.UnixNano() || b.SentAt > after.UnixNano() {
		t.Errorf("sent at %v, want a time from %v to %v", time.Unix(0, b.SentAt), before, after)
	}

	m, buf := newTestMerger(t, nil, 0)
	m.Add(&b)
	if err := m.Finish(nil); err != nil {
		t.Fatal(err)
	}
	if got := readTimes(t, buf.Bytes()); !slices.Equal(got, []int64{before.UnixNano()}) {
		t.Errorf("record times %v, want %v", got, before.UnixNano())
	}
}

// failWriter is a writer whose methods return an error when it is set.
// AddInterface returns its error one time, so that only the port fails.
type failWriter struct {
	pcapfile.Writer
	record, iface, flush error
	records              int // calls to WriteRecord
}

func (w *failWriter) WriteRecord(iface uint32, rec []byte, opt pcapfile.RecordOptions) error {
	w.records++
	if w.record != nil {
		return w.record
	}
	return w.Writer.WriteRecord(iface, rec, opt)
}

func (w *failWriter) AddInterface(i pcapfile.Interface) (uint32, error) {
	if err := w.iface; err != nil {
		w.iface = nil
		return 0, err
	}
	return w.Writer.AddInterface(i)
}

func (w *failWriter) Flush() error {
	if w.flush != nil {
		return w.flush
	}
	return w.Writer.Flush()
}

func TestMergerWriteErrors(t *testing.T) {
	errDisk := errors.New("disk full")

	for name, tc := range map[string]struct {
		w           failWriter
		wantPackets uint64
	}{
		"WriteRecord":  {failWriter{record: errDisk}, 0},
		"AddInterface": {failWriter{iface: errDisk}, 0},
		"Flush":        {failWriter{flush: errDisk}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			clock := newFakeClock()
			w := &tc.w
			w.Writer, _ = newWriter(t, pcapfile.FormatPcapng)
			m := NewMerger(MergerConfig{Namespace: "exp", Token: 7, SnapLen: 1600}, w, clock)

			// add adds a batch with one record of port 1 and writes it
			add := func(seq uint64) {
				m.Add(&Batch{Host: "c1", Bridge: "br", Seq: seq, Token: 7, Format: FormatNg, Packets: 1,
					PortTable: []PortInfo{{Index: 1, Port: "tap1"}},
					Data:      appendNgRecord(nil, rec(clock.Now(), make([]byte, 60)), 1, 0)})
				clock.Advance(2 * DefaultWindow)
				m.Tick()
			}

			add(1)
			if err := m.Err(); err != errDisk {
				t.Fatalf("Err() = %v, want %v", err, errDisk)
			}

			// the writer works again, but the merger must not use it
			records := w.records
			w.record, w.flush = nil, nil
			add(2)
			if w.records != records {
				t.Error("the merger wrote a record after an error")
			}

			if err := m.Finish([]string{"c1"}); err != errDisk {
				t.Errorf("Finish() = %v, want %v", err, errDisk)
			}
			if _, sum := m.Status(); sum.Packets != tc.wantPackets {
				t.Errorf("packets %v, want %v", sum.Packets, tc.wantPackets)
			}
		})
	}
}

func TestMergerHostErrors(t *testing.T) {
	clock := newFakeClock()
	m, _ := newTestMerger(t, clock, 0)

	m.Add(&Batch{Host: "c2", Final: true, Token: 7, Err: "no bridge"})
	m.Add(batch("c1", "br", 1, clock.Now(), clock.Now()))
	m.Add(batch("c1", "a", 1, clock.Now(), clock.Now()))
	m.Add(&Batch{Host: "c1", Final: true, Token: 7, Err: "mirror failed"})
	if err := m.Finish([]string{"c1", "c2", "c3"}); err != nil {
		t.Fatal(err)
	}

	var got []string
	streams, _ := m.Status()
	for _, s := range streams {
		got = append(got, s.Host+"/"+s.Bridge+" "+s.State+": "+s.Error)
	}
	want := []string{"c1/a failed: mirror failed", "c1/br failed: mirror failed", "c2/ failed: no bridge", "c3/ failed: no final batch"}
	if !slices.Equal(got, want) {
		t.Errorf("streams %q, want %q", got, want)
	}
}

// TestMergerStatusCountsHeap checks that the records that wait in the merge
// buffer are not lost.
func TestMergerStatusCountsHeap(t *testing.T) {
	for captured, wantLost := range map[uint64]uint64{2: 0, 3: 1} {
		clock := newFakeClock()
		m, _ := newTestMerger(t, clock, 0)

		b := batch("c1", "br", 1, clock.Now(), clock.Now(), clock.Now())
		b.Captured, b.Final = captured, true
		m.Add(b)

		if _, sum := m.Status(); sum.Lost != wantLost || sum.Packets != 0 {
			t.Errorf("captured %d: lost %d and packets %d, want %d and 0", captured, sum.Lost, sum.Packets, wantLost)
		}
	}
}

// TestMergerPeriodicStats checks that Tick writes the statistics and the names
// of a running capture.
func TestMergerPeriodicStats(t *testing.T) {
	clock := newFakeClock()
	w, buf := newWriter(t, pcapfile.FormatPcapng)
	m := NewMerger(MergerConfig{Namespace: "exp", Token: 7, SnapLen: 1600, Names: true}, w, clock)

	b := batch("c1", "br", 1, clock.Now(), clock.Now())
	b.Captured, b.KernelDrops = 5, 3
	b.PortTable = []PortInfo{{Index: 1, Port: "mega_tap9", Addrs: []string{"10.0.0.9"}}}
	m.Add(b)
	clock.Advance(StatsInterval)
	m.Tick()

	r, err := pcapgo.NewNgReader(bytes.NewReader(buf.Bytes()), pcapgo.DefaultNgReaderOptions)
	if err != nil {
		t.Fatal(err)
	}
	for err == nil {
		_, _, err = r.ReadPacketData()
	}
	if !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}

	i, err := r.Interface(0)
	if err != nil {
		t.Fatal(err)
	}
	if st := i.Statistics; st.PacketsReceived != 5 || st.PacketsDropped != 3 {
		t.Errorf("statistics %+v, want 5 received and 3 dropped", st)
	}
	// a name in a name resolution block ends with a zero byte
	if !bytes.Contains(buf.Bytes(), []byte("mega_tap9\x00")) {
		t.Error("the file has no name for mega_tap9")
	}
}

// statsWriter records the statistics that the merger writes.
type statsWriter struct {
	pcapfile.Writer
	stats []pcapfile.Stats
}

func (w *statsWriter) WriteStats(iface uint32, st pcapfile.Stats, comment string) error {
	w.stats = append(w.stats, st)
	return w.Writer.WriteStats(iface, st, comment)
}

// TestMergerFinalStats checks the statistics that Finish writes for a stream
// with each kind of drop and with 3 records that did not arrive.
func TestMergerFinalStats(t *testing.T) {
	clock := newFakeClock()
	ng, _ := newWriter(t, pcapfile.FormatPcapng)
	w := &statsWriter{Writer: ng}
	m := NewMerger(MergerConfig{Namespace: "exp", Token: 7, SnapLen: 1600}, w, clock)

	start := clock.Now()
	b := batch("c1", "br", 1, start, start, start)
	b.Captured, b.Final = 10, true
	b.KernelDrops, b.IfDrops, b.PathDrops, b.QueueDrops, b.SendDrops = 3, 1, 2, 4, 1
	m.Add(b)
	clock.Advance(time.Second)
	if err := m.Finish(nil); err != nil {
		t.Fatal(err)
	}

	want := pcapfile.Stats{Start: start, End: clock.Now(), Received: 10, IfDrop: 3 + 1 + 2, OSDrop: 4 + 1 + 3, Delivered: 2}
	if !slices.Equal(w.stats, []pcapfile.Stats{want}) {
		t.Errorf("statistics %+v, want %+v", w.stats, want)
	}
}

func TestMergerMalformedBatch(t *testing.T) {
	clock := newFakeClock()
	m, buf := newTestMerger(t, clock, 0)

	bad := batch("c1", "br", 1, clock.Now(), clock.Now())
	bad.Data = bad.Data[:20]
	good := batch("c1", "br", 2, clock.Now(), clock.Now())

	for i, b := range []*Batch{bad, good} {
		if seq, ok := m.Add(b); !ok || seq != uint64(i+1) {
			t.Errorf("Add() of batch %d = %v, %v; want %d, true", i+1, seq, ok, i+1)
		}
	}
	if err := m.Finish(nil); err != nil {
		t.Fatal(err)
	}

	if err := m.Err(); err != nil {
		t.Errorf("Err() = %v, want nil", err)
	}
	if got := m.streams["c1/br"].lostBatches; got != 1 {
		t.Errorf("lost batches %v, want 1", got)
	}
	if got := readTimes(t, buf.Bytes()); !slices.Equal(got, []int64{clock.Now().UnixNano()}) {
		t.Errorf("record times %v, want the record of the good batch", got)
	}
}

// logBuffer collects log lines.
type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) lines() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.DeleteFunc(strings.Split(l.b.String(), "\n"), func(s string) bool { return s == "" })
}

// TestMergerLogsLostBatches checks that Finish logs one line for each stream
// with malformed or skipped batches, and that many bad batches log no more.
func TestMergerLogsLostBatches(t *testing.T) {
	logs := &logBuffer{}
	log.AddLogger(t.Name(), logs, log.DEBUG, false)
	t.Cleanup(func() { log.DelLogger(t.Name()) })

	clock := newFakeClock()
	w, _ := newWriter(t, pcapfile.FormatPcap)
	m := NewMerger(MergerConfig{Namespace: "exp", ID: 3, Token: 7, SnapLen: 1600}, w, clock)

	now := clock.Now()
	const bad = 1000
	for seq := uint64(1); seq <= bad; seq++ {
		b := batch("c1", "br", seq, now, now)
		b.Data = b.Data[:20]
		m.Add(b)
	}
	m.Add(batch("c1", "br", bad+3, now, now))
	clock.Advance(DefaultWindow)
	m.Tick()
	m.Add(batch("c2", "br", 1, now, now))
	m.Add(batch("c2", "br", 3, now, now))
	m.Add(batch("c3", "br", 1, now, now))
	if got := logs.lines(); len(got) != 0 {
		t.Errorf("%d log lines before Finish, want none: %q", len(got), got[0])
	}

	if err := m.Finish(nil); err != nil {
		t.Fatal(err)
	}

	got := logs.lines()
	want := []string{
		"namespace capture 3 of exp: malformed or skipped batches of c1/br: 1002",
		"namespace capture 3 of exp: malformed or skipped batches of c2/br: 1",
	}
	if len(got) != len(want) {
		t.Fatalf("log lines %q, want %d", got, len(want))
	}
	for i := range want {
		if !strings.Contains(got[i], " WARN ") || !strings.HasSuffix(got[i], want[i]) {
			t.Errorf("log line %q, want the level WARN and %q", got[i], want[i])
		}
	}
}

// TestMergerMemoryCap checks that the merger writes records before the
// watermark when more than MemoryCap bytes wait, until MemoryLow bytes wait.
func TestMergerMemoryCap(t *testing.T) {
	const batches = 300

	clock := newFakeClock()
	w, err := pcapfile.NewClassic(io.Discard, 65535)
	if err != nil {
		t.Fatal(err)
	}
	m := NewMerger(MergerConfig{Namespace: "exp", Token: 7, SnapLen: 65535}, w, clock)

	// the batches share the data, so that the test does not use the memory
	var data []byte
	var packets uint32
	for len(data) < BatchCap {
		data = append(data, rec(clock.Now(), make([]byte, BatchCap/16-pcapfile.RecordHeaderLen))...)
		packets++
	}
	total := uint64(packets) * batches

	const full = MemoryCap / BatchCap // batches
	for seq := uint64(1); seq <= batches; seq++ {
		m.Add(&Batch{Host: "c1", Bridge: "br", Seq: seq, Token: 7, Format: FormatClassic, Through: clock.Now().UnixNano(),
			Packets: packets, Data: data, Captured: uint64(packets) * seq, Final: seq == batches})
		want := int(seq) * BatchCap
		if seq > full {
			want = MemoryLow + int(seq-full-1)*BatchCap
		}
		if n := m.HeapBytes(); n != want {
			t.Fatalf("%d bytes wait after batch %d, want %d", n, seq, want)
		}
	}

	if err := m.Finish(nil); err != nil {
		t.Fatal(err)
	}
	if _, sum := m.Status(); sum.Packets != total || sum.Lost != 0 || sum.Late != 0 {
		t.Errorf("status %+v, want %d packets, none lost or late", sum, total)
	}
}
