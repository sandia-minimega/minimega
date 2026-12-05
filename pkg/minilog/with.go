package minilog

import "log/slog"

// Logger carries fields (vm, ns, ...) that every line it writes gets.
//
//	l := log.With("vm", name, "ns", ns)
//	l.Info("launching")
type Logger struct {
	attrs     []slog.Attr
	component string
}

var root = &Logger{}

// keys that the JSON file sets itself. A field with one of these keys gets
// the "attr." prefix, so no JSON key repeats.
var reservedKeys = map[string]bool{
	"time": true, "level": true, "msg": true, "src": true, "node": true,
	"repeated": true, "origin_level": true,
}

// With returns a Logger with the fields added. Args are alternating key and
// value, or slog.Attr. "ns" and "vm" are known keys, "component" sets the
// component. A bad arg list never panics.
func With(args ...any) *Logger { return root.With(args...) }

func (l *Logger) With(args ...any) *Logger {
	if l == nil {
		l = root
	}
	n := &Logger{component: l.component, attrs: append([]slog.Attr(nil), l.attrs...)}
	for len(args) > 0 {
		var a slog.Attr
		switch x := args[0].(type) {
		case slog.Attr:
			a, args = x, args[1:]
		case string:
			if len(args) < 2 {
				a, args = slog.Any("!BADKEY", x), nil
			} else {
				a, args = slog.Any(x, args[1]), args[2:]
			}
		default:
			a, args = slog.Any("!BADKEY", x), args[1:]
		}
		n.add(a)
	}
	return n
}

func (l *Logger) add(a slog.Attr) {
	switch {
	case a.Key == "namespace":
		a.Key = "ns"
	case a.Key == "component":
		l.component = a.Value.Resolve().String()
		return
	case reservedKeys[a.Key]:
		a.Key = "attr." + a.Key
	}
	for i := range l.attrs {
		if l.attrs[i].Key == a.Key {
			l.attrs[i] = a
			return
		}
	}
	l.attrs = append(l.attrs, a)
}

func (l *Logger) Debug(format string, arg ...interface{}) {
	if false {
		vetf(format, arg...)
	}
	emit(DEBUG, l, false, format, arg)
}
func (l *Logger) Info(format string, arg ...interface{}) {
	if false {
		vetf(format, arg...)
	}
	emit(INFO, l, false, format, arg)
}
func (l *Logger) Warn(format string, arg ...interface{}) {
	if false {
		vetf(format, arg...)
	}
	emit(WARN, l, false, format, arg)
}
func (l *Logger) Error(format string, arg ...interface{}) {
	if false {
		vetf(format, arg...)
	}
	emit(ERROR, l, false, format, arg)
}
func (l *Logger) Fatal(format string, arg ...interface{}) {
	if false {
		vetf(format, arg...)
	}
	emit(FATAL, l, false, format, arg)
	exit(1)
}

func (l *Logger) Debugln(arg ...interface{}) {
	if false {
		vetln(arg...)
	}
	emit(DEBUG, l, true, "", arg)
}
func (l *Logger) Infoln(arg ...interface{}) {
	if false {
		vetln(arg...)
	}
	emit(INFO, l, true, "", arg)
}
func (l *Logger) Warnln(arg ...interface{}) {
	if false {
		vetln(arg...)
	}
	emit(WARN, l, true, "", arg)
}
func (l *Logger) Errorln(arg ...interface{}) {
	if false {
		vetln(arg...)
	}
	emit(ERROR, l, true, "", arg)
}
func (l *Logger) Fatalln(arg ...interface{}) {
	if false {
		vetln(arg...)
	}
	emit(FATAL, l, true, "", arg)
	exit(1)
}
