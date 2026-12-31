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
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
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
// of its pipeline, and the pipeline stayed in the list.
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
	waitForPipeline(t, plumber)
	polltest.Until(t, "the source has no reader", func() bool { return named(plumber, "foo").NumReaders() == 0 })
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

// TestPipelineDeleteLogsNoError checks that the end of the read of a process is
// not an error when a delete causes it.
func TestPipelineDeleteLogsNoError(t *testing.T) {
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
	untilEnded(t, others)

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
	if got := count(errStageStopped.Error()); got != 0 {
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

// TestPlumbRemovedFIFO checks that the log gets the error of a FIFO, because
// Plumb does not wait for its open.
func TestPlumbRemovedFIFO(t *testing.T) {
	count := logged(t)
	plumber, fifo := plumbFIFO(t)

	if err := os.Remove(fifo); err != nil {
		t.Fatal(err)
	}
	untilLogged(t, count, "open "+fifo+": no such file or directory")
	waitForPipeline(t, plumber)
}

// running reports whether a process has arg in its command line. A zombie has
// no command line.
func running(t *testing.T, arg string) bool {
	t.Helper()

	files, err := filepath.Glob("/proc/[0-9]*/cmdline")
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		// a process that is gone has no file
		data, _ := os.ReadFile(file)
		if slices.Contains(strings.Split(string(data), "\x00"), arg) {
			return true
		}
	}

	return false
}

// Bug: Plumb returned no error for a process that did not start or a file that
// did not open.
func TestPlumbStartErrors(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "script")
	if err := os.WriteFile(script, []byte("#!/no/such/interpreter\n"), 0755); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(dir, "missing", "output")

	for _, tt := range []struct {
		name       string
		production []string
		want       string
	}{
		{"process", []string{"foo", script}, "fork/exec " + script + ": no such file or directory"},
		{"process after a process", []string{"sleep 61.5", script, "foo"}, "fork/exec " + script + ": no such file or directory"},
		{"file in a missing folder", []string{"foo", "file://" + missing}, "open " + missing + ": no such file or directory"},
		{"file after processes", []string{"sleep 61.5", "cat", "file://" + dir}, "open " + dir + ": is a directory"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			others := goleak.IgnoreCurrent()
			plumber := New(nil)

			if err := plumber.Plumb(tt.production...); err == nil || err.Error() != tt.want {
				t.Errorf("Plumb returned %v, want %q", err, tt.want)
			}
			if got := plumber.Pipelines(); len(got) != 0 {
				t.Errorf("pipelines after the error: %q, want none", got)
			}
			if got := plumber.Pipes(); len(got) != 0 {
				t.Errorf("%d pipes after the error, want none", len(got))
			}
			polltest.Until(t, "the processes end", func() bool { return !running(t, "61.5") })
			// the goroutine that reaps a process also ends
			polltest.Until(t, "the goroutines end", func() bool { return goleak.Find(others) == nil })
		})
	}
}

// TestPipelineDeleteDuringPlumb deletes pipelines while they start.
func TestPipelineDeleteDuringPlumb(t *testing.T) {
	plumber := New(nil)

	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
				plumber.PipelineDeleteAll()
			}
		}
	}()

	for i := 0; i < 50; i++ {
		if err := plumber.Plumb("sleep 61.6", "cat", fmt.Sprintf("dst%d", i)); err != nil {
			t.Errorf("Plumb returned error: %v", err)
		}
	}
	waitForPipeline(t, plumber)
	close(stop)
	<-done

	polltest.Until(t, "the processes end", func() bool { return !running(t, "61.6") })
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
			polltest.Within(t, "the end of the source", func() { <-pl.stages[0].ended })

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
			polltest.Within(t, "the end of the source", func() { <-pl.stages[0].ended })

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

// makeGate makes a FIFO that a process of a pipeline waits for, and returns its
// path and a function that ends the wait.
func makeGate(t *testing.T) (string, func()) {
	t.Helper()

	gate := filepath.Join(t.TempDir(), "gate")
	if err := syscall.Mkfifo(gate, 0600); err != nil {
		t.Fatal(err)
	}

	return gate, func() {
		t.Helper()
		polltest.Within(t, "the write to the gate", func() {
			if err := os.WriteFile(gate, []byte("go\n"), 0600); err != nil {
				t.Error(err)
			}
		})
	}
}

// stdinLines lines of stdinLine bytes, with the newline, fill the stdin of a
// process that does not read it.
const (
	stdinLines = 64
	stdinLine  = 1024
)

// untilEnded waits until the goroutines of the pipelines of a test end. The
// goroutine that reaps a process is one of them.
func untilEnded(t *testing.T, others goleak.Option) {
	t.Helper()

	polltest.Until(t, "the goroutines of the pipelines end", func() bool { return goleak.Find(others) == nil })
}

// expectFile compares the text of a file.
func expectFile(t *testing.T, path, want string) {
	t.Helper()

	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(want, string(got)); diff != "" {
		t.Errorf("%s mismatch (-want +got):\n%s", filepath.Base(path), diff)
	}
}

// Bug: the end of one stage ended all stages, so the last stage lost values.
func TestPipelineEnds(t *testing.T) {
	const values = 1000
	seq := fmt.Sprintf("seq 0 %d", values-1)
	all := strings.Join(numbers(values), "")

	for _, tt := range []struct {
		name   string
		stages []string // the last stage, a file, is not in it
		want   string
	}{
		{"one value", []string{"printf hello", "cat"}, "hello\n"},
		{"many values", []string{seq, "cat", "cat"}, all},
		{"named pipe in the middle", []string{seq, "mid", "cat"}, all},
		{"no value", []string{"true", "cat"}, ""},
		{"middle stage ends early", []string{seq, "head -n 1", "cat"}, "0\n"},
		{"source without an end", []string{"yes 61.1", "cat", "mid", "head -n 2"}, "61.1\n61.1\n"},
		{"output at the end of the input", []string{seq, "wc -l"}, fmt.Sprintf("%d\n", values)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			others := goleak.IgnoreCurrent()
			path := filepath.Join(t.TempDir(), "output")
			plumber := New(nil)

			for i := 0; i < 5; i++ {
				if err := plumber.Plumb(append(slices.Clone(tt.stages), "file://"+path)...); err != nil {
					t.Fatalf("Plumb returned error: %v", err)
				}
				waitForPipeline(t, plumber)
			}

			expectFile(t, path, strings.Repeat(tt.want, 5))
			untilEnded(t, others)
			if err := plumber.PipeDeleteAll(); err != nil {
				t.Errorf("PipeDeleteAll returned error: %v", err)
			}
		})
	}
}

// TestPipelineSlowLastStage checks that the last stage gets each value when it
// starts to read after the first stage ended.
func TestPipelineSlowLastStage(t *testing.T) {
	others := goleak.IgnoreCurrent()
	path := filepath.Join(t.TempDir(), "output")
	gate, open := makeGate(t)
	plumber := New(nil)

	source := `sh -c "echo a; echo b; echo c" 61.2`
	if err := plumber.Plumb(source, `sh -c "read x < `+gate+`; cat > `+path+`"`); err != nil {
		t.Fatalf("Plumb returned error: %v", err)
	}
	polltest.Until(t, "the first stage ends", func() bool { return !running(t, "61.2") })
	if got := len(plumber.Pipelines()); got != 1 {
		t.Errorf("%d pipelines before the end of the last stage, want 1", got)
	}

	open()
	waitForPipeline(t, plumber)
	expectFile(t, path, "a\nb\nc\n")
	untilEnded(t, others)
}

// TestPipelineSlowPipeReader checks that a named pipe in the last stage gives
// each value to a slow reader.
func TestPipelineSlowPipeReader(t *testing.T) {
	plumber := New(nil)
	r := plumber.NewReader("bar")
	t.Cleanup(r.Close)

	for i := 0; i < 20 && !t.Failed(); i++ {
		if err := plumber.Plumb(`sh -c "echo 0; echo 1; echo 2" 61.3`, "bar"); err != nil {
			t.Fatalf("Plumb returned error: %v", err)
		}
		polltest.Until(t, "the first stage ends", func() bool { return !running(t, "61.3") })
		readOrdered(t, r, 3)
		waitForPipeline(t, plumber)
	}
}

// TestPipelineSlowReaderInTheMiddle checks that a named pipe in the middle gives
// its last value to a slow stage after the input of the pipe ended.
func TestPipelineSlowReaderInTheMiddle(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "in")
	want := strings.Repeat(strings.Repeat("x", stdinLine-1)+"\n", stdinLines+2)
	if err := os.WriteFile(in, []byte(want), 0600); err != nil {
		t.Fatal(err)
	}

	for i := 0; i < 5; i++ {
		others := goleak.IgnoreCurrent()
		out := filepath.Join(dir, fmt.Sprintf("out%d", i))
		gate, open := makeGate(t)
		plumber := New(nil)

		if err := plumber.Plumb("cat "+in, "mid", `sh -c "read x < `+gate+`; cat > `+out+`"`); err != nil {
			t.Fatalf("Plumb returned error: %v", err)
		}
		// one value blocks in the write to the last stage, and one in the pipe
		polltest.Until(t, "the pipe has each value", func() bool { return named(plumber, "mid").NumMessages() == stdinLines+2 })
		polltest.Until(t, "the first stage ends", func() bool { return !running(t, in) })

		open()
		waitForPipeline(t, plumber)
		expectFile(t, out, want)
		untilEnded(t, others)
	}
}

// TestPipelineClosedStdin checks that a process that does not read its input any
// more ends the stages before it, and still finishes its work.
func TestPipelineClosedStdin(t *testing.T) {
	count := logged(t)
	others := goleak.IgnoreCurrent()
	path := filepath.Join(t.TempDir(), "output")
	gate, open := makeGate(t)
	plumber := New(nil)

	if err := plumber.Plumb("yes 61.4", `sh -c "exec <&-; read x < `+gate+`; echo done"`, "file://"+path); err != nil {
		t.Fatalf("Plumb returned error: %v", err)
	}
	untilLogged(t, count, "broken pipe")
	polltest.Until(t, "the first stage ends", func() bool { return !running(t, "61.4") })

	open()
	waitForPipeline(t, plumber)
	expectFile(t, path, "done\n")
	untilEnded(t, others)
}

// TestPipelineChildKeepsStdin checks that a process that ends also ends the
// stages before it when a child still has its stdin.
func TestPipelineChildKeepsStdin(t *testing.T) {
	count := logged(t)
	others := goleak.IgnoreCurrent()
	childGate, endChild := makeGate(t)
	gate, open := makeGate(t)
	plumber := New(nil)

	line := strings.Repeat("y", stdinLine-1)
	last := `sh -c "exec 3<&0; (read x < ` + childGate + `) 2>/dev/null & read x < ` + gate + `"`
	if err := plumber.Plumb("yes "+line, "mid", last); err != nil {
		t.Fatalf("Plumb returned error: %v", err)
	}
	// the write to the last stage blocks, because nothing reads it
	polltest.Until(t, "the stdin of the last stage is full", func() bool { return named(plumber, "mid").NumMessages() >= stdinLines+2 })

	open()
	waitForPipeline(t, plumber)
	untilEnded(t, others)
	if running(t, line) {
		t.Error("the first stage still runs")
	}
	// the end of the process, not an error, closed its stdin
	if got := count("file already closed"); got != 0 {
		t.Errorf("%d log lines for a closed stdin, want 0", got)
	}
	endChild()
}

// TestPipelineChildKeepsStdout checks that a process that ends also ends the
// stages before it when a child still has its stdout.
func TestPipelineChildKeepsStdout(t *testing.T) {
	others := goleak.IgnoreCurrent()
	gate, open := makeGate(t)
	plumber := New(nil)
	r := plumber.NewReader("bar")
	t.Cleanup(r.Close)

	if err := plumber.Plumb("sleep 62.1", `sh -c "cat `+gate+` & exit 0"`, "bar"); err != nil {
		t.Fatalf("Plumb returned error: %v", err)
	}
	polltest.Until(t, "the first stage ends", func() bool { return !running(t, "62.1") })
	if got := len(plumber.Pipelines()); got != 1 {
		t.Errorf("%d pipelines before the end of the child, want 1", got)
	}

	open()
	polltest.Within(t, "the output of the child", func() {
		if got := <-r.C; got != "go\n" {
			t.Errorf("read %q, want %q", got, "go\n")
		}
	})
	waitForPipeline(t, plumber)
	r.Close()
	untilEnded(t, others)
}

// TestPipelineLongLineEndsProcess checks that a line that is too long ends a
// process that does not exit by itself.
func TestPipelineLongLineEndsProcess(t *testing.T) {
	count := logged(t)
	others := goleak.IgnoreCurrent()
	long := filepath.Join(t.TempDir(), "long")
	if err := os.WriteFile(long, []byte(strings.Repeat("x", TOKEN_MAX+1)), 0600); err != nil {
		t.Fatal(err)
	}
	gate, open := makeGate(t)
	plumber := New(nil)

	// the last stage goes on, so its end does not end the first stage
	if err := plumber.Plumb(`sh -c "cat `+long+`; exec sleep 62.2" 62.2`, `sh -c "read x < `+gate+`"`); err != nil {
		t.Fatalf("Plumb returned error: %v", err)
	}
	untilLogged(t, count, "bufio.Scanner: token too long")
	polltest.Until(t, "the first stage ends", func() bool { return !running(t, "62.2") })

	open()
	waitForPipeline(t, plumber)
	untilEnded(t, others)
}

// TestDeleteSourcePipeFullOutput checks that the delete of the source pipe is the
// end of the input for the stages after it.
func TestDeleteSourcePipeFullOutput(t *testing.T) {
	const values = 200
	others := goleak.IgnoreCurrent()
	path := filepath.Join(t.TempDir(), "output")
	plumber := New(nil)
	plumbAndWait(t, plumber, "foo", "cat", "mid", "file://"+path)

	for i := 0; i < values; i++ {
		plumber.Write("foo", strconv.Itoa(i))
	}
	if err := plumber.PipeDeleteAfterWrites("foo"); err != nil {
		t.Fatalf("PipeDeleteAfterWrites returned error: %v", err)
	}
	waitForPipeline(t, plumber)
	expectFile(t, path, strings.Join(numbers(values), ""))
	untilEnded(t, others)
}

// TestPipelineDeleteInTheMiddle deletes pipelines whose stages are blocked.
func TestPipelineDeleteInTheMiddle(t *testing.T) {
	gate, open := makeGate(t)
	fifo, _ := makeGate(t)

	line := strings.Repeat("x", stdinLine-1)

	messages := func(n int64) func(t *testing.T, plumber *Plumber) {
		return func(t *testing.T, plumber *Plumber) {
			polltest.Until(t, fmt.Sprintf("%d messages", n), func() bool { return named(plumber, "mid").NumMessages() >= n })
		}
	}

	for _, tt := range []struct {
		name   string
		stages []string
		wait   func(t *testing.T, plumber *Plumber)
		runs   int
	}{
		// a delete races with the error of the blocked write
		{"write", []string{"yes " + line, "cat", "mid", "sleep 61.8"}, messages(stdinLines + 1), 100},
		{"read", []string{"sleep 61.8", "cat", "mid", "cat"}, messages(0), 1},
		{"open", []string{"yes " + line, "cat", "mid", "file://" + fifo}, messages(1), 1},
		{"child keeps stdout", []string{`sh -c "cat ` + gate + ` 2>/dev/null & exit 0" 61.8`, "cat", "mid"},
			func(t *testing.T, _ *Plumber) {
				polltest.Until(t, "the first process ends", func() bool { return !running(t, "61.8") })
			}, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			count := logged(t)
			others := goleak.IgnoreCurrent()

			for i := 0; i < tt.runs && !t.Failed(); i++ {
				plumber := New(nil)

				if err := plumber.Plumb(tt.stages...); err != nil {
					t.Fatalf("Plumb returned error: %v", err)
				}
				tt.wait(t, plumber)
				if got := len(plumber.Pipelines()); got != 1 {
					t.Errorf("%d pipelines before the delete, want 1", got)
				}

				if err := plumber.PipelineDelete(tt.stages...); err != nil {
					t.Fatalf("PipelineDelete returned error: %v", err)
				}
				waitForPipeline(t, plumber)
				untilEnded(t, others)
				for _, arg := range []string{line, "61.8"} {
					if running(t, arg) {
						t.Errorf("a process with the argument %.10q still runs", arg)
					}
				}
				for _, text := range []string{"broken pipe", "file already closed"} {
					if got := count(text); got != 0 {
						t.Errorf("%d log lines with %q, want 0", got, text)
					}
				}
			}
		})
	}

	// the child of the last case ends
	open()
}

// TestPlumbFIFOLateReaderAfterEnd checks that a value waits for the first reader
// of a FIFO also when its source ended.
func TestPlumbFIFOLateReaderAfterEnd(t *testing.T) {
	fifo, _ := makeGate(t)
	plumber := New(nil)

	if err := plumber.Plumb(`sh -c "echo late" 61.9`, "file://"+fifo); err != nil {
		t.Fatalf("Plumb returned error: %v", err)
	}
	polltest.Until(t, "the first stage ends", func() bool { return !running(t, "61.9") })

	polltest.Within(t, "the read of the FIFO", func() {
		if got, err := os.ReadFile(fifo); err != nil || string(got) != "late\n" {
			t.Errorf("read %q, %v from the FIFO, want %q", got, err, "late\n")
		}
	})
	waitForPipeline(t, plumber)
}
