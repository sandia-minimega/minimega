// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package bridge

import (
	"math"
	"net"
	"testing"
	"time"
)

// constantStats returns samples of a constant rate over n intervals, in MB/s.
func constantStats(n, rx, tx int) []tapStat {
	const step = 5
	start := time.Unix(1000, 0)

	var res []tapStat
	for i := range n + 1 {
		res = append(res, tapStat{
			t:       start.Add(time.Duration(i*step) * time.Second),
			RxBytes: i * step * rx << 20,
			TxBytes: i * step * tx << 20,
		})
	}

	return res
}

func TestTapBandwidthStats(t *testing.T) {
	near := func(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

	for _, stats := range [][]tapStat{nil, constantStats(0, 3, 4)} {
		if rx, tx := (Tap{stats: stats}).BandwidthStats(); rx != 0 || tx != 0 {
			t.Errorf("rates of %d samples: %v, %v, want 0, 0", len(stats), rx, tx)
		}
	}
	for _, n := range []int{1, 2, 5, 10} {
		if rx, tx := (Tap{stats: constantStats(n, 3, 4)}).BandwidthStats(); !near(rx, 3) || !near(tx, 4) {
			t.Errorf("rates over %d intervals: %v, %v, want 3, 4", n, rx, tx)
		}
	}

	// three intervals of 5 s, with the weights 1, 2, and 3
	changing := constantStats(3, 0, 0)
	for i, mb := range [][2]int{{0, 0}, {0, 60}, {15, 60}, {45, 90}} {
		changing[i].RxBytes, changing[i].TxBytes = mb[0]<<20, mb[1]<<20
	}
	if rx, tx := (Tap{stats: changing}).BandwidthStats(); !near(rx, 4) || !near(tx, 5) {
		t.Errorf("rates that change: %v, %v, want 4, 5", rx, tx)
	}

	b0, b1 := newTestBridge(&fakeReaper{}), newTestBridge(&fakeReaper{})
	b1.Name = "other"
	b0.taps["a"] = &Tap{Name: "a", stats: constantStats(2, 3, 4)}
	b0.taps["b"] = &Tap{Name: "b", stats: constantStats(5, 10, 20)}
	b0.taps["gone"] = &Tap{Name: "gone", Defunct: true, stats: constantStats(5, 1000, 1000)}
	b1.taps["c"] = &Tap{Name: "c", stats: constantStats(5, 100, 200)}

	if rx, tx := bridgesWith(b0, b1).BandwidthStats(); !near(rx, 113) || !near(tx, 224) {
		t.Errorf("total rates %v, %v, want 113, 224", rx, tx)
	}
}

func TestUpdateBandwidthStats(t *testing.T) {
	b0, b1 := newTestBridge(&fakeReaper{}), newTestBridge(&fakeReaper{})
	b1.Name = "other"
	live, missing := &Tap{Name: "lo"}, &Tap{Name: "mmtmissing"}
	defunct := &Tap{Name: "lo", Defunct: true}
	b0.taps["lo"], b0.taps["mmtmissing"], b1.taps["lo"] = live, missing, defunct
	bs := bridgesWith(b0, b1)

	const calls, keep = 12, 10
	var oldest time.Time
	for i := range calls {
		if i == calls-keep {
			oldest = time.Now()
		}
		bs.updateBandwidthStats()
		if got, want := len(live.stats), min(i+1, keep); got != want {
			t.Fatalf("lo has %d samples after %d calls, want %d", got, i+1, want)
		}
	}

	if live.stats[0].t.Before(oldest) {
		t.Error("lo keeps an old sample in place of a new one")
	}

	// a sample has the counters of the device
	conn, err := net.Dial("udp", "127.0.0.1:9")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	const sent = 1000
	if _, err := conn.Write(make([]byte, sent)); err != nil {
		t.Fatal(err)
	}
	last := live.stats[keep-1]
	bs.updateBandwidthStats()
	if s := live.stats[keep-1]; s.RxBytes < last.RxBytes+sent || s.TxBytes < last.TxBytes+sent {
		t.Errorf("sample of lo %+v after %+v and %d sent bytes", s, last, sent)
	}

	if len(missing.stats) != 0 || len(defunct.stats) != 0 {
		t.Errorf("samples of a missing device: %d, of a defunct tap: %d, want 0", len(missing.stats), len(defunct.stats))
	}
}

// The stats loop of NewBridges runs while a caller sets NoSnoop, so the loop
// must not read that field. With a value receiver it copied the whole struct,
// and the race detector failed tests that set NoSnoop after NewBridges.
func TestUpdateBandwidthStatsLeavesNoSnoop(t *testing.T) {
	b := &Bridges{bridges: map[string]*Bridge{}}

	done := make(chan struct{})
	go func() {
		defer close(done)

		b.updateBandwidthStats()
	}()

	b.NoSnoop = true
	<-done
}
