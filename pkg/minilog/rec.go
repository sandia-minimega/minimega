package minilog

import (
	"fmt"
	"log/slog"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

// rec is one log record on its way to the sinks.
type rec struct {
	time  time.Time
	level Level
	name  string // LogAll name, "" for normal records
	all   bool   // LogAll record: never collapsed, also with an empty name
	pc    uintptr

	format string
	args   []any
	ln     bool
	msg    string

	attrs     []slog.Attr // fields from With
	component string      // explicit component

	fwd      *fwdInfo // set for lines forwarded from another node
	repeated int      // set on dedup summaries
}

// fwdInfo is what Forwarded learned from the origin text line.
type fwdInfo struct {
	node   string
	time   time.Time // zero when the line has no parsable time
	src    string    // "file.go:12", or "" when the line had none
	msg    string
	origin Level // FATAL when the origin level was mapped to ERROR
}

func (r *rec) message() string {
	switch {
	case r.ln:
		return fmt.Sprint(r.args...)
	default:
		return fmt.Sprintf(r.format, r.args...)
	}
}

// component is the explicit one, else derived from the call site.
func (r *rec) componentName() string {
	if r.component != "" {
		return r.component
	}
	return lookupPC(r.pc).comp
}

// pcData is what we learn once about a call site.
type pcData struct {
	src  string // "ron/server.go:12", "" if unknown
	file string // "ron/server.go"
	full string // path from the runtime frame
	base string // "server.go"
	line int
	comp string
}

var pcCache sync.Map // uintptr -> *pcData

func lookupPC(pc uintptr) *pcData {
	if v, ok := pcCache.Load(pc); ok {
		return v.(*pcData)
	}

	d := &pcData{}
	// pc 0 (LogAll records) gives an empty frame
	if fr, _ := runtime.CallersFrames([]uintptr{pc}).Next(); fr.File != "" {
		d.file = lastTwo(fr.File)
		d.full = filepath.ToSlash(fr.File)
		d.base = filepath.Base(fr.File)
		d.line = fr.Line
		d.src = fmt.Sprintf("%s:%d", d.file, d.line)
		d.comp = deriveComponent(fr.Function, d.base)
	}
	pcCache.Store(pc, d)
	return d
}

// lastTwo keeps the last two elements of a slash path.
func lastTwo(p string) string {
	parts := strings.Split(filepath.ToSlash(p), "/")
	return strings.Join(parts[max(0, len(parts)-2):], "/")
}

// deriveComponent turns "x/y/internal/ron.(*Server).f" into "ron". Package
// main uses the file name: "kvm" for kvm.go.
func deriveComponent(fn, base string) string {
	rest := fn[strings.LastIndex(fn, "/")+1:]
	pkg, _, _ := strings.Cut(rest, ".")
	if pkg == "main" {
		return strings.TrimSuffix(base, ".go")
	}
	return pkg
}
