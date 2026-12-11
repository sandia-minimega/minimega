package minilog

import (
	"fmt"
	"log/slog"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

func dedupRig(t *testing.T) (*fakeClock, *lockedBuffer) {
	c := useFakeClock(t)
	buf := new(lockedBuffer)
	addTestSink(t, "dd", newTextSink("", &plainPrinter{w: buf}, DEBUG, false), DEBUG)
	SetDedup(5 * time.Second)
	return c, buf
}

func lines(b *lockedBuffer) []string {
	s := strings.TrimSuffix(b.String(), "\n")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

func TestDedupWindowAndSummary(t *testing.T) {
	c, buf := dedupRig(t)

	boom := func() { Error("boom") }
	for i := 0; i < 5; i++ {
		boom()
		c.advance(time.Second / 2)
	}
	if got := lines(buf); len(got) != 1 {
		t.Fatalf("inside window: %q", got)
	}
	// time 2.5s: the timer was armed for 5s
	c.advance(3 * time.Second)
	got := lines(buf)
	if len(got) != 2 || !strings.HasSuffix(got[1], "boom (repeated 4 more times in 5s)") {
		t.Fatalf("after window: %q", got)
	}
	if !strings.HasPrefix(got[1], "ERROR dedup_test.go:") {
		t.Errorf("summary keeps level and src: %q", got[1])
	}

	// a repeat after the window prints at once and starts a new window
	boom()
	if got := lines(buf); len(got) != 3 {
		t.Fatalf("new window: %q", got)
	}
	boom()
	c.advance(6 * time.Second)
	if got := lines(buf); len(got) != 4 || !strings.Contains(got[3], "repeated 1 more times") {
		t.Fatalf("second summary: %q", got)
	}
	if c.pending() != 0 {
		t.Errorf("timers left: %d", c.pending())
	}
}

func TestDedupKeys(t *testing.T) {
	_, buf := dedupRig(t)

	Error("a")
	Error("b") // other message
	Warn("a")  // other level
	for i := 0; i < 3; i++ {
		Info("same text") // line A
	}
	for i := 0; i < 3; i++ {
		Info("same text") // line B: other call site
	}
	if got := lines(buf); len(got) != 5 {
		t.Fatalf("distinct keys must print: %q", got)
	}

	// same message, different fields: not merged
	for _, vm := range []string{"vm1", "vm2", "vm1"} {
		With("vm", vm).Error("launch failed")
	}
	got := lines(buf)
	if len(got) != 7 || !strings.HasSuffix(got[5], "vm=vm1") || !strings.HasSuffix(got[6], "vm=vm2") {
		t.Fatalf("fields in key: %q", got)
	}
}

func TestDedupSummaryKeepsFields(t *testing.T) {
	c, buf := dedupRig(t)
	l := With("vm", "vm9", "ns", "n")
	bad := func() { l.Error("bad") }
	bad()
	bad()
	c.advance(6 * time.Second)
	got := lines(buf)
	if len(got) != 2 || !strings.HasSuffix(got[1], "bad (repeated 1 more times in 5s) vm=vm9 ns=n") {
		t.Fatalf("%q", got)
	}
}

func TestDedupExemptions(t *testing.T) {
	c, buf := dedupRig(t)

	// DEBUG is never collapsed
	for i := 0; i < 3; i++ {
		Debug("dbg")
	}
	// LogAll style records are content
	for i := 0; i < 3; i++ {
		log(INFO, "shim", "%s", "same output")
	}
	// forwarded lines are not collapsed
	for i := 0; i < 3; i++ {
		Forwarded(ERROR, "n1", "2026/12/05 07:20:39 ERROR kvm.go:12: x\n")
	}
	// 3 debug + 3 shim + 3 forwarded; a forwarded text line keeps its own
	// newline, so each one makes two lines (legacy behavior)
	if got := lines(buf); len(got) != 12 {
		t.Fatalf("exempt lines: %d %q", len(got), got)
	}
	c.advance(10 * time.Second)
	if strings.Contains(buf.String(), "repeated") {
		t.Errorf("summary for exempt lines: %q", buf.String())
	}
}

func TestDedupFatalNeverSuppressedAndIsLast(t *testing.T) {
	_, buf := dedupRig(t)

	noisy := func() { Error("noisy") }
	noisy()
	noisy()
	noisy()
	die := func() { Fatal("die") }
	fatalNoExit(func() {
		die()
		die()
	})
	got := lines(buf)
	if len(got) != 4 {
		t.Fatalf("%q", got)
	}
	if !strings.Contains(got[1], "repeated 2 more times") {
		t.Errorf("summary must come before FATAL: %q", got)
	}
	if !strings.HasPrefix(got[2], "FATAL") || !strings.HasPrefix(got[3], "FATAL") {
		t.Errorf("both FATAL lines must print: %q", got)
	}
}

func TestDedupOffAndFlush(t *testing.T) {
	c, buf := dedupRig(t)

	x := func() { Error("x") }
	x()
	x()
	x()
	if len(lines(buf)) != 1 {
		t.Fatal("not collapsed")
	}
	SetDedup(0) // flushes
	got := lines(buf)
	if len(got) != 2 || !strings.Contains(got[1], "repeated 2 more times") {
		t.Fatalf("SetDedup(0) must flush: %q", got)
	}
	if c.pending() != 0 {
		t.Error("timer not stopped")
	}
	for i := 0; i < 3; i++ {
		Error("y")
	}
	if len(lines(buf)) != 5 {
		t.Errorf("window 0 must not collapse: %q", lines(buf))
	}

	SetDedup(5 * time.Second)
	z := func() { Error("z") }
	z()
	z()
	Flush()
	if got := lines(buf); !strings.Contains(got[len(got)-1], "z (repeated 1 more times") {
		t.Errorf("Flush: %q", got)
	}
	Flush() // nothing pending: no more lines
	if len(lines(buf)) != 7 {
		t.Errorf("second Flush printed: %q", lines(buf))
	}
}

func TestDedupBoundedMemory(t *testing.T) {
	c, buf := dedupRig(t)

	// 600 distinct keys, each repeated once so each has a pending count
	for i := 0; i < 600; i++ {
		key := func() { Error("key %d", i) }
		key()
		c.advance(time.Millisecond)
		key()
	}
	dd.mu.Lock()
	n := len(dd.m)
	dd.mu.Unlock()
	if n > dedupCap {
		t.Fatalf("map has %d entries, cap %d", n, dedupCap)
	}
	// evicted entries printed their summary: 600 firsts + the evicted ones
	if got := len(lines(buf)); got <= 600 {
		t.Errorf("no summaries for evicted entries: %d lines", got)
	}
	// the message kept for a summary is capped
	big := func() { Error("%s", strings.Repeat("m", 1000)) }
	big()
	big()
	c.advance(10 * time.Second)
	last := lines(buf)
	if l := last[len(last)-1]; len(l) > 400 || !strings.Contains(l, "repeated 1 more") {
		t.Errorf("summary msg not capped: %d bytes", len(l))
	}
}

func TestDedupTimerRearmsAndNoGoroutineLeak(t *testing.T) {
	c, buf := dedupRig(t)
	before := runtime.NumGoroutine()

	a := func() { Error("a") }
	b := func() { Warn("b") }
	a()
	a() // arms the timer for 5s
	c.advance(2 * time.Second)
	b()
	b() // window ends at 7s
	c.advance(3 * time.Second)
	if len(lines(buf)) != 3 {
		t.Fatalf("first summary at 5s: %q", lines(buf))
	}
	c.advance(3 * time.Second)
	if got := lines(buf); len(got) != 4 || !strings.Contains(got[3], "WARN") {
		t.Fatalf("timer must re-arm for the second entry: %q", got)
	}
	if c.pending() != 0 {
		t.Errorf("pending timers: %d", c.pending())
	}
	if after := runtime.NumGoroutine(); after > before {
		t.Errorf("goroutines %d -> %d", before, after)
	}
}

func TestDedupSummaryIsSweptOnNextEmit(t *testing.T) {
	c, buf := dedupRig(t)
	a := func() { Error("a") }
	a()
	a()
	// the clock moves but the timer never runs: the next emit prints the summary
	c.mu.Lock()
	c.t = c.t.Add(6 * time.Second)
	c.mu.Unlock()
	Info("later")
	got := lines(buf)
	if len(got) != 3 || !strings.Contains(got[1], fmt.Sprintf("a (repeated 1 more times in %s)", 5*time.Second)) {
		t.Fatalf("%q", got)
	}
}

// suppress itself must refuse FATAL, also when Flush did not run first.
func TestSuppressRefusesFatal(t *testing.T) {
	dedupRig(t)
	r := func() *rec { return &rec{level: FATAL, msg: "x", time: clock.now()} }
	if suppress(r()) || suppress(r()) {
		t.Error("FATAL suppressed")
	}
	rr := func(l Level) *rec { return &rec{level: l, msg: "x", time: clock.now()} }
	for _, l := range []Level{DEBUG, 0, 99} {
		if suppress(rr(l)) || suppress(rr(l)) {
			t.Errorf("level %d suppressed", l)
		}
	}
	for _, l := range []Level{INFO, WARN, ERROR} {
		suppress(rr(l))
		if !suppress(rr(l)) {
			t.Errorf("level %d not suppressed", l)
		}
	}
}

func TestCutMsg(t *testing.T) {
	if got := cutMsg("short"); got != "short" {
		t.Errorf("short: %q", got)
	}
	long := strings.Repeat("x", dedupMsgCap-1) + "é" + "tail" // é straddles the cut
	got := cutMsg(long)
	if !utf8.ValidString(got) || got != strings.Repeat("x", dedupMsgCap-1)+"..." {
		t.Errorf("cut: %q", got)
	}
	if got := cutMsg(strings.Repeat("y", dedupMsgCap+1)); !strings.HasSuffix(got, "...") || len(got) != dedupMsgCap+3 {
		t.Errorf("ascii cut: %d", len(got))
	}
	if got := cutMsg(strings.Repeat("\x80", dedupMsgCap+5)); got != "..." {
		t.Errorf("all continuation bytes: %q", got)
	}
	if got := cutMsg(strings.Repeat("z", dedupMsgCap)); strings.HasSuffix(got, "...") {
		t.Error("exact size must not be marked")
	}
}

func TestEvictBatch(t *testing.T) {
	now := time.Unix(1000, 0)
	d := &ddState{m: map[ddKey]*ddEntry{}}
	for i := 0; i < dedupCap; i++ {
		c := 0
		if i < 2 {
			c = 3 // oldest two counted repeats
		}
		d.m[ddKey{msgN: i}] = &ddEntry{start: now.Add(time.Duration(i) * time.Second), count: c, level: INFO}
	}
	got := d.evictLocked(now)
	if len(d.m) != dedupCap-dedupEvict {
		t.Errorf("left %d", len(d.m))
	}
	if len(got) != 2 {
		t.Errorf("summaries %d", len(got))
	}
	if _, ok := d.m[ddKey{msgN: dedupEvict - 1}]; ok {
		t.Error("oldest 64 must go")
	}
	if _, ok := d.m[ddKey{msgN: dedupEvict}]; !ok {
		t.Error("65th must stay")
	}
}

func TestAddFileSinkLevel(t *testing.T) {
	addTestSink(t, "stderr", newTextSink("", &plainPrinter{w: new(lockedBuffer)}, WARN, false), WARN)
	path := filepath.Join(t.TempDir(), "j.log")
	if err := AddJSON(path); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { DelJSON() })
	if l, _ := GetLevel("json"); l != WARN {
		t.Errorf("new sink level %v, want WARN", l)
	}
	SetLevel("json", DEBUG)
	if err := AddJSON(path); err != nil { // reopen keeps the level
		t.Fatal(err)
	}
	if l, _ := GetLevel("json"); l != DEBUG {
		t.Errorf("reopened level %v, want DEBUG", l)
	}
}

func TestDedupComponentInKey(t *testing.T) {
	_, buf := dedupRig(t)
	ron, br := With("component", "ron"), With("component", "bridge")
	for _, l := range []*Logger{ron, br, ron} { // one call site
		l.Error("down")
	}
	if got := lines(buf); len(got) != 2 {
		t.Fatalf("each component prints its first line, repeat collapses: %q", got)
	}
}

func TestDedupAttrTypeInKey(t *testing.T) {
	_, buf := dedupRig(t)
	for _, v := range []any{1, "1"} { // one call site
		With("retry", v).Error("again")
	}
	if got := lines(buf); len(got) != 2 {
		t.Fatalf("int 1 and string 1 must not merge: %q", got)
	}
}

func TestDedupLogAllEmptyNameNeverCollapsed(t *testing.T) {
	_, buf := dedupRig(t)
	for i := 0; i < 2; i++ {
		log(INFO, "", "%s", "same")
	}
	if got := lines(buf); len(got) != 2 {
		t.Fatalf("LogAll with empty name must print every line: %q", got)
	}
}

// suppress must read the window again under the lock: SetDedup(0) between
// the first read and the lock must leave no entry and no timer.
func TestDedupWindowReadUnderLock(t *testing.T) {
	c, _ := dedupRig(t)
	// the valuer resolves after the first window read, before dd.mu.Lock
	passed := make(chan struct{})
	r := &rec{level: ERROR, msg: "x", time: clock.now(),
		attrs: []slog.Attr{slog.Any("k", signal{passed, new(sync.Once)})}}

	dd.mu.Lock()
	done := make(chan bool)
	go func() { done <- suppress(r) }()
	select {
	case <-passed:
	case <-time.After(2 * time.Second):
		dd.mu.Unlock() // cleanup locks dd.mu
		t.Fatal("suppress never reached attr resolution")
	}
	dedupNs.Store(0)
	dd.mu.Unlock()
	if <-done {
		t.Error("suppressed with window 0")
	}
	dd.mu.Lock()
	n := len(dd.m)
	dd.mu.Unlock()
	if n != 0 || c.pending() != 0 {
		t.Errorf("entries %d, timers %d", n, c.pending())
	}
}

type signal struct {
	c chan struct{}
	o *sync.Once
}

func (s signal) LogValue() slog.Value {
	s.o.Do(func() { close(s.c) })
	return slog.StringValue("v")
}

type flip struct{ s string }

func (f *flip) LogValue() slog.Value { return slog.StringValue(f.s) }

func TestDedupSummaryResolvesValuerAtFirstLine(t *testing.T) {
	_, buf := dedupRig(t)
	f := &flip{"starting"}
	l := With("state", f)
	say := func() { l.Error("svc") }
	say()
	say()
	f.s = "ready"
	Flush()
	got := lines(buf)
	if len(got) != 2 || !strings.HasSuffix(got[1], "state=starting") {
		t.Fatalf("%q", got)
	}
}

func TestDedupTimerMovesToEarlierDeadline(t *testing.T) {
	c, buf := dedupRig(t)
	SetDedup(60 * time.Second)
	a := func() { Error("a") }
	a()
	a() // timer at 60s
	SetDedup(3 * time.Second)
	b := func() { Error("b") }
	b()
	b() // window ends at 3s
	c.advance(3 * time.Second)
	got := lines(buf)
	if len(got) != 3 || !strings.Contains(got[2], "b (repeated 1 more") {
		t.Fatalf("B summary must print at 3s: %q", got)
	}
	c.advance(60 * time.Second)
	if got := lines(buf); len(got) != 4 || !strings.Contains(got[3], "a (repeated 1 more") {
		t.Fatalf("A summary must still print: %q", got)
	}
}

// Flush must wait for a batch that a timer or an eviction claimed.
func TestFlushWaitsForClaimedBatch(t *testing.T) {
	c := useFakeClock(t)
	w := &blockingPrinter{in: make(chan struct{}), release: make(chan struct{}), n: -1} // the 2nd write blocks
	addTestSink(t, "blk", newTextSink("", w, DEBUG, false), DEBUG)
	SetDedup(5 * time.Second)
	a := func() { Error("a") }
	a()
	a()
	go c.advance(6 * time.Second)
	<-w.in

	done := make(chan struct{})
	go func() { Flush(); close(done) }()
	select {
	case <-done:
		t.Fatal("Flush returned while a summary was in the write")
	case <-time.After(50 * time.Millisecond):
	}
	close(w.release)
	<-done
}

// With the window off, suppress must not take the lock.
func TestSuppressOffSkipsLock(t *testing.T) {
	dedupRig(t)
	dedupNs.Store(0)
	dd.mu.Lock()
	defer dd.mu.Unlock()
	done := make(chan bool)
	go func() { done <- suppress(&rec{level: ERROR, msg: "x", time: clock.now()}) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("suppress took the lock with window 0")
	}
}
