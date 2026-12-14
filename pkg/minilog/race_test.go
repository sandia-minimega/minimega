package minilog

import (
	"io"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// reentrantWriter logs from inside Write, like the mesh writer does.
type reentrantWriter struct{ depth atomic.Int32 }

func (w *reentrantWriter) Write(p []byte) (int, error) {
	if w.depth.Add(1) == 1 {
		Warn("from inside a sink")
	}
	w.depth.Add(-1)
	return len(p), nil
}

// raceRun logs from 50 goroutines while the sinks, levels, filters, dedup and
// overrides change. A sink may log from inside Write when its own lines are
// filtered, as the mesh sink does (it never logs unfiltered lines into
// itself: golog holds a lock while it writes).
func raceRun(t *testing.T, reentrant bool) {
	AddLogger("race-a", io.Discard, DEBUG, false)
	addTestSink(t, "race-j", newJSONSink(io.Discard), DEBUG)
	addTestSink(t, "race-o", newOTLPSink(io.Discard, otlpResource{}), DEBUG)
	t.Cleanup(func() { DelLogger("race-a"); DelLogger("race-re") })
	if reentrant {
		AddLogger("race-re", &reentrantWriter{}, DEBUG, false)
		AddFilter("race-re", "from inside a sink")
	}

	var wg sync.WaitGroup
	stop := make(chan struct{})

	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			l := With("vm", "vm"+strconv.Itoa(i%5))
			for j := 0; ; j++ {
				select {
				case <-stop:
					return
				default:
				}
				Info("plain %d", j%3)
				l.Error("with fields")
				l.Debugln("x", j)
				Forwarded(INFO, "n", "2026/12/05 07:20:39 INFO a.go:1: m")
				WillLog(DEBUG)
			}
		}(i)
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		for j := 0; j < 200; j++ {
			AddLogger("race-tmp", io.Discard, DEBUG, j%2 == 0)
			SetLevelAll(Level(1 + j%5))
			SetLevel("race-tmp", DEBUG)
			AddFilter("race-tmp", "zzz")
			Filters("race-tmp")
			DelFilter("race-tmp", "zzz")
			if !reentrant {
				SetDedup(time.Duration(j%3) * time.Millisecond)
			}
			SetComponentLevel("minilog", DEBUG)
			ClearComponentLevel("minilog")
			DelLogger("race-tmp")
			Flush()
		}
		close(stop)
	}()
	wg.Wait()
}

func TestRaceConcurrentLoggers(t *testing.T) {
	SetDedup(time.Millisecond)
	t.Cleanup(func() { SetDedup(DedupFlag); ClearComponentLevel("") })
	raceRun(t, false)
}

func TestRaceSinkLogsFromWrite(t *testing.T) {
	SetDedup(0)
	t.Cleanup(func() { SetDedup(DedupFlag); ClearComponentLevel("") })
	raceRun(t, true)
}

// A file that closes right after DelLogger: an emit in flight may still
// write once, and must not panic or race.
func TestRaceWriteAfterDelLogger(t *testing.T) {
	SetDedup(0)
	t.Cleanup(func() { SetDedup(DedupFlag) })

	for i := 0; i < 50; i++ {
		f, err := os.CreateTemp(t.TempDir(), "log")
		if err != nil {
			t.Fatal(err)
		}
		AddLogger("race-file", f, DEBUG, false)

		var wg sync.WaitGroup
		for g := 0; g < 4; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for j := 0; j < 20; j++ {
					Debug("x %d", j)
				}
			}()
		}
		DelLogger("race-file")
		f.Close()
		wg.Wait()
	}
}
