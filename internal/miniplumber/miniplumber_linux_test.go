// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package miniplumber

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/internal/testenv"
)

// TestPlumbFileTerminalFinishesBeforeRemoval uses a full FIFO to hold the
// final file write and checks that the pipeline stays until the write is done.
func TestPlumbFileTerminalFinishesBeforeRemoval(t *testing.T) {
	fifo := filepath.Join(t.TempDir(), "fifo")
	if err := syscall.Mkfifo(fifo, 0600); err != nil {
		t.Fatal(err)
	}

	fd, err := syscall.Open(fifo, syscall.O_RDWR|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.Close(fd)

	filled := 0
	for _, size := range []int{4096, 1} {
		buf := make([]byte, size)
		for {
			n, err := syscall.Write(fd, buf)
			if errors.Is(err, syscall.EAGAIN) {
				break
			} else if err != nil {
				t.Fatal(err)
			}
			filled += n
		}
	}

	plumber := New(nil)
	if err := plumber.Plumb("printf hello", "file://"+fifo); err != nil {
		t.Fatalf("Plumb returned error: %v", err)
	}

	deadline := time.After(500 * time.Millisecond)
	for waiting := true; waiting; {
		if len(plumber.Pipelines()) == 0 {
			t.Fatal("pipeline was removed before the file terminal wrote its data")
		}
		select {
		case <-deadline:
			waiting = false
		case <-time.After(time.Millisecond):
		}
	}

	want := filled + len("hello\n")
	got := make([]byte, 0, want)
	buf := make([]byte, 4096)
	readDeadline := time.Now().Add(TIMEOUT)
	for len(got) < want {
		n, err := syscall.Read(fd, buf)
		if errors.Is(err, syscall.EAGAIN) {
			if time.Now().After(readDeadline) {
				t.Fatalf("read %d of %d bytes from the FIFO", len(got), want)
			}
			time.Sleep(time.Millisecond)
			continue
		} else if err != nil {
			t.Fatal(err)
		}
		got = append(got, buf[:n]...)
	}

	if tail := string(got[filled:]); tail != "hello\n" {
		t.Fatalf("file terminal wrote %q, want %q", tail, "hello\n")
	}

	waitForPipeline(t, plumber)
}

// gone reports whether no process has pid. A zombie still has its PID.
func gone(pid int) bool {
	return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
}

// zombies returns the PIDs of this process's children that have exited but
// were never waited for.
func zombies(t *testing.T) []int {
	t.Helper()

	return children(t, func(state string) bool { return state == "Z" })
}

// children returns the PIDs of this process's children whose state matches.
func children(t *testing.T, match func(state string) bool) []int {
	t.Helper()

	stats, err := filepath.Glob("/proc/[0-9]*/stat")
	if err != nil {
		t.Fatal(err)
	}

	var res []int
	for _, stat := range stats {
		data, err := os.ReadFile(stat)
		if err != nil {
			// the process is gone
			continue
		}

		// pid (comm) state ppid ...; comm may contain spaces and parentheses
		s := string(data)
		i := strings.LastIndex(s, ")")
		if i < 0 {
			continue
		}

		var state string
		var ppid int
		if _, err := fmt.Sscan(s[i+1:], &state, &ppid); err != nil {
			continue
		}

		if ppid == os.Getpid() && match(state) {
			pid, _ := strconv.Atoi(filepath.Base(filepath.Dir(stat)))
			res = append(res, pid)
		}
	}

	return res
}

// TestPlumbProcessIsReaped checks that the process of a deleted pipeline is
// waited for, and is gone by the time the pipeline is no longer listed.
func TestPlumbProcessIsReaped(t *testing.T) {
	testenv.RequireCommands(t, "cat")

	p := New(nil)

	if err := p.Plumb("in", "cat", "out"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the pipeline to start", func() bool {
		return len(p.Pipes()) == 2 && getPipe(t, p, "in").NumReaders() == 1
	})

	live := children(t, func(state string) bool { return state != "Z" })
	if len(live) == 0 {
		t.Fatal("found no child process for the pipeline")
	}

	if err := p.PipelineDelete("in", "cat", "out"); err != nil {
		t.Fatal(err)
	}
	waitForPipeline(t, p)

	if z := zombies(t); len(z) != 0 {
		t.Fatalf("pipeline left zombie processes: %v", z)
	}
	for _, pid := range live {
		if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
			t.Errorf("child process %v is still alive: %v", pid, err)
		}
	}
}

// Bug: a process in the last stage that exited stayed a zombie until the delete
// of its pipeline.
func TestLastProcessIsReapedAtExit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pid")
	plumber := New(nil)

	if err := plumber.Plumb("foo", `sh -c "echo $$ > `+path+`"`); err != nil {
		t.Fatalf("Plumb returned error: %v", err)
	}

	var pid int
	polltest.Until(t, "the process writes its PID", func() bool {
		data, _ := os.ReadFile(path)
		line, ok := strings.CutSuffix(string(data), "\n")
		pid, _ = strconv.Atoi(line)
		return ok
	})
	polltest.Until(t, "the process is reaped", func() bool { return gone(pid) })

	if got := len(plumber.Pipelines()); got != 1 {
		t.Errorf("%d pipelines after the exit of the last process, want 1", got)
	}
	if err := plumber.PipelineDeleteAll(); err != nil {
		t.Fatalf("PipelineDeleteAll returned error: %v", err)
	}
	waitForPipeline(t, plumber)
}

// TestPipelineKeepsStderr checks that the log gets the stderr of a child that
// outlives the process of its pipeline.
func TestPipelineKeepsStderr(t *testing.T) {
	count := logged(t)
	gate := filepath.Join(t.TempDir(), "gate")
	if err := syscall.Mkfifo(gate, 0600); err != nil {
		t.Fatal(err)
	}

	plumber := New(nil)
	if err := plumber.Plumb(`sh -c "(read x < `+gate+`; echo oops >&2) > /dev/null & exit 0"`, "bar"); err != nil {
		t.Fatalf("Plumb returned error: %v", err)
	}
	waitForPipeline(t, plumber)

	polltest.Within(t, "the write to the gate", func() {
		if err := os.WriteFile(gate, []byte("go\n"), 0600); err != nil {
			t.Error(err)
		}
	})
	untilLogged(t, count, "/sh: oops")
}

// TestPipelineDeleteKeepsStdoutOpen checks that a delete does not close the
// stdout of a process while the pipeline reads it.
func TestPipelineDeleteKeepsStdoutOpen(t *testing.T) {
	count := logged(t)
	others := goleak.IgnoreCurrent()
	plumber := New(nil)

	for i := 0; i < 50; i++ {
		plumbAndWait(t, plumber, fmt.Sprintf("src%d", i), "sleep 60", "dst")
	}
	if err := plumber.PipelineDeleteAll(); err != nil {
		t.Fatalf("PipelineDeleteAll returned error: %v", err)
	}
	waitForPipeline(t, plumber)
	polltest.Until(t, "the goroutines of the pipelines end", func() bool { return goleak.Find(others) == nil })

	if got := count("file already closed"); got != 0 {
		t.Errorf("%d log lines for a closed stdout, want 0", got)
	}
}

// plumbFIFO makes a FIFO and a pipeline from the pipe foo to it, and waits for
// the pipeline to read foo.
func plumbFIFO(t *testing.T) (*Plumber, string) {
	t.Helper()

	fifo := filepath.Join(t.TempDir(), "fifo")
	if err := syscall.Mkfifo(fifo, 0600); err != nil {
		t.Fatal(err)
	}

	plumber := New(nil)
	plumbAndWait(t, plumber, "foo", "file://"+fifo)

	return plumber, fifo
}

// Bug: the open of a FIFO with no reader blocked, so the pipeline never went
// away.
func TestPipelineDeleteFIFOWithoutReader(t *testing.T) {
	count := logged(t)
	plumber, fifo := plumbFIFO(t)
	t.Cleanup(func() {
		if len(plumber.Pipelines()) == 0 {
			return
		}

		// a reader ends the blocked open
		fd, err := syscall.Open(fifo, syscall.O_RDONLY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer syscall.Close(fd)
		waitForPipeline(t, plumber)
	})

	if err := plumber.PipelineDeleteAll(); err != nil {
		t.Fatalf("PipelineDeleteAll returned error: %v", err)
	}
	polltest.Until(t, "the pipeline goes away", func() bool { return len(plumber.Pipelines()) == 0 })

	// the delete is not an error of the FIFO
	if got := count(errPipelineDeleted.Error()); got != 0 {
		t.Errorf("%d log lines for the open of the FIFO, want 0", got)
	}
}

// TestOpenRemovedFIFO checks that a FIFO that goes away before it has a reader
// does not become a regular file.
func TestOpenRemovedFIFO(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fifo")

	f, err := openFIFO(path, make(chan struct{}))
	if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("openFIFO returned %v, want %v", err, os.ErrNotExist)
	}
	if err == nil {
		f.Close()
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Lstat after openFIFO returned %v, want %v", err, os.ErrNotExist)
	}
}

// TestFileTerminalErrorAfterDone checks that the log gets an open error also when
// the pipeline is done before the open.
func TestFileTerminalErrorAfterDone(t *testing.T) {
	count := logged(t)
	pl := &pipeline{done: make(chan bool)}
	pl.cancel()

	path := filepath.Join(t.TempDir(), "missing", "output")
	pl.fileTerminal(path, nil)
	untilLogged(t, count, "open "+path+": no such file or directory")
}

// TestPlumbFIFOLateReader checks that a value waits for the first reader of a
// FIFO.
func TestPlumbFIFOLateReader(t *testing.T) {
	plumber, fifo := plumbFIFO(t)
	plumber.Write("foo", "late")

	var got string
	polltest.Within(t, "the read of the FIFO", func() {
		f, err := os.Open(fifo)
		if err != nil {
			t.Error(err)
			return
		}
		defer f.Close()

		buf := make([]byte, len("late\n"))
		if _, err := io.ReadFull(f, buf); err != nil {
			t.Error(err)
		}
		got = string(buf)
	})
	if got != "late\n" {
		t.Errorf("read %q from the FIFO, want %q", got, "late\n")
	}

	if err := plumber.PipelineDeleteAll(); err != nil {
		t.Fatalf("PipelineDeleteAll returned error: %v", err)
	}
	waitForPipeline(t, plumber)
}

// A pipeline that ended with no value waits for a delete, or for the first
// reader of its FIFO, which gets EOF.
func TestPlumbFIFOReaderAfterEnd(t *testing.T) {
	for _, tt := range []struct {
		name   string
		source string
		end    func(t *testing.T, plumber *Plumber)
	}{
		{"process", "true", func(*testing.T, *Plumber) {}},
		{"pipe", "foo", func(t *testing.T, plumber *Plumber) {
			polltest.Until(t, "the pipeline reads foo", func() bool { return plumber.PipeDelete("foo") == nil })
		}},
	} {
		start := func(t *testing.T) (*Plumber, string) {
			fifo := filepath.Join(t.TempDir(), "fifo")
			if err := syscall.Mkfifo(fifo, 0600); err != nil {
				t.Fatal(err)
			}

			plumber := New(nil)
			if err := plumber.Plumb(tt.source, "file://"+fifo); err != nil {
				t.Fatalf("Plumb returned error: %v", err)
			}
			plumber.lock.Lock()
			pl := plumber.pipelines[tt.source+" file://"+fifo]
			plumber.lock.Unlock()

			tt.end(t, plumber)
			polltest.Within(t, "the end of the source", func() { <-pl.done })

			return plumber, fifo
		}

		t.Run(tt.name+", read", func(t *testing.T) {
			plumber, fifo := start(t)

			polltest.Within(t, "the read of the FIFO", func() {
				if got, err := os.ReadFile(fifo); err != nil || len(got) != 0 {
					t.Errorf("read %q and error %v from the FIFO, want the end of the file", got, err)
				}
			})
			waitForPipeline(t, plumber)
		})

		t.Run(tt.name+", delete", func(t *testing.T) {
			plumber, _ := start(t)

			if err := plumber.PipelineDeleteAll(); err != nil {
				t.Fatalf("PipelineDeleteAll returned error: %v", err)
			}
			waitForPipeline(t, plumber)
		})
	}
}

// Bug: a write to a FIFO whose reader does not read blocked, so the pipeline
// never went away.
func TestPipelineDeleteBlockedFIFO(t *testing.T) {
	for _, tt := range []struct {
		name   string
		remove func(t *testing.T, plumber *Plumber, fifo string) error
	}{
		{"by name", func(_ *testing.T, plumber *Plumber, fifo string) error {
			return plumber.PipelineDelete("foo", "file://"+fifo)
		}},
		{"all, after the source ended", func(t *testing.T, plumber *Plumber, fifo string) error {
			plumber.lock.Lock()
			pl := plumber.pipelines["foo file://"+fifo]
			plumber.lock.Unlock()

			if err := plumber.PipeDelete("foo"); err != nil {
				return err
			}
			polltest.Within(t, "the end of the source", func() { <-pl.done })

			return plumber.PipelineDeleteAll()
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			count := logged(t)
			plumber, fifo := plumbFIFO(t)

			fd, err := syscall.Open(fifo, syscall.O_RDONLY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
			if err != nil {
				t.Fatal(err)
			}
			// the close also ends a blocked write
			defer syscall.Close(fd)

			// more than a FIFO holds, so the write blocks after its first bytes
			plumber.Write("foo", strings.Repeat("x", 2*TOKEN_MAX))
			polltest.Until(t, "the write starts", func() bool {
				n, _ := syscall.Read(fd, make([]byte, 1))
				return n == 1
			})

			if err := tt.remove(t, plumber, fifo); err != nil {
				t.Fatalf("delete returned error: %v", err)
			}
			polltest.Until(t, "the pipeline goes away", func() bool { return len(plumber.Pipelines()) == 0 })

			if got := count("i/o timeout"); got != 0 {
				t.Errorf("%d log lines for the end of the write, want 0", got)
			}
		})
	}
}

func TestPlumbFullDevice(t *testing.T) {
	count := logged(t)
	plumber := New(nil)

	if err := plumber.Plumb("printf hello", "file:///dev/full"); err != nil {
		t.Fatalf("Plumb returned error: %v", err)
	}
	waitForPipeline(t, plumber)
	untilLogged(t, count, "write /dev/full: no space left on device")
}
