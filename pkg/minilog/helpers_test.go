package minilog

import (
	"fmt"
	"os"
	"sync"
	"testing"
	"time"
)

// addTestSink installs a sink for one test.
func addTestSink(t *testing.T, name string, s *sink, level Level) {
	t.Helper()
	s.name = name
	s.level.Store(int32(level))
	putSink(s)
	t.Cleanup(func() { removeSink(name) })
}

// fakeClock replaces the package clock, so tests need no sleeps.
type fakeClock struct {
	mu     sync.Mutex
	t      time.Time
	timers []*fakeTimer
}

type fakeTimer struct {
	c       *fakeClock
	at      time.Time
	f       func()
	stopped bool
}

func (f *fakeTimer) Stop() bool {
	f.c.mu.Lock()
	defer f.c.mu.Unlock()
	was := !f.stopped
	f.stopped = true
	return was
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) afterFunc(d time.Duration, f func()) stopper {
	c.mu.Lock()
	defer c.mu.Unlock()
	ft := &fakeTimer{c: c, at: c.t.Add(d), f: f}
	c.timers = append(c.timers, ft)
	return ft
}

// pending counts timers that have not fired or stopped.
func (c *fakeClock) pending() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, t := range c.timers {
		if !t.stopped {
			n++
		}
	}
	return n
}

// advance moves time and runs the timers that are due.
func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	var run []*fakeTimer
	for _, t := range c.timers {
		if !t.stopped && !t.at.After(c.t) {
			t.stopped = true
			run = append(run, t)
		}
	}
	c.mu.Unlock()

	for _, t := range run {
		t.f()
	}
}

func useFakeClock(t *testing.T) *fakeClock {
	t.Helper()
	c := &fakeClock{t: time.Date(2026, 12, 5, 7, 20, 40, 123456789, time.UTC)}
	old := clock
	clock.now, clock.afterFunc = c.now, c.afterFunc
	resetDedup()
	t.Cleanup(func() {
		clock = old
		resetDedup()
		SetDedup(DedupFlag)
	})
	return c
}

func resetDedup() {
	dd.mu.Lock()
	dd.m, dd.next, dd.timer = nil, never, nil
	dd.mu.Unlock()
}

func (b *lockedBuffer) reset() {
	b.Lock()
	defer b.Unlock()
	b.buf.Reset()
}

// plainPrinter is a text sink writer that adds no time, like Ring does not
// pad. It keeps line compare simple.
type plainPrinter struct{ w *lockedBuffer }

func (p *plainPrinter) Println(v ...interface{}) { fmt.Fprintln(p.w, v...) }

func readFile(t *testing.T, p string) string {
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
