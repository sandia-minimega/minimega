// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package minilog

import (
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
)

// sortedLoggers returns the names of the registered loggers in order.
func sortedLoggers() []string {
	names := Loggers()
	sort.Strings(names)

	return names
}

func TestLevelFunctions(t *testing.T) {
	tests := []struct {
		name  string
		call  func()
		level string
	}{
		{name: "Debug", call: func() { Debug("m %d", 1) }, level: "DEBUG"},
		{name: "Info", call: func() { Info("m %d", 1) }, level: "INFO"},
		{name: "Warn", call: func() { Warn("m %d", 1) }, level: "WARN"},
		{name: "Error", call: func() { Error("m %d", 1) }, level: "ERROR"},
		{name: "Debugln", call: func() { Debugln("m 1") }, level: "DEBUG"},
		{name: "Infoln", call: func() { Infoln("m 1") }, level: "INFO"},
		{name: "Warnln", call: func() { Warnln("m 1") }, level: "WARN"},
		{name: "Errorln", call: func() { Errorln("m 1") }, level: "ERROR"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			all := addBuffer(t, "all", DEBUG, false)
			warn := addBuffer(t, "warn", WARN, false)

			tt.call()

			re := regexp.MustCompile(`^` + tt.level + ` logger_test\.go:\d+: m 1$`)

			got := lines(t, all.String())
			if len(got) != 1 || !re.MatchString(got[0]) {
				t.Fatalf("all logger lines = %q, want one line that matches %s", got, re)
			}

			want := []string{}
			if tt.level == "WARN" || tt.level == "ERROR" {
				want = got
			}

			if diff := cmp.Diff(want, lines(t, warn.String())); diff != "" {
				t.Errorf("warn logger lines mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestFatal(t *testing.T) {
	tests := []struct {
		name string
		call func()
	}{
		{name: "Fatal", call: func() { Fatal("m %d", 1) }},
		{name: "Fatalln", call: func() { Fatalln("m 1") }},
	}

	re := regexp.MustCompile(`^FATAL logger_test\.go:\d+: m 1$`)

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := addBuffer(t, "out", DEBUG, false)

			code, exited := runUntilExit(t, tt.call)
			if !exited || code != 1 {
				t.Errorf("exit = %d, %v; want 1, true", code, exited)
			}

			got := lines(t, out.String())
			if len(got) != 1 || !re.MatchString(got[0]) {
				t.Errorf("lines = %q, want one line that matches %s", got, re)
			}
		})
	}
}

// setColors sets the color variables to visible markers until the test ends.
func setColors(t *testing.T) {
	t.Helper()

	line, debug, info, warn, errc, fatal := colorLine, colorDebug, colorInfo, colorWarn, colorError, colorFatal

	colorLine, colorDebug, colorInfo, colorWarn, colorError, colorFatal = "<line>", "<debug>", "<info>", "<warn>", "<error>", "<fatal>"

	t.Cleanup(func() {
		colorLine, colorDebug, colorInfo, colorWarn, colorError, colorFatal = line, debug, info, warn, errc, fatal
	})
}

func TestColor(t *testing.T) {
	tests := []struct {
		name    string
		markers bool
		call    func()
		fatal   bool
		prefix  string
		suffix  string
	}{
		{name: "Debug", markers: true, call: func() { Debug("m %d", 1) }, fatal: false, prefix: "<line>DEBUG logger_test.go:", suffix: ": <debug>m 1\x1b[0m"},
		{name: "Info", markers: true, call: func() { Info("m %d", 1) }, fatal: false, prefix: "<line>INFO logger_test.go:", suffix: ": <info>m 1\x1b[0m"},
		{name: "Warn", markers: true, call: func() { Warn("m %d", 1) }, fatal: false, prefix: "<line>WARN logger_test.go:", suffix: ": <warn>m 1\x1b[0m"},
		{name: "Error", markers: true, call: func() { Error("m %d", 1) }, fatal: false, prefix: "<line>ERROR logger_test.go:", suffix: ": <error>m 1\x1b[0m"},
		{name: "Fatal", markers: true, call: func() { Fatal("m %d", 1) }, fatal: true, prefix: "<line>FATAL logger_test.go:", suffix: ": <fatal>m 1\x1b[0m"},
		{name: "default colors", markers: false, call: func() { Error("m 1") }, fatal: false, prefix: "\x1b[33mERROR logger_test.go:", suffix: ": \x1b[31mm 1\x1b[0m"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.markers {
				setColors(t)
			}

			out := addBuffer(t, "color", DEBUG, true)

			if _, exited := runUntilExit(t, tt.call); exited != tt.fatal {
				t.Errorf("exited = %v, want %v", exited, tt.fatal)
			}

			re := regexp.MustCompile(`^` + regexp.QuoteMeta(tt.prefix) + `\d+` + regexp.QuoteMeta(tt.suffix) + `$`)

			got := lines(t, out.String())
			if len(got) != 1 || !re.MatchString(got[0]) {
				t.Errorf("lines = %q, want one line that matches %q", got, re)
			}
		})
	}
}

func TestFilters(t *testing.T) {
	addBuffer(t, "f", DEBUG, false)

	steps := []struct {
		name    string
		do      func() ([]string, error)
		want    []string
		wantErr string
	}{
		{
			name:    "Filters of a missing logger",
			do:      func() ([]string, error) { return Filters("missing") },
			want:    nil,
			wantErr: "no such logger missing",
		},
		{
			name:    "AddFilter to a missing logger",
			do:      func() ([]string, error) { return nil, AddFilter("missing", "x") },
			want:    nil,
			wantErr: "no such logger missing",
		},
		{
			name:    "DelFilter of a missing logger",
			do:      func() ([]string, error) { return nil, DelFilter("missing", "x") },
			want:    nil,
			wantErr: "no such logger missing",
		},
		{
			name: "AddFilter drops a duplicate",
			do: func() ([]string, error) {
				for _, f := range []string{"a", "a", "b"} {
					if err := AddFilter("f", f); err != nil {
						return nil, err
					}
				}

				return Filters("f")
			},
			want:    []string{"a", "b"},
			wantErr: "",
		},
		{
			name: "Filters returns a copy",
			do: func() ([]string, error) {
				got, err := Filters("f")
				if err != nil {
					return nil, err
				}

				got[0] = "changed"

				return Filters("f")
			},
			want:    []string{"a", "b"},
			wantErr: "",
		},
		{
			name:    "DelFilter of a missing filter",
			do:      func() ([]string, error) { return nil, DelFilter("f", "zzz") },
			want:    nil,
			wantErr: "filter zzz does not exist",
		},
		{
			name: "DelFilter removes the filter",
			do: func() ([]string, error) {
				if err := DelFilter("f", "a"); err != nil {
					return nil, err
				}

				return Filters("f")
			},
			want:    []string{"b"},
			wantErr: "",
		},
	}

	for _, s := range steps {
		got, err := s.do()

		if gotErr := errText(err); gotErr != s.wantErr {
			t.Fatalf("%s: error = %q, want %q", s.name, gotErr, s.wantErr)
		}

		if diff := cmp.Diff(s.want, got); diff != "" {
			t.Fatalf("%s: filters mismatch (-want +got):\n%s", s.name, diff)
		}
	}
}

func TestFilterDropsMessages(t *testing.T) {
	out := addBuffer(t, "f", DEBUG, false)

	if err := AddFilter("f", "secret"); err != nil {
		t.Fatal(err)
	}

	Info("a secret")
	Infoln("a secret")
	Info("fine")
	Infoln("fine")

	re := regexp.MustCompile(`^INFO logger_test\.go:\d+: fine$`)

	got := lines(t, out.String())
	if len(got) != 2 || !re.MatchString(got[0]) || !re.MatchString(got[1]) {
		t.Errorf("lines = %q, want two lines that match %s", got, re)
	}
}

func TestLoggerAdmin(t *testing.T) {
	if WillLog(FATAL) {
		t.Fatalf("WillLog(FATAL) = true with no loggers %q", Loggers())
	}

	addBuffer(t, "a", WARN, false)
	addBuffer(t, "b", ERROR, false)

	if diff := cmp.Diff([]string{"a", "b"}, sortedLoggers()); diff != "" {
		t.Fatalf("Loggers() mismatch (-want +got):\n%s", diff)
	}

	if WillLog(INFO) || !WillLog(WARN) {
		t.Errorf("WillLog(INFO), WillLog(WARN) = %v, %v; want false, true", WillLog(INFO), WillLog(WARN))
	}

	if lvl, err := GetLevel("a"); lvl != WARN || err != nil {
		t.Errorf("GetLevel(a) = %v, %v; want warn, nil", lvl, err)
	}

	if lvl, err := GetLevel("zz"); lvl != -1 || errText(err) != "logger does not exist" {
		t.Errorf("GetLevel(zz) = %d, %v; want -1, logger does not exist", lvl, err)
	}

	if err := SetLevel("zz", DEBUG); errText(err) != "logger does not exist" {
		t.Errorf("SetLevel(zz) = %v, want logger does not exist", err)
	}

	if err := SetLevel("a", DEBUG); err != nil {
		t.Fatalf("SetLevel(a) = %v", err)
	}

	if lvl, _ := GetLevel("a"); lvl != DEBUG || !WillLog(DEBUG) {
		t.Errorf("after SetLevel(a, DEBUG): GetLevel(a) = %v, WillLog(DEBUG) = %v; want debug, true", lvl, WillLog(DEBUG))
	}

	SetLevelAll(FATAL)

	for _, name := range []string{"a", "b"} {
		if lvl, _ := GetLevel(name); lvl != FATAL {
			t.Errorf("after SetLevelAll(FATAL): GetLevel(%s) = %v, want fatal", name, lvl)
		}
	}

	DelLogger("a")

	if diff := cmp.Diff([]string{"b"}, sortedLoggers()); diff != "" {
		t.Errorf("after DelLogger(a), Loggers() mismatch (-want +got):\n%s", diff)
	}
}

func TestLogAllSkipsBlankLines(t *testing.T) {
	out := addBuffer(t, "out", DEBUG, false)

	LogAll(strings.NewReader("a\n\n   \nb"), INFO, "proc")

	polltest.Until(t, "two lines in the sink", func() bool { return strings.Count(out.String(), "\n") >= 2 })

	if diff := cmp.Diff([]string{"INFO proc: a", "INFO proc: b"}, lines(t, out.String())); diff != "" {
		t.Errorf("lines mismatch (-want +got):\n%s", diff)
	}
}

func TestLogAllFatal(t *testing.T) {
	codes := stubExit(t)
	out := addBuffer(t, "out", DEBUG, false)

	LogAll(strings.NewReader("boom\nlater\n"), FATAL, "proc")

	var code int

	polltest.Within(t, "the exit of LogAll", func() { code = <-codes })

	if code != 1 {
		t.Errorf("exit code = %d, want 1", code)
	}

	if diff := cmp.Diff([]string{"FATAL proc: boom"}, lines(t, out.String())); diff != "" {
		t.Errorf("lines mismatch (-want +got):\n%s", diff)
	}
}
