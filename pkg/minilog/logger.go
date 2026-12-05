package minilog

import (
	"strconv"
	"strings"
)

// logger is what a text sink writes to: a log.Logger or a Ring.
type logger interface {
	Println(...interface{})
}

// text builds the legacy text line (without time, golog or the Ring adds it):
//
//	LEVEL file.go:12: msg k=v
//
// With color, ANSI codes come before the level and a reset ends the line.
func (r *rec) text(color bool) string {
	var b strings.Builder
	if color {
		b.WriteString(colorLine)
	}
	b.WriteString(levelName(r.level))
	b.WriteByte(' ')
	if r.name != "" {
		b.WriteString(r.name)
	} else {
		pi := lookupPC(r.pc)
		b.WriteString(pi.base)
		b.WriteByte(':')
		b.WriteString(strconv.Itoa(pi.line))
	}
	b.WriteString(": ")
	if color {
		switch r.level {
		case DEBUG:
			b.WriteString(colorDebug)
		case INFO:
			b.WriteString(colorInfo)
		case WARN:
			b.WriteString(colorWarn)
		case ERROR:
			b.WriteString(colorError)
		default:
			b.WriteString(colorFatal)
		}
	}
	b.WriteString(r.msg)
	for _, a := range r.attrs {
		b.WriteByte(' ')
		b.WriteString(a.Key)
		b.WriteByte('=')
		b.WriteString(quoteValue(a.Value.Resolve().String()))
	}
	if color {
		b.WriteString(Reset)
	}

	return b.String()
}

// quoteValue quotes a field value that would break the k=v list.
func quoteValue(v string) string {
	if v == "" || strings.ContainsFunc(v, func(c rune) bool {
		return c <= ' ' || c == '=' || c == '"' || c == 0x7f
	}) {
		return strconv.Quote(v)
	}
	return v
}
