// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package nscapture

import (
	"cmp"
	"net"
	"slices"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/pcapfile"
	"pgregory.net/rapid"
)

// TestStreamToMerger sends the batches of streams to a merger in any order,
// with copies and losses. The file must have each record that arrived one time.
func TestStreamToMerger(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		clock := newFakeClock()
		format := rapid.SampledFrom([]uint8{FormatClassic, FormatNg}).Draw(rt, "format")
		hosts := []string{"c1", "c2"}[:rapid.IntRange(1, 2).Draw(rt, "streams")]

		// the last byte of a record is its number
		var number byte
		written := map[byte]packet{}

		batches, finals := makeBatches(rt, clock, format, hosts, func(host string, mac net.HardwareAddr) []byte {
			number++
			f := frame(mac, number)
			written[number] = packet{clock.Now().UnixNano(), host + "/br", f}
			return f
		})

		// deliver holds an index in batches for each copy that arrives
		var deliver []int
		var lost, dups uint64
		var finalLost bool
		arrived := map[byte]bool{}
		lossy := rapid.Bool().Draw(rt, "lossy")
		for i, b := range batches {
			copies := rapid.IntRange(1, 2)
			if lossy {
				copies = rapid.IntRange(0, 2)
			}
			n := copies.Draw(rt, "copies")
			if n == 0 {
				lost += uint64(b.Packets)
				finalLost = finalLost || b.Final
				continue
			}
			dups += uint64(n - 1)
			deliver = append(deliver, slices.Repeat([]int{i}, n)...)

			recs, err := splitRecords(b.Data, b.Format, b.Packets, 0)
			if err != nil {
				rt.Fatal(err)
			}
			for _, r := range recs {
				arrived[r.rec[len(r.rec)-1]] = true
			}
		}
		deliver = rapid.Permutation(deliver).Draw(rt, "order")

		fileFormat := pcapfile.FormatPcap
		if format == FormatNg {
			fileFormat = pcapfile.FormatPcapng
		}
		w, buf := newWriter(t, fileFormat)
		m := NewMerger(MergerConfig{Namespace: "exp", Token: 7, SnapLen: 1600}, w, clock)

		// the merger holds back records only for a stream that sent a batch
		known := map[string]bool{}
		for _, i := range deliver {
			b := batches[i]
			if _, ok := m.Add(&b); !ok {
				rt.Fatalf("batch %v of %v not accepted", b.Seq, b.Host)
			}
			known[b.Host] = true
			if len(known) == len(hosts) && rapid.Bool().Draw(rt, "tick") {
				clock.Advance(time.Millisecond)
				m.Tick()
			}
		}

		// one Tick skips at most one gap of a stream; without the ticks, Finish
		// skips the gaps
		ticks := rapid.Bool().Draw(rt, "ticks at the end")
		if ticks {
			for range batches {
				clock.Advance(DefaultWindow / 2)
				m.Tick()
			}
		}
		for _, host := range hosts {
			m.Add(&Batch{Host: host, Final: true, Token: 7, Finals: map[string]uint64{"br": finals[host]}})
		}

		if done := m.Done(hosts); ticks && done == finalLost {
			rt.Fatalf("Done() = %v, final batch lost = %v", done, finalLost)
		}
		if err := m.Finish(hosts); err != nil {
			rt.Fatal(err)
		}

		packets, err := readPackets(buf.Bytes())
		if err != nil {
			rt.Fatal(err)
		}

		inFile := map[byte]bool{}
		for _, p := range packets {
			n := p.data[len(p.data)-1]
			want := written[n]
			if !arrived[n] || inFile[n] {
				rt.Fatalf("record %d: arrived = %v, already in the file = %v", n, arrived[n], inFile[n])
			}
			inFile[n] = true
			if p.time != want.time {
				rt.Fatalf("record %d has the time %v, want %v", n, p.time, want.time)
			}
			// without the batch that has the port table, only the stream is known
			if format == FormatNg && p.iface != want.iface+"/tap" && !(lossy && p.iface == want.iface) {
				rt.Fatalf("record %d is on the interface %q, want %q", n, p.iface, want.iface+"/tap")
			}
		}
		if len(inFile) != len(arrived) {
			rt.Fatalf("the file has %d records, want %d", len(inFile), len(arrived))
		}

		_, sum := m.Status()
		if sum.Dup != dups || sum.Packets != uint64(len(packets)) {
			rt.Fatalf("status %+v, want %d copies and %d packets", sum, dups, len(packets))
		}
		if !finalLost && sum.Lost != lost {
			rt.Fatalf("lost %d, want %d", sum.Lost, lost)
		}
		sorted := slices.IsSortedFunc(packets, func(a, b packet) int { return cmp.Compare(a.time, b.time) })
		if !lossy && (sum.Late != 0 || !sorted) {
			rt.Fatalf("late = %d, in time order = %v, with no loss", sum.Late, sorted)
		}
	})
}

// makeBatches returns the batches of one stream for each host, and the Seq of
// each final batch. A stream makes at most 7 batches, so it needs no ack.
func makeBatches(rt *rapid.T, clock *fakeClock, format uint8, hosts []string, newFrame func(string, net.HardwareAddr) []byte) ([]Batch, map[string]uint64) {
	streams := make([]*Stream, len(hosts))
	senders := make([]*fakeSender, len(hosts))
	macs := make([]net.HardwareAddr, len(hosts))
	for i, host := range hosts {
		macs[i] = net.HardwareAddr{2, 0, 0, 0, 0, byte(i + 1)}
		senders[i] = &fakeSender{}
		streams[i] = NewStream(StreamConfig{Host: host, Bridge: "br", Token: 7, Format: format}, senders[i], clock)
		streams[i].SetPorts([]PortInfo{{Index: 1, Port: "tap", MAC: macs[i].String()}})
	}

	for range rapid.IntRange(1, 6).Draw(rt, "rounds") {
		for i, s := range streams {
			for range rapid.IntRange(0, 3).Draw(rt, "records") {
				clock.Advance(time.Millisecond)
				if err := s.WriteRecord(0, rec(clock.Now(), newFrame(hosts[i], macs[i])), pcapfile.RecordOptions{}); err != nil {
					rt.Fatal(err)
				}
			}
		}
		clock.Advance(BatchAge)
		for _, s := range streams {
			s.Flush()
		}
	}

	var batches []Batch
	finals := map[string]uint64{}
	for i, s := range streams {
		if err := s.Close(); err != nil {
			rt.Fatal(err)
		}
		batches = append(batches, senders[i].get()...)
		finals[hosts[i]] = s.FinalSeq()
	}

	return batches, finals
}
