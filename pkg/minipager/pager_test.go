// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package minipager

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/creack/pty"
	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/internal/testenv"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// lockedBuffer is a bytes.Buffer that one goroutine can write while another
// reads it.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

// capture runs fn with os.Stdout on a pipe and returns what fn wrote. A reader
// goroutine drains the pipe while fn runs. A defer restores os.Stdout and
// closes the write end, also when fn fails the test.
func capture(t *testing.T, fn func()) string {
	t.Helper()

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}

	t.Cleanup(func() { _ = r.Close() })

	var buf bytes.Buffer

	done := make(chan struct{})

	go func() {
		defer close(done)

		_, _ = io.Copy(&buf, r)
	}()

	old := os.Stdout
	os.Stdout = w

	func() {
		defer func() {
			os.Stdout = old
			_ = w.Close()
		}()

		fn()
	}()

	polltest.Within(t, "the pipe reader to stop", func() { <-done })

	return buf.String()
}

// onTerminal makes os.Stdout the tty side of a new pty with rows rows and 80
// columns until the test ends. A goroutine copies the pty side into a buffer.
// shown writes an end marker to the tty, waits with polltest.Until until the
// buffer has it, and returns the text before the marker with "\r\n" turned
// into "\n".
func onTerminal(t *testing.T, rows uint16) (shown func() string) {
	t.Helper()

	ptmx, tty, err := pty.Open()
	if err != nil {
		testenv.Skipf(t, "no pty: %v", err)

		return nil
	}

	if err := pty.Setsize(tty, &pty.Winsize{Rows: rows, Cols: 80}); err != nil {
		_ = tty.Close()
		_ = ptmx.Close()

		t.Fatalf("pty.Setsize: %v", err)
	}

	buf := &lockedBuffer{}
	done := make(chan struct{})

	go func() {
		defer close(done)

		_, _ = io.Copy(buf, ptmx)
	}()

	old := os.Stdout
	os.Stdout = tty

	t.Cleanup(func() {
		os.Stdout = old
		_ = tty.Close()

		polltest.Within(t, "the pty reader to stop", func() { <-done })

		_ = ptmx.Close()
	})

	const marker = "--end of test--\n"

	return func() string {
		t.Helper()

		fmt.Fprint(tty, marker)

		var before string

		polltest.Until(t, "the end marker on the pty", func() bool {
			var found bool

			before, _, found = strings.Cut(strings.ReplaceAll(buf.String(), "\r\n", "\n"), marker)

			return found
		})

		return before
	}
}

// logErrors registers a minilog logger at ERROR that writes to a buffer, and
// removes it when the test ends.
func logErrors(t *testing.T) *lockedBuffer {
	t.Helper()

	const name = "minipager-test"

	buf := &lockedBuffer{}

	log.AddLogger(name, buf, log.ERROR, false)
	t.Cleanup(func() { log.DelLogger(name) })

	return buf
}

// fakeLess puts a folder first on PATH that holds an executable "less", which
// prefixes each line of its input with "less: ".
func fakeLess(t *testing.T) {
	t.Helper()

	dir := t.TempDir()
	script := "#!/bin/sh\nwhile IFS= read -r line; do printf 'less: %s\\n' \"$line\"; done\n"

	if err := os.WriteFile(filepath.Join(dir, "less"), []byte(script), 0o755); err != nil {
		t.Fatalf("write fake less: %v", err)
	}

	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// numbered returns n lines, "line 0\n" to "line <n-1>\n".
func numbered(n int) string {
	var b strings.Builder

	for i := range n {
		fmt.Fprintf(&b, "line %d\n", i)
	}

	return b.String()
}

// checkLog fails t when the log does not hold want, or, for an empty want,
// when the log is not empty.
func checkLog(t *testing.T, logs *lockedBuffer, want string) {
	t.Helper()

	got := logs.String()

	if want == "" {
		if got != "" {
			t.Errorf("log = %q, want it empty", got)
		}

		return
	}

	if !strings.Contains(got, want) {
		t.Errorf("log = %q, want it to contain %q", got, want)
	}
}

func TestPage(t *testing.T) {
	lessOutput := func(n int) string {
		var b strings.Builder

		for i := range n {
			fmt.Fprintf(&b, "less: line %d\n", i)
		}

		return b.String()
	}

	tests := []struct {
		name     string
		rows     uint16
		pager    string
		fakeLess bool
		output   string
		want     string
		wantLog  string
	}{
		{
			name:   "empty",
			output: "",
			want:   "",
		},
		{
			name:    "not a terminal",
			output:  "a\nb",
			want:    "a\nb\n",
			wantLog: "unable to determine terminal size",
		},
		{
			name:   "fits the terminal",
			rows:   5,
			pager:  "tr a-z A-Z",
			output: numbered(9),
			want:   numbered(9) + "\n",
		},
		{
			name:   "one line over",
			rows:   5,
			pager:  "tr a-z A-Z",
			output: numbered(10),
			want:   "-- sending 10 lines to $PAGER --\n" + strings.ToUpper(numbered(10)),
		},
		{
			name:     "default pager",
			rows:     5,
			pager:    "",
			fakeLess: true,
			output:   numbered(10),
			want:     "-- sending 10 lines to $PAGER --\n" + lessOutput(10),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PAGER", tc.pager)

			if tc.rows > 0 {
				testenv.RequireCommands(t, "sh", "tr")
			}

			if tc.fakeLess {
				fakeLess(t)
			}

			logs := logErrors(t)

			var got string

			if tc.rows == 0 {
				got = capture(t, func() { DefaultPager.Page(tc.output) })
			} else {
				shown := onTerminal(t, tc.rows)
				DefaultPager.Page(tc.output)
				got = shown()
			}

			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("Page(%q) output mismatch (-want +got):\n%s", tc.output, diff)
			}

			checkLog(t, logs, tc.wantLog)
		})
	}
}

func TestRunPager(t *testing.T) {
	tests := []struct {
		name    string
		pager   string
		notExec bool
		noShell bool
		output  string
		want    string
		wantLog string
	}{
		{
			name:   "arguments",
			pager:  "tr a-z A-Z",
			output: "hello\n",
			want:   "HELLO\n",
		},
		{
			name:    "missing pager falls back",
			pager:   "/nonexistent/pager",
			output:  "hello\n",
			want:    "hello\n\n",
			wantLog: "problem paging: exit status 127",
		},
		{
			name:    "pager that is not executable falls back",
			notExec: true,
			output:  "hello\n",
			want:    "hello\n\n",
			wantLog: "problem paging: exit status 126",
		},
		{
			name:    "shell that does not start falls back",
			noShell: true,
			output:  "hello\n",
			want:    "hello\n\n",
			wantLog: "problem paging: exec: \"sh\"",
		},
		{
			// Defect: sh ran no pager, and the output was lost.
			name:    "pager with a syntax error falls back",
			pager:   "cat '",
			output:  "hello\n",
			want:    "hello\n\n",
			wantLog: "problem paging: exit status 2",
		},
		{
			name:    "pager that exits with status 2 after it shows the output",
			pager:   "cat; exit 2",
			output:  "hello\n",
			want:    "hello\n",
			wantLog: "problem paging: exit status 2",
		},
		{
			// Defect: a pager that showed the output and then failed got the output printed again.
			name:    "pager that fails after it shows the output",
			pager:   "cat; exit 1",
			output:  "hello\n",
			want:    "hello\n",
			wantLog: "problem paging: exit status 1",
		},
		{
			name:    "pager that a signal ends after it shows the output",
			pager:   "cat; kill -TERM $$",
			output:  "hello\n",
			want:    "hello\n",
			wantLog: "problem paging: signal: terminated",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			testenv.RequireCommands(t, "sh", "tr", "cat")

			pager := tc.pager

			if tc.notExec {
				pager = filepath.Join(t.TempDir(), "pager")

				if err := os.WriteFile(pager, []byte("#!/bin/sh\ncat\n"), 0o644); err != nil {
					t.Fatalf("write pager: %v", err)
				}
			}

			if tc.noShell {
				t.Setenv("PATH", t.TempDir())
			}

			t.Setenv("PAGER", pager)

			logs := logErrors(t)

			got := capture(t, func() { runPager(tc.output) })

			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("runPager(%q) output mismatch (-want +got):\n%s", tc.output, diff)
			}

			checkLog(t, logs, tc.wantLog)
		})
	}
}

func TestIsTerminal(t *testing.T) {
	tests := []struct {
		name     string
		terminal bool
	}{
		{name: "pipe", terminal: false},
		{name: "terminal", terminal: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var got bool

			if tc.terminal {
				onTerminal(t, 5)

				got = IsTerminal()
			} else {
				capture(t, func() { got = IsTerminal() })
			}

			if got != tc.terminal {
				t.Errorf("IsTerminal() = %v, want %v", got, tc.terminal)
			}
		})
	}
}
