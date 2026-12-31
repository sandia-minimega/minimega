// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"pgregory.net/rapid"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// syncBuffer is a buffer that goroutines can share.
type syncBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

// captureLog returns a function that gives the log lines of the test so far,
// without their times.
func captureLog(t *testing.T, level log.Level) func() []string {
	t.Helper()

	buf := &syncBuffer{}
	log.AddLogger(t.Name(), buf, level, false)
	t.Cleanup(func() { log.DelLogger(t.Name()) })

	return func() []string {
		var lines []string
		for line := range strings.Lines(buf.String()) {
			lines = append(lines, strings.TrimSpace(strings.SplitN(line, " ", 3)[2]))
		}

		return lines
	}
}

// slowWriter is the output of a logger that is slower than the program.
type slowWriter struct{}

func (slowWriter) Write(p []byte) (int, error) {
	time.Sleep(50 * time.Microsecond)

	return len(p), nil
}

// Bug: the end of a program closed its output, and the lines that vmbetter had
// not read yet were lost. The last lines often have the reason of a failure.
func TestJobLogsAllOutput(t *testing.T) {
	log.AddLogger("slow", slowWriter{}, log.INFO, false)
	t.Cleanup(func() { log.DelLogger("slow") })
	const n = 1000
	fakePrograms(t, map[string]string{"dd": fmt.Sprintf(
		`i=0; while [ $i -lt %d ]; do i=$((i+1)); echo "line $i"; done; echo; printf "last line" >&2; exit 3`, n)})
	logged := captureLog(t, log.INFO)

	if err := (job{program: "dd", name: "copy", out: log.INFO, err: log.ERROR}).run(); err == nil {
		t.Error("no error")
	}

	var got, want []string
	for i := range n {
		want = append(want, fmt.Sprintf("INFO copy: line %d", i+1))
	}
	var last bool
	for _, line := range logged() {
		if line == "ERROR copy: last line" {
			last = true
		} else {
			got = append(got, line)
		}
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("%d lines, want %d", len(got), n)
	}
	if !last {
		t.Error("no line of stderr")
	}
}

// stalledWriter is the output of a logger that writes nothing until the channel
// closes.
type stalledWriter <-chan struct{}

func (w stalledWriter) Write(p []byte) (int, error) {
	<-w

	return len(p), nil
}

// Bug: a program had to wait for the log. When nobody read the log for some
// seconds after the end of the program, its last lines were lost.
func TestJobStalledLog(t *testing.T) {
	const n = 6000 // more than the pipe of the program can hold
	ended := filepath.Join(t.TempDir(), "ended")
	fakePrograms(t, map[string]string{"dd": fmt.Sprintf(
		`i=0; while [ $i -lt %d ]; do i=$((i+1)); echo "a line that is a bit longer: $i"; done; : > '%v'`, n, ended)})
	logged := captureLog(t, log.INFO)
	stalled := make(chan struct{})
	log.AddLogger("stalled", stalledWriter(stalled), log.INFO, false)
	t.Cleanup(func() { log.DelLogger("stalled") })
	release := sync.OnceFunc(func() { close(stalled) })
	t.Cleanup(release)

	done := make(chan error, 1)
	go func() { done <- job{program: "dd", out: log.INFO, err: log.ERROR}.run() }()
	polltest.UntilWithin(t, "the program ends without the log", mainWait, func() bool { return exists(ended) })
	release()

	if err := <-done; err != nil {
		t.Error(err)
	}
	got := logged()
	if want := fmt.Sprintf("INFO dd: a line that is a bit longer: %d", n); len(got) != n || got[len(got)-1] != want {
		t.Errorf("%d lines, want %d with the last one %q", len(got), n, want)
	}
}

// endingContext makes ctx a context that the test can end, as a signal does.
func endingContext(t *testing.T) context.CancelFunc {
	t.Helper()

	c, stop := context.WithCancel(ctx)
	t.Cleanup(stop)
	setFlag(t, &ctx, c)

	return stop
}

// startJob runs a program, and waits until it made the file <program>.ready.
func startJob(t *testing.T, program string) <-chan error {
	t.Helper()

	done := make(chan error, 1)
	go func() { done <- job{program: program}.run() }()
	polltest.UntilWithin(t, program+" runs", mainWait, func() bool { return exists(program + ".ready") })

	return done
}

// Bug: only the program itself got a signal, so a command of a postbuild script
// ran on after the end of vmbetter.
func TestJobSignal(t *testing.T) {
	t.Chdir(t.TempDir())
	stop := endingContext(t)
	fakePrograms(t, map[string]string{
		// sh ends at the signal, and does not wait for its command
		"dd":        `umount & postbuild; : > next_command`,
		"postbuild": `apt; : > next_command`,
		"apt": `trap '/bin/sleep 0.1; : > apt.ended; exit' TERM
			while [ ! -e umount.ready ]; do /bin/sleep 0.01; done; : > dd.ready
			i=0; while [ $i -lt 1000 ]; do /bin/sleep 0.02; i=$((i+1)); done`,
		// debootstrap can have started its cleanup
		"umount": `trap ': > umount.signal; exit' TERM; : > umount.ready
			i=0; while [ ! -e apt.ended ] && [ $i -lt 1000 ]; do /bin/sleep 0.02; i=$((i+1)); done; : > umount.ended`,
	})

	done := startJob(t, "dd")
	stop()
	if err := <-done; err == nil {
		t.Error("no error")
	}

	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range entries {
		got = append(got, e.Name())
	}
	if diff := cmp.Diff([]string{"apt.ended", "dd.ready", "umount.ended", "umount.ready"}, got); diff != "" {
		t.Errorf("files at the end of the job (-want +got):\n%s", diff)
	}
}

// mount and umount get no signal, because vmbetter must know what is mounted.
func TestJobSignalMount(t *testing.T) {
	t.Chdir(t.TempDir())
	stop := endingContext(t)
	const script = `trap 'exit 9' TERM; : > "${0##*/}.ready"
		i=0; while [ ! -e end ] && [ $i -lt 1000 ]; do /bin/sleep 0.02; i=$((i+1)); done`
	fakePrograms(t, map[string]string{"dd": script, "mount": script, "umount": script})

	mount, umount, dd := startJob(t, "mount"), startJob(t, "umount"), startJob(t, "dd")
	stop()
	if err := <-dd; err == nil || !strings.HasPrefix(err.Error(), "dd: exit status 9") {
		t.Errorf("error of dd %v, want the exit status of its trap", err)
	}
	writeFile(t, "end", "", 0o644)

	if err := <-mount; err != nil {
		t.Errorf("mount: %v", err)
	}
	if err := <-umount; err != nil {
		t.Errorf("umount: %v", err)
	}
}

// After a signal, only umount can start.
func TestJobAfterSignal(t *testing.T) {
	endingContext(t)()
	calls := fakePrograms(t, map[string]string{"dd": "", "mount": "", "umount": ""})

	for _, program := range []string{"dd", "mount"} {
		if err := (job{program: program}).run(); !errors.Is(err, context.Canceled) {
			t.Errorf("error of %v: %v, want %v", program, err, context.Canceled)
		}
	}
	if err := (job{program: "umount", args: []string{"dev"}}).run(); err != nil {
		t.Error(err)
	}
	if diff := cmp.Diff([]string{"umount dev"}, calls()); diff != "" {
		t.Errorf("programs (-want +got):\n%s", diff)
	}
}

// A process that a postbuild command left running keeps the output open.
func TestJobEndsBeforeItsChild(t *testing.T) {
	setFlag(t, &waitDelay, 50*time.Millisecond)
	pid := filepath.Join(t.TempDir(), "pid")
	fakePrograms(t, map[string]string{"dd": `/bin/sleep 60 & echo $! > '` + pid + `'; echo done`})
	t.Cleanup(func() {
		if n, err := strconv.Atoi(strings.TrimSpace(readFile(t, pid))); err != nil {
			t.Error(err)
		} else if err := syscall.Kill(n, syscall.SIGKILL); err != nil {
			t.Error(err)
		}
	})
	logged := captureLog(t, log.INFO)

	start := time.Now()
	if err := (job{program: "dd", out: log.INFO, err: log.ERROR}).run(); err != nil {
		t.Errorf("error %v, want none", err)
	}
	if d := time.Since(start); d > 30*time.Second {
		t.Errorf("vmbetter waited %v for the child", d)
	}
	if diff := cmp.Diff([]string{"INFO dd: done"}, logged()); diff != "" {
		t.Errorf("log (-want +got):\n%s", diff)
	}
}

// Bug: the error of a program was only its exit status, also when no log had the
// reason.
func TestJobErrors(t *testing.T) {
	tests := []struct {
		name   string
		job    job
		level  log.Level // of the log
		script string
		want   string
	}{
		{"reason", job{program: "dd", err: log.INFO}, log.INFO, `echo "no space" >&2; exit 3`, "dd: exit status 3: no space"},
		{"last lines", job{program: "dd", name: "copy", err: log.DEBUG}, log.ERROR,
			`for i in 1 2 3 4 5 6 7; do echo $i >&2; done; exit 1`, "copy: exit status 1: 3\n4\n5\n6\n7"},
		{"no reason", job{program: "dd", err: log.INFO}, log.ERROR, "exit 4", "dd: exit status 4"},
		{"reason in the log", job{program: "dd", err: log.ERROR}, log.ERROR, `echo "no space" >&2; exit 3`, "dd: exit status 3"},
		{"reason in no log", job{program: "dd", err: log.ERROR}, log.FATAL, `echo "no space" >&2; exit 3`, "dd: exit status 3: no space"},
		{"success", job{program: "dd", err: log.INFO}, log.FATAL, "echo hint >&2", ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakePrograms(t, map[string]string{"dd": tt.script})
			captureLog(t, tt.level)

			var got string
			if err := tt.job.run(); err != nil {
				got = err.Error()
			}
			if got != tt.want {
				t.Errorf("error %q, want %q", got, tt.want)
			}
		})
	}
}

// tail keeps the end of what it gets.
func TestTail(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		var last tail
		var all string
		for _, s := range rapid.SliceOf(rapid.StringN(0, 40, -1)).Draw(t, "writes") {
			s = strings.Repeat(s, 50)
			if n, err := last.Write([]byte(s)); n != len(s) || err != nil {
				t.Fatalf("Write = %v, %v, want %v", n, err, len(s))
			}
			all += s
		}
		if want := all[max(0, len(all)-tailSize):]; string(last) != want {
			t.Errorf("tail = %q, want %q", last, want)
		}
	})
}
