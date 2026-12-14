package minilog

import (
	"context"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"time"
)

// recView holds the values the JSON and OTLP sinks write for a record.
type recView struct {
	t      time.Time
	msg    string
	src    string // "ron/server.go:12"
	file   string
	path   string // full path for OTLP code.file.path
	line   int
	comp   string // explicit component only
	node   string
	origin string // origin level name when a forwarded FATAL became ERROR
}

func (r *rec) view() recView {
	pi := lookupPC(r.pc)
	v := recView{t: r.time, msg: r.msg, src: pi.src, file: pi.file, path: pi.full, line: pi.line, comp: r.component}
	if f := r.fwd; f != nil {
		v.node = f.node
		if !f.time.IsZero() {
			v.t = f.time
		}
		// no origin src: leave it empty, the receiver call site is wrong here
		v.src = f.src
		v.file, v.line = splitSrc(f.src)
		v.path = v.file // origin sent the base name only
		v.msg = f.msg
		if f.origin != 0 {
			v.origin = levelName(f.origin)
		}
	}
	return v
}

func splitSrc(src string) (string, int) {
	i := strings.LastIndex(src, ":")
	if i < 0 {
		return "", 0
	}
	n, _ := strconv.Atoi(src[i+1:])
	return src[:i], n
}

// newJSONSink writes one JSON object per line. Keys: time, level, msg, src,
// component, node, vm, ns, plus extra fields.
func newJSONSink(w io.Writer) *sink {
	// we call Handle, so the handler level is not used: the sink decides
	return &sink{kind: kindJSON, jh: slog.NewJSONHandler(w, &slog.HandlerOptions{ReplaceAttr: jsonReplace})}
}

// jsonReplace renames the level to our own words, so FATAL is never
// "ERROR+4".
func jsonReplace(_ []string, a slog.Attr) slog.Attr {
	if a.Key == slog.LevelKey {
		if l, ok := a.Value.Any().(slog.Level); ok {
			a.Value = slog.StringValue(slogLevelName(l))
		}
	}
	return a
}

func slogLevelName(l slog.Level) string {
	for _, m := range []Level{DEBUG, INFO, WARN, ERROR} {
		if slogLevel(m) == l {
			return levelName(m)
		}
	}
	return "FATAL"
}

func (s *sink) writeJSON(r *rec) {
	v := r.view()
	rr := slog.NewRecord(v.t, slogLevel(r.level), v.msg, r.pc)
	if v.src != "" {
		rr.AddAttrs(slog.String("src", v.src))
	}
	if v.comp != "" {
		rr.AddAttrs(slog.String("component", v.comp))
	}
	if v.node != "" {
		rr.AddAttrs(slog.String("node", v.node))
	}
	rr.AddAttrs(r.attrs...)
	if r.repeated > 0 {
		rr.AddAttrs(slog.Int("repeated", r.repeated))
	}
	if v.origin != "" {
		rr.AddAttrs(slog.String("origin_level", v.origin))
	}
	s.jh.Handle(context.Background(), rr)
}

// AddJSON logs JSON lines to path. A second call with the same path
// reopens the file, so rename rotation works.
func AddJSON(path string) error {
	return addFileSink("json", path, newJSONSink)
}

// DelJSON stops the JSON sink and closes its file.
func DelJSON() error { return delFileSink("json") }

// JSONPath is the JSON file, or "" when off.
func JSONPath() string { return filePath("json") }
