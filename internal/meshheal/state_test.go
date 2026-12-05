package meshheal

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"
)

var t0 = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// rig drives a Machine with a fake clock.
type rig struct {
	t     *testing.T
	m     *Machine
	now   time.Time
	hosts []Host
	up    map[string]int // mesh name -> vm count
	logs  []string
	seq   map[string]uint64 // last action seq per host
}

func newRig(t *testing.T, names ...string) *rig {
	r := &rig{t: t, m: New(DefaultConfig()), now: t0, up: map[string]int{}, seq: map[string]uint64{}}
	r.m.Logf = func(f string, a ...any) { r.logs = append(r.logs, strings.TrimSpace(f)) }
	for _, n := range names {
		r.hosts = append(r.hosts, Host{SSHName: n, MeshName: n, Source: SourceExpect})
		r.up[n] = 0
	}
	return r
}

func (r *rig) tick() []Action {
	acts := r.m.Tick(r.now, r.hosts, r.up)
	for _, a := range acts {
		r.seq[a.Host] = a.Seq
	}
	return acts
}

// advance moves the clock by d in 10 s ticks and returns all actions.
func (r *rig) advance(d time.Duration) []Action {
	var all []Action
	for end := r.now.Add(d); r.now.Before(end); {
		r.now = r.now.Add(10 * time.Second)
		all = append(all, r.tick()...)
	}
	return all
}

func (r *rig) result(host string, k ResultKind) {
	r.m.Result(r.now, host, Result{Kind: k, Err: "e", Seq: r.seq[host]})
}

func (r *rig) row(host string) Row {
	for _, row := range r.m.Status() {
		if row.Host == host {
			return row
		}
	}
	r.t.Fatalf("no row %s", host)
	return Row{}
}

func (r *rig) want(host string, s State) {
	r.t.Helper()
	if got := r.row(host).State; got != s {
		r.t.Fatalf("%s state = %s, want %s", host, got, s)
	}
}

// toDial takes host a down and ticks until the first dial action.
func (r *rig) toDial(a string) {
	r.t.Helper()
	r.tick()
	delete(r.up, a)
	acts := r.advance(40 * time.Second)
	if len(acts) != 1 || acts[0].Kind != ActionDial || acts[0].Host != a {
		r.t.Fatalf("want one dial for %s, got %+v", a, acts)
	}
}

// toRelaunch goes on to the relaunch action.
func (r *rig) toRelaunch(a string) {
	r.t.Helper()
	r.toDial(a)
	r.result(a, DialOK)
	acts := r.advance(20 * time.Second)
	if len(acts) != 1 || acts[0].Kind != ActionRelaunch {
		r.t.Fatalf("want relaunch, got %+v", acts)
	}
}

func TestOKWhenPresent(t *testing.T) {
	r := newRig(t, "a", "b")
	if acts := r.tick(); len(acts) != 0 {
		t.Fatal(acts)
	}
	r.want("a", StateOK)
}

func TestGraceBeforeDial(t *testing.T) {
	r := newRig(t, "a", "b", "c")
	r.tick()
	delete(r.up, "a")
	r.now = r.now.Add(10 * time.Second)
	if len(r.tick()) != 0 { // first absent tick
		t.Fatal("acted at once")
	}
	r.want("a", StateMissing)
	if got := r.row("a").MissingSince; !got.Equal(r.now) {
		t.Fatalf("missing since %v", got)
	}
	r.now = r.now.Add(20 * time.Second) // 20 s absent
	if len(r.tick()) != 0 {
		t.Fatal("acted before grace")
	}
	r.now = r.now.Add(10 * time.Second) // 30 s absent
	acts := r.tick()
	if len(acts) != 1 || acts[0].Host != "a" || acts[0].MeshName != "a" || acts[0].Kind != ActionDial {
		t.Fatal(acts)
	}
	r.want("a", StateDialing)
	if !r.row("a").LastAttempt.Equal(r.now) {
		t.Fatal("last attempt not set")
	}
}

func TestQuietAfterLastSeen(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Grace = 0
	r := newRig(t, "a", "b", "c")
	r.m = New(cfg)
	r.tick()
	delete(r.up, "a")
	r.now = r.now.Add(10 * time.Second)
	if len(r.tick()) != 0 { // 10 s after last seen
		t.Fatal("acted inside quiet")
	}
	r.now = r.now.Add(20 * time.Second)
	if len(r.tick()) != 1 {
		t.Fatal("no dial after quiet")
	}
}

func TestDialRecovers(t *testing.T) {
	r := newRig(t, "a", "b", "c")
	r.toDial("a")
	r.result("a", DialOK)
	r.up["a"] = 0
	r.advance(10 * time.Second)
	r.want("a", StateOK)
	if r.row("a").Attempts != 0 {
		t.Fatal("dial counted as attempt")
	}
}

func TestDialWait15(t *testing.T) {
	r := newRig(t, "a", "b", "c")
	r.toDial("a")
	r.result("a", DialOK)
	if acts := r.advance(10 * time.Second); len(acts) != 0 {
		t.Fatal("relaunch before 15 s", acts)
	}
	if acts := r.advance(10 * time.Second); len(acts) != 1 || acts[0].Kind != ActionRelaunch {
		t.Fatal(acts)
	}
	r.want("a", StateRelaunching)
	if r.row("a").Attempts != 1 {
		t.Fatal("attempt not counted")
	}
}

func TestDialErrSkipsWait(t *testing.T) {
	r := newRig(t, "a", "b", "c")
	r.toDial("a")
	r.result("a", DialErr)
	r.now = r.now.Add(10 * time.Second)
	acts := r.tick()
	if len(acts) != 1 || acts[0].Kind != ActionRelaunch {
		t.Fatal(acts)
	}
}

func TestPostDialThenJoin(t *testing.T) {
	r := newRig(t, "a", "b", "c")
	r.toRelaunch("a")
	r.result("a", RelaunchOK)
	r.now = r.now.Add(10 * time.Second)
	acts := r.tick()
	if len(acts) != 1 || acts[0].Kind != ActionDial {
		t.Fatal(acts)
	}
	r.result("a", DialOK)
	r.up["a"] = 0
	r.now = r.now.Add(10 * time.Second)
	r.tick()
	r.want("a", StateOK)
}

func TestPostDialThreeTries(t *testing.T) {
	r := newRig(t, "a", "b", "c")
	r.toRelaunch("a")
	r.result("a", RelaunchOK)
	dials := 0
	for i := 0; i < 5; i++ {
		r.now = r.now.Add(10 * time.Second)
		for _, a := range r.tick() {
			if a.Kind == ActionDial {
				dials++
				r.result("a", DialErr)
			}
		}
	}
	if dials != 3 {
		t.Fatalf("post dials = %d, want 3", dials)
	}
	// Join wait is 60 s from the third result, then the attempt ends.
	r.advance(30 * time.Second)
	r.want("a", StateRelaunching)
	r.advance(10 * time.Second)
	r.want("a", StateMissing)
	if got := r.row("a").LastError; got != "host did not rejoin" {
		t.Fatal(got)
	}
}

func TestJoinWait60(t *testing.T) {
	r := newRig(t, "a", "b", "c")
	r.toRelaunch("a")
	r.result("a", RelaunchOK)
	r.now = r.now.Add(10 * time.Second)
	r.tick()
	r.result("a", DialOK)
	r.advance(50 * time.Second)
	r.want("a", StateRelaunching)
	r.advance(10 * time.Second)
	r.want("a", StateMissing)
}

func TestRelaunchErrBackoffAndMax(t *testing.T) {
	r := newRig(t, "a", "b", "c")
	r.toDial("a")
	r.result("a", DialErr)
	waits := []time.Duration{30, 60, 120, 240, 480}
	for i := 0; i < 5; i++ {
		r.now = r.now.Add(10 * time.Second)
		acts := r.tick()
		if len(acts) != 1 || acts[0].Kind != ActionRelaunch {
			t.Fatalf("attempt %d: %+v", i, acts)
		}
		r.result("a", RelaunchErr)
		if i == 4 {
			break
		}
		w := waits[i] * time.Second
		// Nothing during the backoff, a dial right after it.
		if acts := r.advance(w - 10*time.Second); len(acts) != 0 {
			t.Fatalf("attempt %d acted in backoff: %+v", i, acts)
		}
		r.now = r.now.Add(10 * time.Second)
		acts = r.tick()
		if len(acts) != 1 || acts[0].Kind != ActionDial {
			t.Fatalf("attempt %d after backoff: %+v", i, acts)
		}
		r.result("a", DialErr)
	}
	r.want("a", StateFailed)
	if r.row("a").Attempts != 5 {
		t.Fatal(r.row("a"))
	}
	if acts := r.advance(time.Hour); len(acts) != 0 {
		t.Fatal("acted when failed", acts)
	}
}

func TestRetryLeavesFailed(t *testing.T) {
	r := newRig(t, "a", "b", "c")
	r.toRelaunch("a")
	r.m.cfg.MaxAttempts = 1
	r.result("a", RelaunchErr)
	r.want("a", StateFailed)
	if r.m.Retry(r.now, "nope") || !r.m.Retry(r.now, "a") {
		t.Fatal("retry result wrong")
	}
	if r.m.Retry(r.now, "a") { // no longer failed
		t.Fatal("retry on non-failed host")
	}
	row := r.row("a")
	if row.State != StateMissing || row.Attempts != 0 || row.LastError != "" || r.m.hosts["a"].tries != 0 {
		t.Fatal(row)
	}
	r.now = r.now.Add(10 * time.Second)
	if acts := r.tick(); len(acts) != 1 || acts[0].Kind != ActionDial {
		t.Fatal("no dial after retry", acts)
	}
}

func TestRetryClearsHourCap(t *testing.T) {
	r := newRig(t, "a", "b", "c")
	r.m.cfg.HourCap = 1
	r.m.cfg.MaxAttempts = 99
	r.toRelaunch("a")
	r.result("a", RelaunchErr)
	r.advance(40 * time.Second)
	r.result("a", DialErr)
	r.advance(10 * time.Second)
	r.want("a", StateFailed)
	r.m.Retry(r.now, "a")
	r.advance(10 * time.Second)
	r.result("a", DialErr)
	if acts := r.advance(10 * time.Second); len(acts) != 1 || acts[0].Kind != ActionRelaunch {
		t.Fatal("cap not cleared", acts)
	}
}

func TestRecoveryFailed(t *testing.T) {
	r := newRig(t, "a", "b", "c")
	r.toRelaunch("a")
	r.result("a", RelaunchRecoveryFailed)
	r.want("a", StateFailedRecovery)
	if acts := r.advance(time.Hour); len(acts) != 0 {
		t.Fatal(acts)
	}
	if !r.m.Retry(r.now, "a") {
		t.Fatal("retry")
	}
	r.want("a", StateMissing)
}

func TestUnreachableAlive(t *testing.T) {
	r := newRig(t, "a", "b", "c")
	r.toRelaunch("a")
	r.result("a", RelaunchAlive)
	r.want("a", StateUnreachableAlive)
	row := r.row("a")
	if row.Attempts != 0 || row.LastError == "" {
		t.Fatal(row)
	}
	// Dials again after the backoff, never relaunches by itself in 1 min.
	if acts := r.advance(20 * time.Second); len(acts) != 0 {
		t.Fatal(acts)
	}
	acts := r.advance(20 * time.Second)
	if len(acts) != 1 || acts[0].Kind != ActionDial {
		t.Fatal(acts)
	}
	// The hour cap list lost the entry, so many alive rounds never fail.
	if len(r.m.hosts["a"].relaunches) != 0 {
		t.Fatal("alive result kept a relaunch record")
	}
	// Host comes back.
	r.up["a"] = 0
	r.advance(10 * time.Second)
	r.want("a", StateOK)
}

func TestHourCap(t *testing.T) {
	r := newRig(t, "a", "b", "c")
	r.m.cfg.MaxAttempts = 100
	r.m.cfg.Backoff = []time.Duration{10 * time.Second}
	r.toDial("a")
	n := 0
	for i := 0; i < 40 && r.row("a").State != StateFailed; i++ {
		r.result("a", DialErr)
		r.now = r.now.Add(10 * time.Second)
		for _, a := range r.tick() {
			if a.Kind == ActionRelaunch {
				n++
				r.result("a", RelaunchErr)
			}
		}
		r.now = r.now.Add(10 * time.Second)
		r.tick()
	}
	if n != 10 {
		t.Fatalf("relaunches before cap = %d, want 10", n)
	}
	r.want("a", StateFailed)
	if r.row("a").LastError != "relaunch cap reached" {
		t.Fatal(r.row("a"))
	}
}

func TestHourCapWindowSlides(t *testing.T) {
	r := newRig(t, "a", "b", "c")
	r.toDial("a")
	hs := r.m.hosts["a"]
	r.m.cfg.HourCap = 2
	hs.relaunches = []time.Time{r.now.Add(-61 * time.Minute), r.now.Add(-30 * time.Minute)}
	r.result("a", DialErr)
	r.now = r.now.Add(10 * time.Second)
	if acts := r.tick(); len(acts) != 1 || acts[0].Kind != ActionRelaunch {
		t.Fatal("old entry counted", acts)
	}
	if len(hs.relaunches) != 2 {
		t.Fatal(hs.relaunches)
	}
}

func TestResetAfterTenMinutesUp(t *testing.T) {
	r := newRig(t, "a", "b", "c")
	r.toRelaunch("a")
	r.result("a", RelaunchErr)
	r.up["a"] = 0
	r.tick()
	if r.row("a").Attempts != 1 {
		t.Fatal("reset too early")
	}
	r.advance(9*time.Minute + 50*time.Second)
	if r.row("a").Attempts != 1 {
		t.Fatal("reset before 10 min")
	}
	r.advance(10 * time.Second)
	if r.row("a").Attempts != 0 || r.m.hosts["a"].tries != 0 {
		t.Fatal("no reset after 10 min", r.row("a"))
	}
}

func TestFlapKeepsCounters(t *testing.T) {
	r := newRig(t, "a", "b", "c")
	r.toRelaunch("a")
	r.result("a", RelaunchOK)
	r.up["a"] = 0
	r.advance(2 * time.Minute) // up, then down again
	delete(r.up, "a")
	r.advance(20 * time.Second)
	if r.row("a").Attempts != 1 {
		t.Fatal(r.row("a"))
	}
	// the fall counts as a failed attempt: the backoff starts
	if hs := r.m.hosts["a"]; hs.tries != 1 || hs.nextAt.IsZero() {
		t.Fatalf("tries %d, nextAt %v", hs.tries, hs.nextAt)
	}
}

func TestFlapperFailsAfterMaxAttempts(t *testing.T) {
	r := newRig(t, "a", "b", "c")
	r.tick()
	delete(r.up, "a")
	n := 0
	var last time.Time
	var gaps []time.Duration
	for i := 0; i < 200 && r.row("a").State != StateFailed; i++ {
		r.now = r.now.Add(10 * time.Second)
		for _, a := range r.tick() {
			switch a.Kind {
			case ActionDial:
				r.result("a", DialErr)
			case ActionRelaunch:
				if !last.IsZero() {
					gaps = append(gaps, r.now.Sub(last))
				}
				last = r.now
				n++
				r.result("a", RelaunchOK)
				r.up["a"] = 0 // joins, then falls 2 minutes later
			}
		}
		if _, up := r.up["a"]; up && r.now.Sub(last) >= 2*time.Minute {
			delete(r.up, "a")
		}
	}
	r.want("a", StateFailed)
	if n != 5 {
		t.Fatalf("relaunches = %d, want 5", n)
	}
	for i := 1; i < len(gaps); i++ {
		if gaps[i] <= gaps[i-1] {
			t.Fatalf("backoff does not grow: %v", gaps)
		}
	}
	if e := r.row("a").LastError; e != "host fell again after relaunch" {
		t.Fatal(e)
	}
}

func TestUnmappedAndPaused(t *testing.T) {
	r := newRig(t, "a", "b", "c")
	r.hosts[0].MeshName = ""
	r.hosts[1].Paused = true
	delete(r.up, "b")
	if acts := r.advance(10 * time.Minute); len(acts) != 0 {
		t.Fatal(acts)
	}
	r.want("a", StateUnmapped)
	r.want("b", StatePaused)
	// Resume: the grace starts again.
	r.hosts[1].Paused = false
	r.now = r.now.Add(10 * time.Second)
	r.tick()
	r.want("b", StateMissing)
	if acts := r.advance(20 * time.Second); len(acts) != 0 {
		t.Fatal("no grace after resume", acts)
	}
	if acts := r.advance(10 * time.Second); len(acts) != 1 {
		t.Fatal(acts)
	}
}

func TestPauseStopsAttempt(t *testing.T) {
	r := newRig(t, "a", "b", "c")
	r.toDial("a")
	r.hosts[0].Paused = true
	r.now = r.now.Add(10 * time.Second)
	r.tick()
	r.want("a", StatePaused)
	r.result("a", DialOK) // stale result is ignored
	if r.m.hosts["a"].phase != phNone {
		t.Fatal("stale result moved the host")
	}
	if r.m.active() != 0 {
		t.Fatal("paused host holds a slot")
	}
}

func TestRejoinedEmpty(t *testing.T) {
	r := newRig(t, "a", "b", "c")
	r.hosts[0].VMCount = 3
	r.toDial("a")
	r.up["a"] = 1
	r.advance(10 * time.Second)
	r.want("a", StateRejoinedEmpty)
	// Stays while short.
	r.advance(10 * time.Second)
	r.want("a", StateRejoinedEmpty)
	r.up["a"] = 3
	r.advance(10 * time.Second)
	r.want("a", StateOK)

	// A host with no VM count to expect leaves the warning at 0 VMs.
	r.hosts[0].VMCount = 3
	delete(r.up, "a")
	r.advance(60 * time.Second)
	r.up["a"] = 1
	r.advance(10 * time.Second)
	r.want("a", StateRejoinedEmpty)
	r.hosts[0].VMCount = 0
	r.up["a"] = 0
	r.advance(10 * time.Second)
	r.want("a", StateOK)
}

func TestRejoinCounts(t *testing.T) {
	cases := []struct {
		name    string
		stored  int
		seen    int
		wasDown bool
		want    State
	}{
		{"full", 3, 3, true, StateOK},
		{"more", 3, 5, true, StateOK},
		{"short", 3, 2, true, StateRejoinedEmpty},
		{"unknown", 3, -1, true, StateOK},
		{"none stored", 0, 0, true, StateOK},
		{"never down", 3, 1, false, StateOK},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, "a", "b", "c")
			r.hosts[0].VMCount = c.stored
			r.tick()
			if c.wasDown {
				delete(r.up, "a")
				r.advance(10 * time.Second)
			}
			r.up["a"] = c.seen
			r.advance(10 * time.Second)
			r.want("a", c.want)
		})
	}
}

func TestMaxActive(t *testing.T) {
	r := newRig(t, "a", "b", "c", "d", "e", "f")
	r.tick()
	delete(r.up, "a")
	delete(r.up, "b")
	delete(r.up, "c")
	acts := r.advance(40 * time.Second)
	if len(acts) != 2 || acts[0].Host != "a" || acts[1].Host != "b" {
		t.Fatalf("acts = %+v", acts)
	}
	r.want("c", StateMissing)
	if acts := r.advance(30 * time.Second); len(acts) != 0 {
		t.Fatalf("third host acted: %+v", acts)
	}
	// a ends its attempt: its slot goes to c.
	r.result("a", DialErr)
	r.advance(10 * time.Second)
	r.result("a", RelaunchErr)
	acts = r.advance(10 * time.Second)
	if len(acts) != 1 || acts[0].Host != "c" || acts[0].Kind != ActionDial {
		t.Fatalf("acts = %+v", acts)
	}
}

func TestPartitionGuard(t *testing.T) {
	r := newRig(t, "a", "b", "c")
	r.toDial("a")
	r.result("a", DialErr)
	delete(r.up, "b") // 2 of 3 absent
	r.now = r.now.Add(10 * time.Second)
	acts := r.tick()
	for _, a := range acts {
		if a.Kind == ActionRelaunch {
			t.Fatal("relaunch under partition")
		}
	}
	if r.row("a").LastError != "partition suspected" {
		t.Fatal(r.row("a"))
	}
	// The slot is free while the partition lasts.
	if r.m.hosts["a"].phase != phNone {
		t.Fatalf("a keeps its slot: phase %v", r.m.hosts["a"].phase)
	}
	r.want("a", StateMissing)
	if got, want := r.m.hosts["a"].nextAt, r.now.Add(30*time.Second); !got.Equal(want) {
		t.Fatalf("nextAt = %v, want %v", got, want)
	}
	logged := 0
	for _, l := range r.logs {
		if strings.Contains(l, "partition suspected") {
			logged++
		}
	}
	r.advance(30 * time.Second)
	for _, l := range r.logs {
		if strings.Contains(l, "partition suspected") {
			logged--
		}
	}
	if logged != 0 {
		t.Fatal("partition log repeats every tick")
	}
	if logged = len(r.logs); logged == 0 {
		t.Fatal("no log")
	}
	// Partition over: a dials again after its backoff, then relaunches.
	r.up["b"] = 0
	if r.m.hosts["a"].phase != phDialPending {
		t.Fatal("a did not dial again")
	}
	r.result("a", DialErr)
	r.now = r.now.Add(10 * time.Second)
	acts = r.tick()
	if len(acts) != 1 || acts[0].Kind != ActionRelaunch || acts[0].Host != "a" {
		t.Fatal(acts)
	}
	// the partition round counted as an attempt, the relaunch is the second
	if got := r.row("a"); got.LastError != "" || got.Attempts != 2 {
		t.Fatalf("%+v", got)
	}
}

// A double crash looks like a partition. It must end in failed, where Retry
// applies, and not repeat for ever.
func TestPartitionEndsInFailed(t *testing.T) {
	r := newRig(t, "a", "b")
	r.tick()
	delete(r.up, "a")
	delete(r.up, "b")
	for i := 0; i < 400 && r.row("a").State != StateFailed; i++ {
		r.now = r.now.Add(10 * time.Second)
		for _, a := range r.tick() {
			if a.Kind == ActionRelaunch {
				t.Fatal("relaunch under partition")
			}
			r.result(a.Host, DialErr)
		}
	}
	r.want("a", StateFailed)
	if got := r.row("a"); got.LastError != "partition suspected" || got.Attempts != DefaultConfig().MaxAttempts {
		t.Fatalf("%+v", got)
	}
	// after retry the guard does not hold the host back: it dials, then
	// relaunches although b is still absent
	if !r.m.Retry(r.now, "a") {
		t.Fatal("retry refused")
	}
	r.want("a", StateMissing)
	relaunched := false
	for i := 0; i < 20 && !relaunched; i++ {
		r.now = r.now.Add(10 * time.Second)
		for _, a := range r.tick() {
			if a.Host == "a" && a.Kind == ActionRelaunch {
				relaunched = true
			} else if a.Host == "a" {
				r.result("a", DialErr)
			}
		}
	}
	if !relaunched {
		t.Fatal("retry did not lift the partition guard")
	}
	// b was not retried: the guard still holds it back
	for _, a := range r.advance(2 * time.Minute) {
		if a.Host == "b" && a.Kind == ActionRelaunch {
			t.Fatal("guard lifted for b")
		}
	}

	// once a host is seen, the guard holds it back again
	r.up["a"] = 0
	r.advance(10 * time.Second)
	if r.m.hosts["a"].noGuard {
		t.Fatal("guard stays off after the host came back")
	}
}

func TestReset(t *testing.T) {
	r := newRig(t, "a", "b")
	r.toDial("a")
	r.m.Reset()
	if rows := r.m.Status(); len(rows) != 0 {
		t.Fatal(rows)
	}
	// a stale result is dropped, and the host starts again with new timers
	r.result("a", DialErr)
	r.tick()
	if got := r.row("a"); got.State != StateMissing || got.Attempts != 0 {
		t.Fatalf("%+v", got)
	}
	if acts := r.advance(10 * time.Second); len(acts) != 0 {
		t.Fatal("acted before the grace time", acts)
	}
}

func TestOKClearsLastError(t *testing.T) {
	r := newRig(t, "a", "b")
	r.toDial("a")
	r.result("a", DialErr)
	if r.row("a").LastError != "e" {
		t.Fatal(r.row("a"))
	}
	r.up["a"] = 0
	r.advance(10 * time.Second)
	if got := r.row("a"); got.State != StateOK || got.LastError != "" {
		t.Fatalf("%+v", got)
	}
}

func TestPartitionBoundary(t *testing.T) {
	// Exactly half absent is not a partition.
	r := newRig(t, "a", "b")
	r.toDial("a")
	r.result("a", DialErr)
	r.now = r.now.Add(10 * time.Second)
	if acts := r.tick(); len(acts) != 1 || acts[0].Kind != ActionRelaunch {
		t.Fatal(acts)
	}
}

func TestPartitionIgnoresPausedAndUnmapped(t *testing.T) {
	r := newRig(t, "a", "b", "c", "d")
	r.hosts[2].Paused = true
	r.hosts[3].MeshName = ""
	delete(r.up, "c")
	delete(r.up, "d")
	r.toDial("a")
	r.result("a", DialErr)
	r.now = r.now.Add(10 * time.Second)
	// eligible a and b, one absent: not a partition.
	if acts := r.tick(); len(acts) != 1 || acts[0].Kind != ActionRelaunch {
		t.Fatal(acts)
	}
}

func TestSingleHostNoPartition(t *testing.T) {
	r := newRig(t, "a")
	r.toDial("a")
	r.result("a", DialErr)
	r.now = r.now.Add(10 * time.Second)
	if acts := r.tick(); len(acts) != 1 {
		t.Fatal(acts)
	}
}

func TestHostRemovedFromList(t *testing.T) {
	r := newRig(t, "a", "b")
	r.tick()
	r.hosts = r.hosts[:1]
	r.tick()
	if rows := r.m.Status(); len(rows) != 1 || rows[0].Host != "a" {
		t.Fatal(rows)
	}
	r.result("b", DialOK) // unknown host: ignored
	if r.m.Retry(r.now, "b") {
		t.Fatal("retry on removed host")
	}
}

func TestStaleResultsIgnored(t *testing.T) {
	r := newRig(t, "a", "b", "c")
	r.result("a", RelaunchOK) // idle host
	r.tick()
	if r.m.hosts["a"].phase != phNone {
		t.Fatal("moved by stale result")
	}
	r.toDial("a")
	r.result("a", RelaunchErr) // wrong kind for a pending dial
	if r.m.hosts["a"].phase != phDialPending {
		t.Fatal("wrong kind accepted")
	}
	r.result("a", DialOK)
	r.result("a", DialOK) // second dial result
	if r.m.hosts["a"].phase != phDialWait {
		t.Fatal(r.m.hosts["a"].phase)
	}
}

func TestStatusJSON(t *testing.T) {
	r := newRig(t, "a", "b", "c")
	r.hosts[0].Source = SourceDeploy
	r.toDial("a")
	data, err := json.Marshal(r.m.Status())
	if err != nil {
		t.Fatal(err)
	}
	var rows []Row
	if err := json.Unmarshal(data, &rows); err != nil {
		t.Fatal(err)
	}
	if rows[0] != r.m.Status()[0] || rows[0].Source != SourceDeploy || rows[0].State != StateDialing {
		t.Fatal(rows[0])
	}
	// Zero times are left out.
	if strings.Contains(string(data), `"host":"b","state":"ok","missing_since"`) {
		t.Fatal("zero time in json:", string(data))
	}
	for _, key := range []string{"host", "state", "missing_since", "attempts", "last_attempt", "source"} {
		if !strings.Contains(string(data), `"`+key+`"`) {
			t.Fatalf("no key %s in %s", key, data)
		}
	}
}

func TestNilLogf(t *testing.T) {
	m := New(DefaultConfig())
	m.Tick(t0, []Host{{SSHName: "a", MeshName: "a"}}, nil)
}

func TestConcurrent(t *testing.T) {
	r := newRig(t, "a", "b", "c")
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				r.m.Tick(t0.Add(time.Duration(j)*time.Minute), r.hosts, map[string]int{"a": 0})
				r.m.Result(t0, "b", Result{Kind: DialOK, Seq: 1})
				r.m.Retry(t0, "c")
				r.m.Status()
			}
		}()
	}
	wg.Wait()
}

func TestBackoffCap(t *testing.T) {
	m := New(DefaultConfig())
	for n, want := range map[int]time.Duration{1: 30, 2: 60, 3: 120, 4: 240, 5: 480, 6: 480, 99: 480} {
		if got := m.backoff(n); got != want*time.Second {
			t.Fatalf("backoff(%d) = %v", n, got)
		}
	}
}

func TestPendingTimeout(t *testing.T) {
	// A dial with no result fails after PendingTimeout and frees the slot.
	r := newRig(t, "a", "b")
	r.toDial("a")
	r.advance(r.m.cfg.PendingTimeout - 10*time.Second)
	if r.m.hosts["a"].phase != phDialPending {
		t.Fatal("timed out early")
	}
	r.advance(10 * time.Second)
	if r.m.hosts["a"].phase != phDialWait || r.row("a").LastError != "no result" {
		t.Fatalf("%+v", r.row("a"))
	}

	// A relaunch with no result counts as RelaunchErr: backoff.
	r = newRig(t, "a", "b")
	r.toRelaunch("a")
	r.advance(r.m.cfg.PendingTimeout - 10*time.Second)
	r.want("a", StateRelaunching)
	r.advance(10 * time.Second)
	r.want("a", StateMissing)
	if got := r.row("a"); got.LastError != "no result" || r.m.active() != 0 {
		t.Fatalf("%+v", got)
	}

	// A post-relaunch dial with no result counts as DialErr.
	r = newRig(t, "a", "b")
	r.toRelaunch("a")
	r.result("a", RelaunchOK)
	acts := r.advance(10 * time.Second)
	if len(acts) != 1 || acts[0].Kind != ActionDial {
		t.Fatal(acts)
	}
	if r.m.hosts["a"].phase != phPostDialPending {
		t.Fatal(r.m.hosts["a"].phase)
	}
	r.advance(r.m.cfg.PendingTimeout)
	if r.m.hosts["a"].phase == phPostDialPending {
		t.Fatal("post dial still pending")
	}
}

func TestStaleResultIgnored(t *testing.T) {
	r := newRig(t, "a", "b")
	r.toDial("a")
	old := r.seq["a"]
	// Pause and resume: a new dial gets a new seq.
	r.hosts[0].Paused = true
	r.tick()
	r.hosts[0].Paused = false
	acts := r.advance(60 * time.Second)
	if len(acts) == 0 || acts[0].Kind != ActionDial || acts[0].Seq == old {
		t.Fatalf("%+v old %d", acts, old)
	}
	r.m.Result(r.now, "a", Result{Kind: DialOK, Seq: old})
	if r.m.hosts["a"].phase != phDialPending {
		t.Fatal("stale result applied")
	}
	r.result("a", DialOK)
	if r.m.hosts["a"].phase != phDialWait {
		t.Fatal("good result ignored")
	}
}

func TestStaleRelaunchAliveUndoesCount(t *testing.T) {
	r := newRig(t, "a", "b")
	r.toRelaunch("a")
	seq := r.seq["a"]
	if r.row("a").Attempts != 1 {
		t.Fatal(r.row("a"))
	}
	r.up["a"] = 0 // the host rejoins before the result comes
	r.advance(10 * time.Second)
	r.m.Result(r.now, "a", Result{Kind: RelaunchAlive, Seq: seq})
	if got := r.row("a"); got.Attempts != 0 || len(r.m.hosts["a"].relaunches) != 0 {
		t.Fatalf("%+v", got)
	}
	// The same result twice does not undo twice.
	r.m.hosts["a"].attempts = 2
	r.m.hosts["a"].relaunches = []time.Time{t0, t0}
	r.m.Result(r.now, "a", Result{Kind: RelaunchAlive, Seq: seq})
	if r.row("a").Attempts != 2 {
		t.Fatal("undone twice")
	}
}

func TestResultErrIsShortAndNotLogged(t *testing.T) {
	r := newRig(t, "a", "b")
	var dbg []string
	r.m.Debugf = func(f string, a ...any) { dbg = append(dbg, f) }
	r.toRelaunch("a")
	secret := "Permission denied (publickey).\nsecret second line"
	r.m.Result(r.now, "a", Result{Kind: RelaunchErr, Err: secret, Seq: r.seq["a"]})
	if got := r.row("a").LastError; got != "Permission denied (publickey)." {
		t.Fatal(got)
	}
	for _, l := range r.logs {
		if strings.Contains(l, "denied") || strings.Contains(l, "secret") {
			t.Fatal(l)
		}
	}
	if len(dbg) == 0 {
		t.Fatal("no debug line")
	}

	r = newRig(t, "a", "b")
	r.toRelaunch("a")
	long := strings.Repeat("x", 300)
	r.m.Result(r.now, "a", Result{Kind: RelaunchErr, Err: long, Seq: r.seq["a"]})
	if got := r.row("a").LastError; len(got) != 120 {
		t.Fatal(len(got))
	}
	if short("  \n") != "" || short("é") != "é" {
		t.Fatal("short")
	}
}

func TestRejoinedEmptyUnknownCountStays(t *testing.T) {
	r := newRig(t, "a", "b")
	r.hosts[0].VMCount = 3
	r.toDial("a")
	r.up["a"] = 1
	r.advance(10 * time.Second)
	r.want("a", StateRejoinedEmpty)
	r.up["a"] = -1
	r.advance(10 * time.Second)
	r.want("a", StateRejoinedEmpty)
	r.up["a"] = 3
	r.advance(10 * time.Second)
	r.want("a", StateOK)

	// A host with no VM count to expect leaves the warning at 0 VMs.
	r.hosts[0].VMCount = 3
	delete(r.up, "a")
	r.advance(60 * time.Second)
	r.up["a"] = 1
	r.advance(10 * time.Second)
	r.want("a", StateRejoinedEmpty)
	r.hosts[0].VMCount = 0
	r.up["a"] = 0
	r.advance(10 * time.Second)
	r.want("a", StateOK)
}

func TestSettledRelaunchIsNotUndone(t *testing.T) {
	for _, k := range []ResultKind{RelaunchOK, RelaunchErr, RelaunchRecoveryFailed} {
		r := newRig(t, "a", "b")
		r.toRelaunch("a")
		seq := r.seq["a"]
		r.result("a", k)
		before := r.row("a").Attempts
		r.m.Result(r.now, "a", Result{Kind: RelaunchAlive, Seq: seq})
		if got := r.row("a").Attempts; got != before || before != 1 {
			t.Errorf("kind %v: attempts %d, was %d", k, got, before)
		}
	}
}

func TestStaleAliveAfterCountReset(t *testing.T) {
	r := newRig(t, "a", "b")
	r.toRelaunch("a")
	seq := r.seq["a"]
	r.up["a"] = 0
	r.advance(r.m.cfg.ResetUp + 10*time.Second) // up long: counters reset
	if r.row("a").Attempts != 0 {
		t.Fatal(r.row("a"))
	}
	r.m.Result(r.now, "a", Result{Kind: RelaunchAlive, Seq: seq})
	if got := r.row("a").Attempts; got != 0 {
		t.Fatalf("attempts = %d", got)
	}
}

// backWithUnknownCount takes a down and brings it back with count unknown.
func backWithUnknownCount(r *rig, stored int) {
	r.hosts[0].VMCount = stored
	r.tick()
	delete(r.up, "a")
	r.advance(40 * time.Second)
	r.up["a"] = -1
	r.advance(10 * time.Second)
}

func TestVMsAfterRejoin(t *testing.T) {
	cases := []struct {
		name     string
		stored   int
		vms      int
		want     State
		wantNeed bool
	}{
		{"fewer", 3, 1, StateRejoinedEmpty, true},
		{"same", 3, 3, StateOK, false},
		{"more", 3, 4, StateOK, false},
		{"none stored", 0, 0, StateOK, false},
		{"zero of some", 2, 0, StateRejoinedEmpty, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, "a")
			backWithUnknownCount(r, c.stored)
			if got := r.m.NeedVMs(); len(got) != 1 || got[0] != "a" {
				t.Fatalf("need %v", got)
			}
			s, first := r.m.VMs("a", c.vms)
			if s != c.want || !first {
				t.Fatalf("got %s %v", s, first)
			}
			r.want("a", c.want)
			if need := len(r.m.NeedVMs()) == 1; need != c.wantNeed {
				t.Errorf("need = %v", need)
			}
			// a second count is never the first
			if _, first := r.m.VMs("a", c.vms); first {
				t.Error("first twice")
			}
		})
	}
}

func TestVMsClearsRejoinedEmpty(t *testing.T) {
	r := newRig(t, "a")
	backWithUnknownCount(r, 3)
	r.m.VMs("a", 1)
	r.logs = nil
	if s, _ := r.m.VMs("a", 2); s != StateRejoinedEmpty {
		t.Error(s)
	}
	if s, first := r.m.VMs("a", 3); s != StateOK || first {
		t.Error(s, first)
	}
	if len(r.logs) != 1 || !strings.Contains(r.logs[0], "VMs again") {
		t.Error(r.logs)
	}
}

func TestVMsIgnored(t *testing.T) {
	r := newRig(t, "a")
	if s, first := r.m.VMs("zz", 1); s != "" || first {
		t.Error("unknown host", s, first)
	}
	backWithUnknownCount(r, 3)
	// an unknown count changes nothing and keeps the check pending
	if s, first := r.m.VMs("a", -1); s != StateOK || first || len(r.m.NeedVMs()) != 1 {
		t.Error(s, first)
	}
	// a host that never left needs no check, and a low count is no warning
	r2 := newRig(t, "a")
	r2.hosts[0].VMCount = 3
	r2.tick()
	if len(r2.m.NeedVMs()) != 0 {
		t.Error("need without a rejoin")
	}
	if s, first := r2.m.VMs("a", 1); s != StateOK || first {
		t.Error(s, first)
	}
}

func TestVMsKnownCountAtRejoinNeedsNoCheck(t *testing.T) {
	r := newRig(t, "a")
	r.hosts[0].VMCount = 3
	r.tick()
	delete(r.up, "a")
	r.advance(40 * time.Second)
	r.up["a"] = 3
	r.advance(10 * time.Second)
	if len(r.m.NeedVMs()) != 0 {
		t.Error("check pending")
	}
	if s, first := r.m.VMs("a", 1); s != StateOK || first {
		t.Error(s, first)
	}
}

func TestVMsPendingUntilHostLeavesAgain(t *testing.T) {
	r := newRig(t, "a")
	backWithUnknownCount(r, 3)
	delete(r.up, "a")
	r.advance(10 * time.Second)
	if len(r.m.NeedVMs()) != 0 {
		t.Error("missing host needs a count")
	}
	if s, first := r.m.VMs("a", 0); s != StateMissing || first {
		t.Error(s, first)
	}
}

func TestVMsKnownZeroCountNeedsNoCheck(t *testing.T) {
	r := newRig(t, "a")
	r.tick()
	delete(r.up, "a")
	r.advance(40 * time.Second)
	r.up["a"] = 0
	r.advance(10 * time.Second)
	if len(r.m.NeedVMs()) != 0 {
		t.Error("check pending for a known zero count")
	}
}
