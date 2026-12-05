package meshheal

import (
	"strings"
	"sync"
	"time"
)

// State is the heal state of one host.
type State string

// Host states.
const (
	StateOK               State = "ok"
	StateMissing          State = "missing"
	StateDialing          State = "dialing"
	StateRelaunching      State = "relaunching"
	StateFailed           State = "failed"
	StateFailedRecovery   State = "failed-recovery"
	StateUnreachableAlive State = "unreachable-alive"
	StateUnmapped         State = "unmapped"
	StatePaused           State = "paused"
	StateRejoinedEmpty    State = "rejoined-empty"
)

// ActionKind is what the caller must do.
type ActionKind string

// Action kinds.
const (
	ActionDial     ActionKind = "dial"
	ActionRelaunch ActionKind = "relaunch"
)

// Action asks the caller to run one step for a host. The caller reports the
// outcome with Machine.Result.
type Action struct {
	Host     string // ssh name
	MeshName string
	Kind     ActionKind
	Seq      uint64 // id to echo in Result.Seq
}

// ResultKind is the outcome of an action.
type ResultKind int

// Result kinds.
const (
	// DialOK: mesh dial returned without error.
	DialOK ResultKind = iota
	// DialErr: mesh dial failed.
	DialErr
	// RelaunchOK: the peer was started.
	RelaunchOK
	// RelaunchAlive: the liveness check found a live minimega. Nothing was
	// started.
	RelaunchAlive
	// RelaunchErr: the relaunch failed (for example ssh failed).
	RelaunchErr
	// RelaunchRecoveryFailed: the peer log shows "recovery failed".
	RelaunchRecoveryFailed
)

// Result is the outcome of an action.
type Result struct {
	Kind ResultKind
	Err  string // detail, kept short in Status and never logged above debug
	Seq  uint64 // Seq of the Action this answers
}

// Config holds the timings and caps. Use DefaultConfig.
type Config struct {
	Grace         time.Duration   // absent time before the first action
	Quiet         time.Duration   // no action this soon after last seen
	DialWait      time.Duration   // wait after a good dial
	JoinWait      time.Duration   // wait for the peer after a relaunch
	Backoff       []time.Duration // wait between attempts, last one repeats
	MaxAttempts   int             // relaunch attempts before failed
	HourCap       int             // relaunches per host per hour
	ResetUp       time.Duration   // up time that resets the counters
	MaxActive     int             // hosts acting at once
	PostDialTries int             // dials after a relaunch

	// PendingTimeout is how long an action may stay unanswered. After it,
	// the machine treats the action as failed ("no result").
	PendingTimeout time.Duration
}

// DefaultConfig returns the design values. The caller ticks every 10 s.
//
// A host that rejoins after a relaunch and falls again before ResetUp keeps
// its attempt count, and the fall counts as a failed attempt. A flapper so
// gets a growing backoff and ends in failed after MaxAttempts. HourCap is a
// second limit for hosts whose counters reset.
func DefaultConfig() Config {
	return Config{
		Grace:         30 * time.Second,
		Quiet:         30 * time.Second,
		DialWait:      15 * time.Second,
		JoinWait:      60 * time.Second,
		Backoff:       []time.Duration{30 * time.Second, 60 * time.Second, 120 * time.Second, 240 * time.Second, 480 * time.Second},
		MaxAttempts:   5,
		HourCap:       10,
		ResetUp:       10 * time.Minute,
		MaxActive:     2,
		PostDialTries: 3,

		PendingTimeout: 5 * time.Minute,
	}
}

// Reset forgets every host. Heal calls it when it goes off, so the next start
// begins with new timers.
func (m *Machine) Reset() {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.hosts = map[string]*hostState{}
	m.order = nil
}

// Row is one line of the status table.
type Row struct {
	Host         string    `json:"host"`
	State        State     `json:"state"`
	MissingSince time.Time `json:"missing_since,omitzero"`
	Attempts     int       `json:"attempts"`
	LastAttempt  time.Time `json:"last_attempt,omitzero"`
	LastError    string    `json:"last_error,omitempty"`
	Source       string    `json:"source"`
}

type phase int

const (
	phNone            phase = iota // idle or in backoff
	phDialPending                  // dial action out
	phDialWait                     // wait until `until`, then relaunch
	phRelaunchPending              // relaunch action out
	phPostDialNeed                 // emit a post-relaunch dial
	phPostDialPending              // post-relaunch dial out
	phJoinWait                     // wait until `until` for the peer
)

type hostState struct {
	host         Host
	state        State
	phase        phase
	absent       bool
	missingSince time.Time
	lastSeen     time.Time
	upSince      time.Time
	nextAt       time.Time
	until        time.Time
	lastAttempt  time.Time
	lastError    string
	attempts     int // relaunches since the last reset
	tries        int // finished attempts, picks the backoff
	postTries    int
	relaunches   []time.Time
	seq          uint64 // id of the last action sent
	relaunchOpen bool   // the count of relaunch relaunchSeq is not settled
	relaunchSeq  uint64
	pendUntil    time.Time // a pending action is a failure after this
	verify       bool      // back from down, VM count not checked yet
	noGuard      bool      // Retry ran: the partition guard does not hold this host back
}

// Machine runs one state machine per host. It does no I/O: the caller feeds
// it the clock and the mesh view with Tick, runs the returned actions, and
// reports outcomes with Result. It is safe for concurrent use.
type Machine struct {
	// Logf, when set, gets one line per notable event. It never gets ssh
	// output.
	Logf func(format string, args ...any)

	// Debugf, when set, gets error detail from results.
	Debugf func(format string, args ...any)

	cfg   Config
	mu    sync.Mutex
	hosts map[string]*hostState
	order []string
}

// New returns a Machine.
func New(cfg Config) *Machine {
	return &Machine{cfg: cfg, hosts: map[string]*hostState{}}
}

func (m *Machine) logf(format string, args ...any) {
	if m.Logf != nil {
		m.Logf(format, args...)
	}
}

func (m *Machine) debugf(format string, args ...any) {
	if m.Debugf != nil {
		m.Debugf(format, args...)
	}
}

// short returns the first line of s, at most 120 runes.
func short(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	r := []rune(strings.TrimSpace(s))
	return string(r[:min(len(r), 120)])
}

// Tick moves every host forward. present maps the mesh names seen in the
// mesh to their VM count (-1 when unknown). It returns the actions to run.
func (m *Machine) Tick(now time.Time, hosts []Host, present map[string]int) []Action {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.sync(hosts)
	for _, name := range m.order {
		m.observe(m.hosts[name], now, present)
	}

	var acts []Action
	for _, name := range m.order {
		acts = m.advance(m.hosts[name], now, acts)
	}
	return acts
}

// sync makes the host set equal to hosts.
func (m *Machine) sync(hosts []Host) {
	m.order = m.order[:0]
	keep := map[string]bool{}
	for _, h := range hosts {
		hs := m.hosts[h.SSHName]
		if hs == nil {
			hs = &hostState{state: StateOK}
			m.hosts[h.SSHName] = hs
		}
		hs.host = h
		keep[h.SSHName] = true
		m.order = append(m.order, h.SSHName)
	}
	for name := range m.hosts {
		if !keep[name] {
			delete(m.hosts, name)
		}
	}
}

// observe updates a host from the mesh view.
func (m *Machine) observe(hs *hostState, now time.Time, present map[string]int) {
	hs.absent = false
	switch {
	case hs.host.Paused:
		hs.idle(StatePaused)
		return
	case hs.host.MeshName == "":
		hs.idle(StateUnmapped)
		return
	}

	vms, here := present[hs.host.MeshName]
	if !here {
		hs.absent = true
		hs.upSince = time.Time{}
		switch hs.state {
		case StateOK, StatePaused, StateUnmapped, StateRejoinedEmpty:
			hs.state = StateMissing
		}
		if hs.missingSince.IsZero() {
			hs.missingSince = now
			m.logf("heal: host %s missing", hs.host.SSHName)
			// A fall before ResetUp after a relaunch: the relaunch did
			// not hold, so it counts as a failed attempt.
			if hs.attempts > 0 && hs.state == StateMissing {
				m.attemptFailed(hs, now, "host fell again after relaunch", "")
			}
		}
		return
	}

	// Present.
	hs.noGuard = false
	hs.lastSeen = now
	if hs.upSince.IsZero() {
		hs.upSince = now
	}
	if now.Sub(hs.upSince) >= m.cfg.ResetUp {
		hs.attempts, hs.tries = 0, 0
	}
	wasDown := !hs.missingSince.IsZero()
	downFor := int(now.Sub(hs.missingSince) / time.Second)
	if wasDown {
		hs.verify = vms < 0 // a known count is checked below
	}
	prev := hs.state
	hs.phase = phNone
	hs.nextAt = time.Time{}
	hs.missingSince = time.Time{}
	hs.postTries = 0
	hs.lastError = ""

	switch {
	case prev == StateRejoinedEmpty && vms < max(hs.host.VMCount, 0):
		// Still short of VMs, or the count is unknown: keep the warning.
	case wasDown && hs.host.VMCount > 0 && vms >= 0 && vms < hs.host.VMCount:
		hs.state = StateRejoinedEmpty
		m.logf("heal: %s back with %d of %d VMs", hs.host.SSHName, vms, hs.host.VMCount)
	default:
		hs.state = StateOK
		if wasDown {
			m.logf("heal: %s back after %ds", hs.host.SSHName, downFor)
		}
	}
}

// idle clears the attempt of a host that heal must not touch.
func (hs *hostState) idle(s State) {
	hs.state = s
	hs.phase = phNone
	hs.missingSince = time.Time{}
	hs.upSince = time.Time{}
	hs.nextAt = time.Time{}
}

func (m *Machine) active() int {
	n := 0
	for _, hs := range m.hosts {
		if hs.phase != phNone {
			n++
		}
	}
	return n
}

// partitioned is true when more than half of the hosts heal can act on are
// absent. The guard needs two hosts: with one host there is no majority to
// compare with.
func (m *Machine) partitioned() bool {
	total, absent := 0, 0
	for _, hs := range m.hosts {
		if hs.host.Paused || hs.host.MeshName == "" {
			continue
		}
		total++
		if hs.absent {
			absent++
		}
	}
	return total >= 2 && absent*2 > total
}

// backoff returns the wait after the n-th finished attempt (n >= 1).
func (m *Machine) backoff(n int) time.Duration {
	b := m.cfg.Backoff
	if n > len(b) {
		n = len(b)
	}
	return b[n-1]
}

// advance runs the next step of an absent host.
func (m *Machine) advance(hs *hostState, now time.Time, acts []Action) []Action {
	if !hs.absent {
		return acts
	}
	switch hs.state {
	case StateMissing, StateDialing, StateRelaunching, StateUnreachableAlive:
	default:
		return acts // failed states wait for Retry
	}

	act := func(k ActionKind) []Action {
		hs.seq++
		hs.pendUntil = now.Add(m.cfg.PendingTimeout)
		return append(acts, Action{Host: hs.host.SSHName, MeshName: hs.host.MeshName, Kind: k, Seq: hs.seq})
	}

	// An action that gets no result is a failure, so a lost result cannot
	// hold a slot for ever.
	if hs.pending() && !now.Before(hs.pendUntil) {
		k := DialErr
		if hs.phase == phRelaunchPending {
			k = RelaunchErr
		}
		m.apply(hs, now, Result{Kind: k, Err: "no result", Seq: hs.seq})
		return acts
	}

	switch hs.phase {
	case phNone:
		if now.Before(hs.nextAt) ||
			now.Sub(hs.missingSince) < m.cfg.Grace ||
			(!hs.lastSeen.IsZero() && now.Sub(hs.lastSeen) < m.cfg.Quiet) ||
			m.active() >= m.cfg.MaxActive {
			return acts
		}
		hs.state, hs.phase, hs.lastAttempt = StateDialing, phDialPending, now
		m.logf("heal: host %s missing %ds", hs.host.SSHName, int(now.Sub(hs.missingSince)/time.Second))
		return act(ActionDial)

	case phDialWait:
		if now.Before(hs.until) {
			return acts
		}
		if !hs.noGuard && m.partitioned() {
			if hs.lastError != "partition suspected" {
				m.logf("heal: partition suspected, no relaunch of %s", hs.host.SSHName)
			}
			// The guard is soft: it counts as a failed attempt, so the
			// backoff grows and the host ends in failed, where Retry
			// applies. A double crash is not held back for ever.
			hs.attempts++
			m.attemptFailed(hs, now, "partition suspected", "")
			return acts
		}
		return m.startRelaunch(hs, now, acts)

	case phPostDialNeed:
		hs.phase = phPostDialPending
		hs.postTries++
		return act(ActionDial)

	case phJoinWait:
		if !now.Before(hs.until) {
			m.attemptFailed(hs, now, "host did not rejoin", "")
		}
	}
	return acts
}

func (m *Machine) startRelaunch(hs *hostState, now time.Time, acts []Action) []Action {
	cutoff := now.Add(-time.Hour)
	kept := hs.relaunches[:0]
	for _, t := range hs.relaunches {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	hs.relaunches = kept

	if len(hs.relaunches) >= m.cfg.HourCap {
		m.fail(hs, StateFailed, "relaunch cap reached", "")
		return acts
	}
	hs.relaunches = append(hs.relaunches, now)
	hs.attempts++
	hs.lastError = ""
	hs.state, hs.phase = StateRelaunching, phRelaunchPending
	hs.seq++
	hs.relaunchOpen, hs.relaunchSeq = true, hs.seq
	hs.pendUntil = now.Add(m.cfg.PendingTimeout)
	m.logf("heal: relaunch %s attempt %d/%d", hs.host.SSHName, hs.attempts, m.cfg.MaxAttempts)
	return append(acts, Action{Host: hs.host.SSHName, MeshName: hs.host.MeshName, Kind: ActionRelaunch, Seq: hs.seq})
}

// pending reports whether an action of this host waits for a result.
func (hs *hostState) pending() bool {
	return hs.phase == phDialPending || hs.phase == phRelaunchPending || hs.phase == phPostDialPending
}

// fail sets a failed state. reason is fixed text. detail is error text from
// a result: it goes to Debugf and, cut short, to LastError.
func (m *Machine) fail(hs *hostState, s State, reason, detail string) {
	hs.state, hs.phase = s, phNone
	hs.lastError = reason
	if d := short(detail); d != "" {
		hs.lastError = d
		m.debugf("heal: %s %s: %s", hs.host.SSHName, reason, detail)
	}
	m.logf("heal: %s %s: %s", hs.host.SSHName, s, reason)
}

// attemptFailed ends an attempt: backoff, or failed after the last one.
func (m *Machine) attemptFailed(hs *hostState, now time.Time, reason, detail string) {
	hs.tries++
	if hs.attempts >= m.cfg.MaxAttempts {
		m.fail(hs, StateFailed, reason, detail)
		return
	}
	hs.lastError = reason
	if d := short(detail); d != "" {
		hs.lastError = d
		m.debugf("heal: %s %s: %s", hs.host.SSHName, reason, detail)
	}
	hs.state, hs.phase = StateMissing, phNone
	hs.nextAt = now.Add(m.backoff(hs.tries))
}

// Result reports the outcome of an action. r.Seq must be the Seq of the
// action. A result that does not match the step the host is in (for example
// after a pause) is ignored.
func (m *Machine) Result(now time.Time, host string, r Result) {
	m.mu.Lock()
	defer m.mu.Unlock()

	hs := m.hosts[host]
	if hs == nil {
		return
	}
	m.apply(hs, now, r)
}

func (m *Machine) apply(hs *hostState, now time.Time, r Result) {
	// The host came back while the relaunch ran and nothing was started:
	// undo the count so it does not leak.
	if r.Kind == RelaunchAlive && !hs.pending() && hs.relaunchOpen && r.Seq == hs.relaunchSeq {
		hs.undoRelaunch()
		return
	}
	if r.Seq != hs.seq {
		return
	}

	switch {
	case hs.phase == phDialPending && (r.Kind == DialOK || r.Kind == DialErr):
		hs.until = now // go straight to relaunch after a failed dial
		if r.Kind == DialOK {
			hs.until = now.Add(m.cfg.DialWait)
		} else {
			hs.lastError = short(r.Err)
			m.debugf("heal: %s dial failed: %s", hs.host.SSHName, r.Err)
		}
		hs.phase = phDialWait

	case hs.phase == phPostDialPending && (r.Kind == DialOK || r.Kind == DialErr):
		if r.Kind == DialErr {
			hs.lastError = short(r.Err)
			m.debugf("heal: %s dial failed: %s", hs.host.SSHName, r.Err)
		}
		if r.Kind == DialOK || hs.postTries >= m.cfg.PostDialTries {
			hs.phase, hs.until = phJoinWait, now.Add(m.cfg.JoinWait)
		} else {
			hs.phase = phPostDialNeed
		}

	case hs.phase == phRelaunchPending:
		switch r.Kind {
		case RelaunchOK:
			hs.relaunchOpen = false
			hs.phase, hs.postTries = phPostDialNeed, 0
		case RelaunchAlive:
			// Nothing was started: undo the count, keep dialing later.
			hs.undoRelaunch()
			hs.tries++
			hs.state, hs.phase = StateUnreachableAlive, phNone
			hs.lastError = "minimega is alive but not in the mesh"
			hs.nextAt = now.Add(m.backoff(hs.tries))
		case RelaunchErr:
			hs.relaunchOpen = false
			m.attemptFailed(hs, now, "relaunch failed", r.Err)
		case RelaunchRecoveryFailed:
			hs.relaunchOpen = false
			m.fail(hs, StateFailedRecovery, "recovery failed", "")
		}
	}
}

// undoRelaunch takes back the count of a relaunch that started nothing.
func (hs *hostState) undoRelaunch() {
	hs.relaunchOpen = false
	if hs.attempts > 0 {
		hs.attempts--
	}
	hs.relaunches = hs.relaunches[:len(hs.relaunches)-1]
}

// NeedVMs returns the mesh names of hosts whose VM count heal must read: hosts
// that came back and were not checked yet, and hosts that are rejoined-empty.
func (m *Machine) NeedVMs() []string {
	m.mu.Lock()
	defer m.mu.Unlock()

	var out []string
	for _, name := range m.order {
		hs := m.hosts[name]
		if (hs.verify && hs.state == StateOK) || hs.state == StateRejoinedEmpty {
			out = append(out, hs.host.MeshName)
		}
	}
	return out
}

// VMs reports the VM count of a host that is in the mesh. The first count
// after a rejoin is compared with the stored count: fewer VMs gives
// rejoined-empty. A later count that reaches the stored count clears it.
// A negative count (unknown) changes nothing. It returns the state of the
// host and whether this was the first count after a rejoin.
func (m *Machine) VMs(host string, vms int) (s State, first bool) {
	m.mu.Lock()
	defer m.mu.Unlock()

	hs := m.hosts[host]
	if hs == nil {
		return "", false
	}
	if vms < 0 {
		return hs.state, false
	}

	switch stored := hs.host.VMCount; {
	case hs.state == StateOK && hs.verify:
		hs.verify, first = false, true
		if vms < stored {
			hs.state = StateRejoinedEmpty
			m.logf("heal: %s back with %d of %d VMs", host, vms, stored)
		}
	case hs.state == StateRejoinedEmpty && vms >= stored:
		hs.state = StateOK
		m.logf("heal: %s has %d VMs again", host, vms)
	}
	return hs.state, first
}

// Retry leaves failed or failed-recovery: it clears the counters, switches
// off the partition guard for the host until it is seen again, and lets the
// host act at the next tick. It reports whether the host was failed.
func (m *Machine) Retry(now time.Time, host string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()

	hs := m.hosts[host]
	if hs == nil || (hs.state != StateFailed && hs.state != StateFailedRecovery) {
		return false
	}
	hs.state, hs.phase = StateMissing, phNone
	hs.attempts, hs.tries = 0, 0
	hs.relaunches = nil
	hs.lastError = ""
	hs.nextAt = time.Time{}
	hs.lastSeen = time.Time{}
	hs.noGuard = true // the operator decided: no partition guard until the host is seen
	hs.missingSince = now.Add(-m.cfg.Grace)
	return true
}

// Status returns one row for each host, in list order.
func (m *Machine) Status() []Row {
	m.mu.Lock()
	defer m.mu.Unlock()

	rows := make([]Row, 0, len(m.order))
	for _, name := range m.order {
		hs := m.hosts[name]
		rows = append(rows, Row{
			Host:         name,
			State:        hs.state,
			MissingSince: hs.missingSince,
			Attempts:     hs.attempts,
			LastAttempt:  hs.lastAttempt,
			LastError:    hs.lastError,
			Source:       hs.host.Source,
		})
	}
	return rows
}
