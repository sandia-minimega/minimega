package minilog

import (
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	kindText = iota
	kindJSON
	kindOTLP
)

// sink is one place log lines go. Level and filters are atomic, so emit
// never takes a lock.
type sink struct {
	name    string
	kind    int
	level   atomic.Int32
	filters atomic.Pointer[[]string]

	out   logger // text
	color bool

	jh *slog.JSONHandler // json
	ot *otlpSink         // otlp

	closer io.Closer
	path   string

	// inherit makes putSink take the level of the sink it replaces.
	inherit bool

	// mu guards active and retired. It is never held during a write, so a
	// write inside a write on a retiring sink sees retired and does not wait.
	mu      sync.Mutex
	cond    *sync.Cond
	active  int
	retired bool
}

var (
	// sinkMu orders changes to the sink list. Readers use sinks only.
	sinkMu sync.Mutex
	sinks  atomic.Pointer[[]*sink]
)

func loadSinks() []*sink {
	if p := sinks.Load(); p != nil {
		return *p
	}
	return nil
}

func getSink(name string) *sink {
	for _, s := range loadSinks() {
		if s.name == name {
			return s
		}
	}
	return nil
}

// putSink adds a sink or replaces the one with the same name, keeping its
// place. It returns the replaced sink.
func putSink(s *sink) (old *sink) {
	sinkMu.Lock()
	defer sinkMu.Unlock()

	if s.inherit {
		s.level.Store(int32(currentLevel(s.name)))
	}
	s.level.Store(int32(floor(s.name, Level(s.level.Load()))))
	next := append([]*sink(nil), loadSinks()...)
	for i, c := range next {
		if c.name == s.name {
			old, next[i] = c, s
		}
	}
	if old == nil {
		next = append(next, s)
	}
	sinks.Store(&next)
	return old
}

func removeSink(name string) *sink {
	sinkMu.Lock()
	defer sinkMu.Unlock()

	var old *sink
	cur := loadSinks()
	next := make([]*sink, 0, len(cur))
	for _, c := range cur {
		if c.name == name {
			old = c
			continue
		}
		next = append(next, c)
	}
	sinks.Store(&next)
	return old
}

// floor applies the INFO minimum of the mesh sink: mesh debug lines would
// loop back into the mesh. Other sinks keep their level.
func floor(name string, l Level) Level {
	if name == "meshage" {
		return max(l, INFO)
	}
	return l
}

// retire waits for writes in flight and stops later ones. Call it after the
// sink left the list and before its file closes.
func (s *sink) retire() {
	s.mu.Lock()
	s.retired = true
	if s.cond == nil {
		s.cond = sync.NewCond(&s.mu)
	}
	for s.active > 0 {
		s.cond.Wait()
	}
	s.mu.Unlock()
}

func newTextSink(name string, out logger, level Level, color bool) *sink {
	s := &sink{name: name, kind: kindText, out: out, color: color}
	s.level.Store(int32(level))
	return s
}

// effective is the level the sink uses for a record of a component. A
// component override beats the sink level. The mesh sink never goes below
// INFO, whichever of the two applies.
func (s *sink) effective(ov map[string]Level, comp string) Level {
	l := Level(s.level.Load())
	if o, ok := ov[comp]; ok {
		l = o
	}
	return floor(s.name, l)
}

func (s *sink) filtered(r *rec) bool {
	fp := s.filters.Load()
	if fp == nil || len(*fp) == 0 {
		return false
	}
	// filters match the legacy text line, in every sink kind
	line := r.text(s.color)
	for _, f := range *fp {
		if strings.Contains(line, f) {
			return true
		}
	}
	return false
}

func (s *sink) write(r *rec) {
	s.mu.Lock()
	if s.retired {
		s.mu.Unlock()
		// replaced after the caller read the sink list: the line goes to the
		// sink that took the name. A removed name has none, so the line ends.
		for _, c := range wantingSinks(r) {
			if c.name == s.name && c != s {
				c.write(r)
			}
		}
		return
	}
	s.active++
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		if s.active--; s.active == 0 && s.cond != nil {
			s.cond.Broadcast()
		}
		s.mu.Unlock()
	}()
	if s.filtered(r) {
		return
	}
	switch s.kind {
	case kindText:
		s.out.Println(r.text(s.color))
	case kindJSON:
		s.writeJSON(r)
	case kindOTLP:
		s.ot.write(r)
	}
}

// emit is the one entry point of the Debug..Fatalln funcs and the Logger
// methods. They call it directly, so the caller is always 3 frames up
// (Callers, emit, the func). TestSrcIsCaller guards this.
func emit(level Level, l *Logger, ln bool, format string, args []any) {
	if !wantAny(level) {
		return
	}

	r := rec{level: level, format: format, args: args, ln: ln}
	r.pc = callerPC(2)
	if l != nil {
		r.attrs, r.component = l.attrs, l.component
	}
	dispatch(&r)
}

// log sends a record with an explicit name (LogAll, tests).
func log(level Level, name, format string, arg ...interface{}) {
	r := rec{level: level, name: name, component: name, all: true, format: format, args: arg}
	dispatch(&r)
}

// wantAny is the cheap check before we look up the caller.
func wantAny(level Level) bool {
	if overrides.Load() != nil {
		return true
	}
	for _, s := range loadSinks() {
		if Level(s.level.Load()) <= level {
			return true
		}
	}
	return false
}

func (r *rec) wanted() bool {
	ov := loadOverrides()
	comp := ""
	if ov != nil {
		comp = r.componentName()
	}
	for _, s := range loadSinks() {
		if s.effective(ov, comp) <= r.level {
			return true
		}
	}
	return false
}

// dispatch formats the record, applies repeat suppression and writes it to
// every sink that wants it. No minilog lock is held while a sink writes.
func dispatch(r *rec) {
	if r.time.IsZero() {
		r.time = clock.now()
	}
	if !r.wanted() {
		return
	}

	if r.msg == "" {
		r.msg = r.message()
	}
	if r.level == FATAL {
		// FATAL is the last line in every sink
		Flush()
	}
	if suppress(r) {
		return
	}
	fanout(r)
}

func fanout(r *rec) {
	for _, s := range wantingSinks(r) {
		s.write(r)
	}
}

// wantingSinks are the sinks that take r at its level.
func wantingSinks(r *rec) []*sink {
	ov := loadOverrides()
	comp := ""
	if ov != nil {
		comp = r.componentName()
	}
	var out []*sink
	for _, s := range loadSinks() {
		if s.effective(ov, comp) <= r.level {
			out = append(out, s)
		}
	}
	return out
}

func openAppend(path string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return nil, err
	}
	return os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0660)
}

// addFileSink opens path and installs a sink built by mk. A sink with the
// same name is replaced and its file is closed, so the same path reopens.
func addFileSink(name, path string, mk func(io.Writer) *sink) error {
	f, err := openAppend(path)
	if err != nil {
		return err
	}
	if other := sharedFile(name, f); other != nil {
		f.Close()
		return fmt.Errorf("%s is already the file of the %s log: use a file of its own", path, other.name)
	}
	s := mk(f)
	s.name, s.closer, s.path, s.inherit = name, f, path, true
	if old := putSink(s); old != nil {
		old.retire()
		if old.closer != nil {
			old.closer.Close()
		}
	}
	return nil
}

// sharedFile returns a sink other than name that writes to the file f.
func sharedFile(name string, f *os.File) *sink {
	fi, err := f.Stat()
	if err != nil {
		return nil
	}
	for _, o := range loadSinks() {
		if o.name == name || o.path == "" {
			continue
		}
		if oi, err := os.Stat(o.path); err == nil && os.SameFile(fi, oi) {
			return o
		}
	}
	return nil
}

// currentLevel is the level a new file sink starts at: the one it replaces,
// else the stderr or file sink, else the -level flag.
func currentLevel(name string) Level {
	for _, n := range []string{name, "stderr", "file"} {
		if s := getSink(n); s != nil {
			return Level(s.level.Load())
		}
	}
	return LevelFlag
}

func delFileSink(name string) error {
	old := removeSink(name)
	if old == nil {
		return nil
	}
	old.retire()
	if old.closer == nil {
		return nil
	}
	return old.closer.Close()
}

func filePath(name string) string {
	if s := getSink(name); s != nil {
		return s.path
	}
	return ""
}

// Forwarded logs a line that another node sent over the mesh. Text sinks
// get what log.Info("[node: %s] %s") printed before. The JSON and OTLP
// sinks get node, the origin time and src, and the line text as msg. Levels
// the receiver never logged (DEBUG, invalid) are dropped, and FATAL is
// logged as ERROR so a fatal on another node does not kill this one.
func Forwarded(level Level, node, line string) {
	f := &fwdInfo{node: node, msg: strings.TrimRight(line, "\r\n")}
	switch level {
	case INFO, WARN, ERROR:
	case FATAL:
		level, f.origin = ERROR, FATAL
	default:
		return
	}
	parseForwarded(f, line)

	r := rec{level: level, pc: callerPC(1), fwd: f, format: "[node: %s] %s", args: []any{node, line}}
	dispatch(&r)
}

// parseForwarded reads "2006/01/02 15:04:05 LEVEL file.go:12: msg". The line
// has no zone, so the time is read in the local zone: nodes must share one.
func parseForwarded(f *fwdInfo, line string) {
	p := strings.SplitN(line, " ", 5)
	if len(p) < 4 {
		return
	}
	t, err := time.ParseInLocation("2006/01/02 15:04:05", p[0]+" "+p[1], time.Local)
	if err != nil {
		return
	}
	f.time = t

	rest := strings.Join(p[3:], " ")
	if tok := p[3]; strings.HasSuffix(tok, ":") && isSrc(strings.TrimSuffix(tok, ":")) {
		f.src = strings.TrimSuffix(tok, ":")
		rest = ""
		if len(p) == 5 {
			rest = p[4]
		}
	}
	f.msg = strings.TrimRight(rest, "\r\n")
}

// isSrc matches "file.go:12".
func isSrc(s string) bool {
	i := strings.LastIndex(s, ":")
	if i <= 0 {
		return false
	}
	_, err := strconv.Atoi(s[i+1:])
	return err == nil
}
