// Copyright (2012) Sandia Corporation.
// Under the terms of Contract DE-AC04-94AL85000 with Sandia Corporation,
// the U.S. Government retains certain rights in this software.
//
// David Fritz <djfritz@sandia.gov>
// Devin Cook <devcook@sandia.gov>

// minilog extends Go's logging functionality to allow for multiple
// loggers, each one with their own logging level. To use minilog, call
// AddLogger() to set up each desired logger, then use the package-level
// logging functions defined to send messages to all defined loggers.
package minilog

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"io"
	golog "log"
	"os"
	"runtime"
	"strings"
)

var (
	colorLine  = FgYellow
	colorDebug = FgBlue
	colorInfo  = FgGreen
	colorWarn  = FgYellow
	colorError = FgRed
	colorFatal = FgRed
)

const DefaultLevel = ERROR

var (
	LevelFlag     = DefaultLevel
	VerboseFlag   bool
	FileFlag      string
	JSONFlag      string
	OTLPFlag      string
	ComponentFlag string
)

// exit is os.Exit, replaced in tests.
var exit = os.Exit

func init() {
	// Add non-builtin flag type
	flag.Var(&LevelFlag, "level", "set log level: [debug, info, warn, error, fatal]")
	flag.BoolVar(&VerboseFlag, "v", true, "log on stderr")
	flag.BoolVar(&VerboseFlag, "verbose", true, "log on stderr")
	flag.StringVar(&FileFlag, "logfile", "", "specify file to log to")
	flag.StringVar(&JSONFlag, "logjson", "", "specify file to log JSON lines to (a file of its own)")
	flag.StringVar(&OTLPFlag, "logotlp", "", "specify file to log OTLP/JSON lines to (OpenTelemetry, a file of its own)")
	flag.DurationVar(&DedupFlag, "logdedup", DedupFlag, "collapse equal log lines seen within this time, 0 to disable")
	flag.StringVar(&ComponentFlag, "logcomponent", "", "per-component levels, for example ron=debug,bridge=warn")
}

// Adds a logger set to log only events at level specified or higher.
// output: io.Writer instance to which to log (can be os.Stderr or os.Stdout)
// level:  one of the minilogging levels defined as a constant
func AddLogger(name string, output io.Writer, level Level, color bool) {
	retire(putSink(newTextSink(name, golog.New(output, "", golog.LstdFlags), level, color)))
}

func AddLogRing(name string, l *Ring, level Level) {
	retire(putSink(newTextSink(name, l, level, false)))
}

// Remove a named logger that was added using AddLogger. It returns after the
// writes in flight of the sink it removed finish.
func DelLogger(name string) {
	retire(removeSink(name))
}

// retire waits for the writes in flight of a sink that left the list.
func retire(s *sink) {
	if s != nil {
		s.retire()
	}
}

func Loggers() []string {
	var ret []string
	for _, s := range loadSinks() {
		ret = append(ret, s.name)
	}
	return ret
}

// WillLog returns true if logging to a specific log level will result in
// actual logging. Useful if the logging text itself is expensive to produce.
func WillLog(level Level) bool {
	for _, l := range loadOverrides() {
		if l <= level {
			return true
		}
	}
	for _, s := range loadSinks() {
		if Level(s.level.Load()) <= level {
			return true
		}
	}
	return false
}

// Change a log level for a named logger.
func SetLevel(name string, level Level) error {
	// sinkMu keeps a sink swap from missing this level
	sinkMu.Lock()
	defer sinkMu.Unlock()
	s := getSink(name)
	if s == nil {
		return errors.New("logger does not exist")
	}
	s.level.Store(int32(floor(name, level)))
	return nil
}

// SetLevelAll changes the log level for all loggers to the provided level
func SetLevelAll(level Level) {
	// sinkMu keeps a sink swap from missing this level
	sinkMu.Lock()
	defer sinkMu.Unlock()
	for _, s := range loadSinks() {
		s.level.Store(int32(floor(s.name, level)))
	}
}

// Return the log level for a named logger.
func GetLevel(name string) (Level, error) {
	s := getSink(name)
	if s == nil {
		return -1, errors.New("logger does not exist")
	}
	return Level(s.level.Load()), nil
}

// Log all input from an io.Reader, splitting on lines, until EOF. LogAll
// starts a goroutine and returns immediately.
func LogAll(i io.Reader, level Level, name string) {
	go func(i io.Reader, level Level, name string) {
		r := bufio.NewReader(i)
		for {
			d, err := r.ReadString('\n')
			if d := strings.TrimSpace(d); d != "" {
				log(level, name, "%s", d)
			}
			if level == FATAL {
				exit(1)
			}
			if err != nil {
				break
			}
		}
	}(i, level, name)
}

// Setup log according to flags and OS.
// Replaces the logSetup() that each package used to have.
func Init() {
	color := true
	if runtime.GOOS == "windows" {
		color = false
	}

	if VerboseFlag {
		AddLogger("stderr", os.Stderr, LevelFlag, color)
	}

	if FileFlag != "" {
		err := addFileSink("file", FileFlag, func(w io.Writer) *sink {
			return newTextSink("", golog.New(w, "", golog.LstdFlags), LevelFlag, false)
		})
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			exit(1)
		}
	}

	if JSONFlag != "" {
		if err := AddJSON(JSONFlag); err != nil {
			fmt.Fprintln(os.Stderr, err)
			exit(1)
		}
	}

	if OTLPFlag != "" {
		if err := AddOTLP(OTLPFlag); err != nil {
			fmt.Fprintln(os.Stderr, err)
			exit(1)
		}
	}

	if err := SetComponentLevels(ComponentFlag); err != nil {
		fmt.Fprintln(os.Stderr, err)
		exit(1)
	}

	SetDedup(DedupFlag)
}

func Filters(name string) ([]string, error) {
	s := getSink(name)
	if s == nil {
		return nil, fmt.Errorf("no such logger %v", name)
	}

	ret := []string{}
	if p := s.filters.Load(); p != nil {
		ret = append(ret, *p...)
	}
	return ret, nil
}

func AddFilter(name string, filter string) error {
	sinkMu.Lock()
	defer sinkMu.Unlock()

	s := getSink(name)
	if s == nil {
		return fmt.Errorf("no such logger %v", name)
	}

	var cur []string
	if p := s.filters.Load(); p != nil {
		cur = *p
	}
	for _, f := range cur {
		if f == filter {
			return nil
		}
	}
	next := append(append([]string(nil), cur...), filter)
	s.filters.Store(&next)
	return nil
}

func DelFilter(name string, filter string) error {
	sinkMu.Lock()
	defer sinkMu.Unlock()

	s := getSink(name)
	if s == nil {
		return fmt.Errorf("no such logger %v", name)
	}

	var cur []string
	if p := s.filters.Load(); p != nil {
		cur = *p
	}
	for i, f := range cur {
		if f == filter {
			next := append(append([]string(nil), cur[:i]...), cur[i+1:]...)
			s.filters.Store(&next)
			return nil
		}
	}
	return fmt.Errorf("filter %v does not exist", filter)
}

// callerPC returns the PC of the caller skip frames above callerPC's own
// caller: 0 is the caller of callerPC. It is a variable so a test can count
// the calls.
var callerPC = func(skip int) uintptr {
	var pcs [1]uintptr
	runtime.Callers(skip+2, pcs[:])
	return pcs[0]
}

func Debug(format string, arg ...interface{}) {
	if false {
		vetf(format, arg...)
	}
	emit(DEBUG, nil, false, format, arg)
}
func Info(format string, arg ...interface{}) {
	if false {
		vetf(format, arg...)
	}
	emit(INFO, nil, false, format, arg)
}
func Warn(format string, arg ...interface{}) {
	if false {
		vetf(format, arg...)
	}
	emit(WARN, nil, false, format, arg)
}
func Error(format string, arg ...interface{}) {
	if false {
		vetf(format, arg...)
	}
	emit(ERROR, nil, false, format, arg)
}

func Fatal(format string, arg ...interface{}) {
	if false {
		vetf(format, arg...)
	}
	emit(FATAL, nil, false, format, arg)

	exit(1)
}

func Debugln(arg ...interface{}) {
	if false {
		vetln(arg...)
	}
	emit(DEBUG, nil, true, "", arg)
}
func Infoln(arg ...interface{}) {
	if false {
		vetln(arg...)
	}
	emit(INFO, nil, true, "", arg)
}
func Warnln(arg ...interface{}) {
	if false {
		vetln(arg...)
	}
	emit(WARN, nil, true, "", arg)
}
func Errorln(arg ...interface{}) {
	if false {
		vetln(arg...)
	}
	emit(ERROR, nil, true, "", arg)
}

func Fatalln(arg ...interface{}) {
	if false {
		vetln(arg...)
	}
	emit(FATAL, nil, true, "", arg)

	exit(1)
}

// vetf and vetln are never called at run time. The Debug..Fatalln funcs
// call them under "if false", so go vet still treats those funcs as printf
// and print wrappers and checks the format at every call site.
func vetf(format string, arg ...interface{}) { _ = fmt.Sprintf(format, arg...) }
func vetln(arg ...interface{})               { _ = fmt.Sprint(arg...) }
