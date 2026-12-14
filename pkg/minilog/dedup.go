package minilog

import (
	"fmt"
	"hash/fnv"
	"log/slog"
	"sort"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

const (
	dedupCap    = 512 // most keys we track at once
	dedupMsgCap = 256 // bytes of the first message kept for the summary
	dedupEvict  = 64  // entries dropped when the map is full
)

// Repeat suppression. The first line prints at once. Equal lines (same
// level, call site, message and fields) in the next window are counted, and
// one summary line "(repeated N more times in 5s)" ends the window.
// Only INFO, WARN and ERROR are collapsed. LogAll and forwarded lines are
// never collapsed, and neither is FATAL.

type ddKey struct {
	level Level
	comp  string
	src   string // file:line, not the PC: an inlined call site has many PCs
	msgH  uint64
	msgN  int
	attrH uint64
}

type ddEntry struct {
	start    time.Time
	deadline time.Time
	window   time.Duration
	count    int
	got      map[*sink]struct{} // sinks that got the first line

	// copied from the first record, for the summary
	level     Level
	pc        uintptr
	attrs     []slog.Attr
	component string
	msg       string
}

type ddState struct {
	mu    sync.Mutex
	m     map[ddKey]*ddEntry
	next  time.Time // earliest deadline of an entry with count > 0, or never
	timer stopper

	timerAt  time.Time // when timer fires
	gen      int       // timer generation: a superseded callback does nothing
	inflight int       // summaries claimed but not yet written
	idle     *sync.Cond
}

var (
	dedupNs atomic.Int64 // window, 0 = off
	dd      ddState
)

// DedupFlag is the -logdedup flag. It is off by default, so the text log
// keeps every line until an operator asks for suppression.
var DedupFlag time.Duration

// never is the deadline when nothing waits for a summary.
var never = time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)

func earlier(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

func init() {
	dedupNs.Store(int64(DedupFlag))
	dd.next = never
	dd.idle = sync.NewCond(&dd.mu)
}

// SetDedup sets the repeat window. 0 turns suppression off and prints the
// pending summaries.
func SetDedup(d time.Duration) {
	dedupNs.Store(int64(d))
	if d <= 0 {
		Flush()
	}
}

// Dedup returns the repeat window.
func Dedup() time.Duration { return time.Duration(dedupNs.Load()) }

func hash64(s string) uint64 {
	h := fnv.New64a()
	h.Write([]byte(s))
	return h.Sum64()
}

func (r *rec) ddKey() ddKey {
	k := ddKey{level: r.level, comp: r.componentName(), src: lookupPC(r.pc).src, msgH: hash64(r.msg), msgN: len(r.msg)}
	h := fnv.New64a()
	for _, a := range r.attrs {
		fmt.Fprintf(h, "%s\x00%d\x00%s\x00", a.Key, a.Value.Kind(), a.Value.String())
	}
	k.attrH = h.Sum64()
	return k
}

// suppress reports whether r is a counted repeat that must not print.
func suppress(r *rec) bool {
	w := time.Duration(dedupNs.Load())
	if w <= 0 || r.all || r.fwd != nil || r.level < INFO || r.level > ERROR {
		return false
	}

	// resolve once: the key and the summary use the same values
	attrs := make([]slog.Attr, len(r.attrs))
	for i, a := range r.attrs {
		attrs[i] = slog.Attr{Key: a.Key, Value: a.Value.Resolve()}
	}
	r.attrs = attrs
	k := r.ddKey()
	now := r.time
	want := wantingSinks(r)

	dd.mu.Lock()
	// SetDedup(0) may have run since the first read
	if w = time.Duration(dedupNs.Load()); w <= 0 {
		dd.mu.Unlock()
		return false
	}
	if dd.m == nil {
		dd.m = make(map[ddKey]*ddEntry)
	}
	due := dd.sweepLocked(now)

	if e := dd.m[k]; e != nil && now.Before(e.deadline) {
		e.count++
		dd.armLocked(e.deadline)
		// a sink that never got the first line gets it now, not a summary
		var fresh []*sink
		for _, s := range want {
			if _, ok := e.got[s]; !ok {
				e.got[s] = struct{}{}
				fresh = append(fresh, s)
			}
		}
		dd.mu.Unlock()
		emitClaimed(due)
		for _, s := range fresh {
			s.write(r)
		}
		return true
	}

	if len(dd.m) >= dedupCap {
		due = append(due, dd.evictLocked(now)...)
	}
	msg := cutMsg(r.msg)
	got := make(map[*sink]struct{}, len(want))
	for _, s := range want {
		got[s] = struct{}{}
	}
	dd.m[k] = &ddEntry{
		got: got, start: now, deadline: now.Add(w), window: w,
		level: r.level, pc: r.pc, attrs: attrs, component: r.component, msg: msg,
	}
	dd.mu.Unlock()

	emitClaimed(due)
	return false
}

// cutMsg cuts msg to dedupMsgCap bytes on a rune start and marks the cut.
func cutMsg(msg string) string {
	if len(msg) <= dedupMsgCap {
		return msg
	}
	n := dedupMsgCap
	for n > 0 && !utf8.RuneStart(msg[n]) {
		n--
	}
	return msg[:n] + "..."
}

func emitAll(rs []*rec) {
	for _, r := range rs {
		fanout(r)
	}
}

// emitClaimed writes summaries that sweepLocked or evictLocked counted in
// inflight, then lets Flush know they are out.
func emitClaimed(rs []*rec) {
	defer func() {
		dd.mu.Lock()
		dd.inflight -= len(rs)
		dd.idle.Broadcast()
		dd.mu.Unlock()
	}()
	emitAll(rs)
}

func (e *ddEntry) summary(now time.Time) *rec {
	return &rec{
		time: now, level: e.level, pc: e.pc, attrs: e.attrs, component: e.component,
		msg:      fmt.Sprintf("%s (repeated %d more times in %s)", e.msg, e.count, e.window),
		repeated: e.count,
	}
}

// sweepLocked removes entries whose window ended and returns the summaries
// of those that counted repeats.
func (d *ddState) sweepLocked(now time.Time) []*rec {
	if now.Before(d.next) {
		return nil
	}

	var due []*ddEntry
	next := never
	for k, e := range d.m {
		if e.count == 0 {
			continue
		}
		if now.Before(e.deadline) {
			next = earlier(next, e.deadline)
			continue
		}
		due = append(due, e)
		delete(d.m, k)
	}
	d.next = next
	d.inflight += len(due)
	return summaries(due, now)
}

func summaries(es []*ddEntry, now time.Time) []*rec {
	sort.Slice(es, func(i, j int) bool { return es[i].start.Before(es[j].start) })
	out := make([]*rec, 0, len(es))
	for _, e := range es {
		out = append(out, e.summary(now))
	}
	return out
}

// evictLocked drops the oldest dedupEvict entries, so the full scan runs
// once for many new keys, and returns the summaries of those that counted.
func (d *ddState) evictLocked(now time.Time) []*rec {
	type kv struct {
		k ddKey
		e *ddEntry
	}
	all := make([]kv, 0, len(d.m))
	for k, e := range d.m {
		all = append(all, kv{k, e})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].e.start.Before(all[j].e.start) })

	var old []*ddEntry
	for _, x := range all[:min(dedupEvict, len(all))] {
		delete(d.m, x.k)
		if x.e.count > 0 {
			old = append(old, x.e)
		}
	}
	d.inflight += len(old)
	return summaries(old, now)
}

// armLocked makes sure a timer fires when the earliest window ends. A timer
// that is set later than that is replaced.
func (d *ddState) armLocked(deadline time.Time) {
	d.next = earlier(d.next, deadline)
	if d.timer == nil || d.next.Before(d.timerAt) {
		if d.timer != nil {
			d.timer.Stop()
		}
		d.startLocked()
	}
}

// startLocked sets the timer for d.next. A callback of an older timer sees
// another gen and does nothing.
func (d *ddState) startLocked() {
	d.gen++
	gen := d.gen
	d.timerAt = d.next
	d.timer = clock.afterFunc(d.next.Sub(clock.now()), func() { d.fire(gen) })
}

func (d *ddState) fire(gen int) {
	d.mu.Lock()
	if gen != d.gen {
		d.mu.Unlock()
		return
	}
	d.timer = nil
	due := d.sweepLocked(clock.now())
	if d.next.Before(never) {
		d.startLocked()
	}
	d.mu.Unlock()

	emitClaimed(due)
}

// Flush prints all pending repeat summaries now. Fatal calls it, and
// minimega calls it on shutdown.
func Flush() {
	dd.mu.Lock()
	var es []*ddEntry
	for _, e := range dd.m {
		if e.count > 0 {
			es = append(es, e)
		}
	}
	dd.m = nil
	dd.next = never
	if dd.timer != nil {
		dd.timer.Stop()
		dd.timer = nil
	}
	dd.mu.Unlock()

	emitAll(summaries(es, clock.now()))

	// summaries that a timer or an eviction claimed must be out too
	dd.mu.Lock()
	for dd.inflight > 0 {
		dd.idle.Wait()
	}
	dd.mu.Unlock()
}
