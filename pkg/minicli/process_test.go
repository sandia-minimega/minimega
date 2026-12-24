// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package minicli

import (
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-cmp/cmp"
)

// processLine runs line to its end, and drops the responses.
func processLine(tb testing.TB, line string, record bool) {
	tb.Helper()

	out, err := ProcessString(line, record)
	if err != nil {
		tb.Fatalf("ProcessString(%q): %v", line, err)
	}

	for range out {
	}
}

func TestRecord(t *testing.T) {
	isolate(t, responseHandlers()...)

	for _, tc := range []struct {
		line string
		// whether the history gets the line when the caller asks to record it, and when it does not
		record, noRecord bool
	}{
		{"ok", true, false},
		{".csv true ok", true, false},
		{".filter host=h1 ok", true, false},
		{".columns name ok", true, false},
		{".width 4 ok", true, false},
		{".record true", true, false},
		{"# c", true, false},
		{".record false ok", false, false},
		{".record", false, false},
		{".record false", false, false},
		{".record true ok", true, true},
	} {
		for record, recorded := range map[bool]bool{true: tc.record, false: tc.noRecord} {
			ClearHistory()
			processLine(t, tc.line, record)

			want := ""
			if recorded {
				want = tc.line
			}

			if got := History(); got != want {
				t.Errorf("ProcessString(%q, %v): the history is %q, want %q", tc.line, record, got, want)
			}
		}
	}
}

func TestHistoryLen(t *testing.T) {
	for _, tc := range []struct {
		limit int
		want  string
	}{
		{2, "echo 3\necho 4"},
		{0, "echo 1\necho 2\necho 3\necho 4"},
	} {
		isolate(t, canned("echo <n>", nil))
		HistoryLen = tc.limit

		for _, line := range []string{"echo 1", "echo 2", "echo 3", "echo 4"} {
			processLine(t, line, true)
		}

		if got := History(); got != tc.want {
			t.Errorf("HistoryLen %d: the history is %q, want %q", tc.limit, got, tc.want)
		}

		ClearHistory()

		if got := History(); got != "" {
			t.Errorf("the history is %q after ClearHistory", got)
		}
	}
}

func TestPreprocessor(t *testing.T) {
	calls := 0

	isolate(t, &Handler{
		Patterns: []string{"ok"},
		Call: func(_ *Command, out chan<- Responses) {
			calls++
			out <- Responses{{Host: "h1", Response: "ok"}}
		},
	})

	Preprocessor = func(c *Command) error {
		if strings.HasPrefix(c.Original, ".") {
			return nil
		}

		return errors.New("not today")
	}

	run := func(line string, runs bool) {
		t.Helper()

		calls = 0
		want, wantCalls := []string{"", "not today"}, 0
		if runs {
			want, wantCalls = []string{"ok", ""}, 1
		}

		var got []string
		for _, batch := range runLine(t, line) {
			for _, r := range batch {
				got = append(got, r.Response, r.Error)
			}
		}

		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("%s: response and error (-want +got):\n%s", line, diff)
		}

		if calls != wantCalls {
			t.Errorf("%s called the handler %d times, want %d", line, calls, wantCalls)
		}
	}

	run("ok", false)
	run(".preprocess false ok", true)
	run(".preprocess false .filter host=h1 ok", true)

	processLine(t, "ok", true)

	if got := History(); got != "" {
		t.Errorf("the history has the command that the preprocessor stopped: %q", got)
	}

	runLine(t, ".preprocess false")
	run("ok", true)
	run(".preprocess true ok", false)
}

func TestCommandSetters(t *testing.T) {
	const line = ".csv true .headers false ok"

	isolate(t, canned("ok", nil))

	c := MustCompile(line)
	if got := c.String(); got != line {
		t.Errorf("String() = %q, want %q", got, line)
	}

	type fields struct {
		Source, Namespace  string
		Record, Preprocess bool
	}

	levels := func() (res []fields) {
		for l := c; l != nil; l = l.Subcommand {
			res = append(res, fields{l.Source, l.Namespace, l.Record, l.Preprocess})
		}

		return res
	}

	check := func(what string, want fields) {
		t.Helper()

		if diff := cmp.Diff([]fields{want, want, want}, levels()); diff != "" {
			t.Errorf("after %s (-want +got):\n%s", what, diff)
		}
	}

	check("Compile", fields{"", "", true, true})
	c.SetSource("mesh")
	check("SetSource", fields{"mesh", "", true, true})
	c.SetNamespace("ns")
	check("SetNamespace", fields{"mesh", "ns", true, true})
	c.SetRecord(false)
	check("SetRecord", fields{"mesh", "ns", false, true})
	c.SetPreprocess(false)
	check("SetPreprocess", fields{"mesh", "ns", false, false})
}

// Commands that ran at the same time changed the history without a lock.
func TestHistoryConcurrent(t *testing.T) {
	const n = 20

	var running sync.WaitGroup
	running.Add(n)

	isolate(t, &Handler{
		Patterns: []string{"go <n>"},
		Call: func(*Command, chan<- Responses) {
			running.Done()
			running.Wait()
		},
	})

	var cmds []*Command
	for i := range n {
		cmds = append(cmds, MustCompilef("go %d", i))
	}

	var readers sync.WaitGroup
	for _, c := range cmds {
		readers.Add(1)

		go func() {
			defer readers.Done()

			for range ProcessCommand(c) {
			}

			_ = History()
		}()
	}

	readers.Wait()

	if got := len(strings.Split(History(), "\n")); got != n {
		t.Errorf("the history has %d lines, want %d:\n%s", got, n, History())
	}
}

// ClearHistory and Reset changed the history without a lock. The race detector
// finds it in any order of the goroutines, because nothing else orders them.
func TestClearHistoryConcurrent(t *testing.T) {
	for _, tc := range []struct {
		name  string
		clear func()
	}{
		{"ClearHistory", ClearHistory},
		{"Reset", Reset},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolate(t, canned("ok", nil))

			var cmds []*Command
			for range 5 {
				cmds = append(cmds, MustCompile("ok"))
			}

			var wg sync.WaitGroup
			wg.Add(len(cmds) + 1)

			for _, c := range cmds {
				go func() {
					defer wg.Done()

					for range ProcessCommand(c) {
					}
				}()
			}

			go func() {
				defer wg.Done()

				tc.clear()
			}()

			wg.Wait()
			tc.clear()

			if got := History(); got != "" {
				t.Errorf("the history is %q after %s", got, tc.name)
			}
		})
	}
}
