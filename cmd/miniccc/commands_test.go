package main

import (
	"bytes"
	"encoding/gob"
	"errors"
	"math"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/internal/ron"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// After a command with stdin=<pipe> exits, miniccc must tell the server it is
// no longer reading the pipe; otherwise the server keeps routing data to a
// reader nobody drains.
// fakeServer connects the client to a fake server and returns the messages
// that the client sends to it. It also resets the process table.
func fakeServer(t *testing.T) <-chan *ron.Message {
	serverConn, clientConn := net.Pipe()
	t.Cleanup(func() {
		serverConn.Close()
		clientConn.Close()
	})

	setEncoder(gob.NewEncoder(clientConn))
	t.Cleanup(func() {
		// A command can return before the writer of its pipe has sent
		// PIPE_CLOSE_WRITER. The writer uses the encoder, so it must end
		// before the next test installs its own.
		waitFor(t, "pipe writers to close", func() bool {
			plumberLock.Lock()
			defer plumberLock.Unlock()
			return len(writerCount) == 0
		})
		setEncoder(nil)
	})

	newProcessTable(t)

	msgs := make(chan *ron.Message, 1024)
	go func() {
		dec := gob.NewDecoder(serverConn)
		for {
			time.Sleep(time.Duration(serverReadDelay.Load()))

			var m ron.Message
			if err := dec.Decode(&m); err != nil {
				return
			}
			msgs <- &m
		}
	}()

	return msgs
}

// runWithin runs the command and fails the test if it takes too long.
// serverReadDelay is how long the fake server waits before it reads each
// message, in nanoseconds. A test sets it to act as a slow link.
var serverReadDelay atomic.Int64

func runWithin(t *testing.T, d time.Duration, c *ron.Command) (stdout, stderr string, code int) {
	t.Helper()

	type result struct {
		stdout, stderr string
		code           int
	}

	done := make(chan result, 1)
	go func() {
		var r result
		r.stdout, r.stderr, r.code = runCommand(c)
		done <- r
	}()

	select {
	case r := <-done:
		return r.stdout, r.stderr, r.code
	case <-time.After(d):
		t.Fatalf("command %v did not return within %v", c.Command, d)
		return
	}
}

// gone reports whether the process has exited. A zombie counts as exited.
func gone(pid int) bool {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return true
	}
	// the state follows the command name, which is in parentheses
	s := string(b)
	return strings.HasPrefix(s[strings.LastIndex(s, ")")+2:], "Z")
}

// After a command with stdin=<pipe> exits, miniccc must tell the server it is
// no longer reading the pipe; otherwise the server keeps routing data to a
// reader nobody drains.
func TestRunCommandClosesStdinReaderOnExit(t *testing.T) {
	msgs := fakeServer(t)

	runCommand(&ron.Command{Command: []string{"true"}, Stdin: "foo"})

	timeout := time.After(2 * time.Second)
	for {
		select {
		case m := <-msgs:
			if m.Pipe == "foo" && m.PipeMode == ron.PIPE_CLOSE_READER {
				return
			}
		case <-timeout:
			t.Fatal("no PIPE_CLOSE_READER sent after command exited")
		}
	}
}

// A command with a timeout must not block the next commands for ever.
func TestRunCommandTimeout(t *testing.T) {
	fakeServer(t)

	start := time.Now()
	_, stderr, code := runWithin(t, 5*time.Second, &ron.Command{
		Command: []string{"sleep", "30"},
		Timeout: 200 * time.Millisecond,
	})

	if code != -1 {
		t.Errorf("exit code = %v, want -1", code)
	}
	if !strings.Contains(stderr, "timed out after 200ms") {
		t.Errorf("stderr = %q, want a timeout note", stderr)
	}
	if d := time.Since(start); d < 200*time.Millisecond {
		t.Errorf("returned after %v, before the timeout", d)
	}
}

// The shortest timeout works too.
func TestRunCommandTimeoutOneNanosecond(t *testing.T) {
	fakeServer(t)

	_, stderr, code := runWithin(t, 5*time.Second, &ron.Command{
		Command: []string{"sleep", "30"},
		Timeout: 1,
	})
	if code != -1 || !strings.Contains(stderr, "timed out") {
		t.Errorf("got %q %v", stderr, code)
	}
}

// A command that ends before its timeout is not touched.
func TestRunCommandTimeoutNotReached(t *testing.T) {
	fakeServer(t)

	stdout, stderr, code := runWithin(t, 5*time.Second, &ron.Command{
		Command: []string{"echo", "hi"},
		Timeout: time.Minute,
	})

	if stdout != "hi\n" || stderr != "" || code != 0 {
		t.Errorf("got %q %q %v", stdout, stderr, code)
	}
	if n := processCount(); n != 0 {
		t.Errorf("%v processes left in the table", n)
	}
}

// A background command can have a timeout too.
func TestRunCommandBackgroundTimeout(t *testing.T) {
	fakeServer(t)

	runWithin(t, 5*time.Second, &ron.Command{
		Command:    []string{"sleep", "30"},
		Background: true,
		Timeout:    200 * time.Millisecond,
	})

	waitForNoProcesses(t)
}

// processCount returns the size of the process table. It takes the client lock,
// because a background command of an earlier test can still end.
func processCount() int {
	client.Lock()
	defer client.Unlock()
	return len(client.Processes)
}

// waitForNoProcesses waits until the process table is empty, which is also
// when a background command no longer uses the client.
func waitForNoProcesses(t *testing.T) {
	t.Helper()

	waitFor(t, "process table to be empty", func() bool { return processCount() == 0 })
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()

	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %v", what)
}

// A foreground command is in the process table, so kill finds it.
func TestKillForegroundCommand(t *testing.T) {
	fakeServer(t)

	done := make(chan int, 1)
	go func() {
		_, _, code := runCommand(&ron.Command{Command: []string{"sleep", "30"}})
		done <- code
	}()

	var pid int
	waitFor(t, "process to be listed", func() bool {
		client.Lock()
		defer client.Unlock()
		for pid = range client.Processes {
			return true
		}
		return false
	})

	kill(pid)

	select {
	case code := <-done:
		if code != -1 {
			t.Errorf("exit code = %v, want -1", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("command still running after kill")
	}

	if n := processCount(); n != 0 {
		t.Errorf("%v processes left in the table", n)
	}
}

// Killing a command must also kill the processes that it started.
func TestKillReachesChildren(t *testing.T) {
	for _, bg := range []bool{false, true} {
		t.Run("background="+strconv.FormatBool(bg), func(t *testing.T) {
			fakeServer(t)

			pidFile := filepath.Join(t.TempDir(), "pid")
			c := &ron.Command{
				Command:    []string{"sh", "-c", "sleep 30 & echo $! > \"$0\"; wait", pidFile},
				Timeout:    time.Hour,
				Background: bg,
			}

			done := make(chan struct{})
			go func() {
				runCommand(c)
				close(done)
			}()

			var child int
			waitFor(t, "child pid", func() bool {
				b, err := os.ReadFile(pidFile)
				if err != nil || !strings.HasSuffix(string(b), "\n") {
					return false
				}
				child, err = strconv.Atoi(strings.TrimSpace(string(b)))
				return err == nil
			})
			// The shell writes the PID file before runCommand adds the shell
			// to the table, and kill only signals what is in the table.
			waitFor(t, "the shell in the process table", func() bool {
				client.Lock()
				defer client.Unlock()
				return len(client.Processes) == 1
			})
			t.Cleanup(func() {
				if p, err := os.FindProcess(child); err == nil {
					p.Kill()
				}
			})

			kill(-1)

			waitFor(t, "child to exit", func() bool { return gone(child) })
			<-done
			waitForNoProcesses(t)
		})
	}
}

// A timeout must also kill the processes that the command started, or the
// command still holds its output open.
func TestTimeoutReachesChildren(t *testing.T) {
	fakeServer(t)

	pidFile := filepath.Join(t.TempDir(), "pid")
	_, _, code := runWithin(t, 5*time.Second, &ron.Command{
		Command: []string{"sh", "-c", "sleep 30 & echo $! > \"$0\"; wait", pidFile},
		Timeout: 500 * time.Millisecond,
	})
	if code != -1 {
		t.Errorf("exit code = %v, want -1", code)
	}

	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	child, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "child to exit", func() bool { return gone(child) })
}

// A process that left the process group can keep the output open. The command
// must still return, so that the next command can start.
func TestRunCommandOutputHeldOpen(t *testing.T) {
	fakeServer(t)

	shortWaitDelay(t, 200*time.Millisecond)

	pidFile := filepath.Join(t.TempDir(), "pid")
	_, _, code := runWithin(t, 5*time.Second, &ron.Command{
		Command: []string{"sh", "-c", "setsid sleep 30 & echo $! > \"$0\"; wait", pidFile},
		Timeout: 300 * time.Millisecond,
	})
	if code != -1 {
		t.Errorf("exit code = %v, want -1", code)
	}

	killPidFile(t, pidFile)
}

// shortWaitDelay sets waitDelay to d for the test.
func shortWaitDelay(t *testing.T, d time.Duration) {
	t.Helper()

	old := waitDelay
	waitDelay = d
	t.Cleanup(func() { waitDelay = old })
}

// killPidFile kills the process whose PID a command wrote to path.
func killPidFile(t *testing.T, path string) {
	t.Helper()

	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	if p, err := os.FindProcess(pid); err == nil {
		p.Kill()
	}
}

// A command that starts a daemon ends with its own exit code, although the
// daemon keeps the output open.
func TestRunCommandDaemonExitCode(t *testing.T) {
	fakeServer(t)
	shortWaitDelay(t, 200*time.Millisecond)

	pidFile := filepath.Join(t.TempDir(), "pid")
	defer killPidFile(t, pidFile)

	stdout, stderr, code := runWithin(t, 5*time.Second, &ron.Command{
		Command: []string{"sh", "-c", "sleep 30 & echo $! > \"$0\"; echo started", pidFile},
	})
	if stdout != "started\n" || code != 0 {
		t.Errorf("got %q %v, want the output and exit code 0", stdout, code)
	}
	if !strings.Contains(stderr, "output was still open") {
		t.Errorf("stderr = %q, want a note about the open output", stderr)
	}
}

// A nonzero exit code does not hide the note about the lost output. The
// wait error is an exit error then, not exec.ErrWaitDelay.
func TestRunCommandDaemonNonzeroExit(t *testing.T) {
	fakeServer(t)
	shortWaitDelay(t, 200*time.Millisecond)

	pidFile := filepath.Join(t.TempDir(), "pid")
	defer killPidFile(t, pidFile)

	_, stderr, code := runWithin(t, 5*time.Second, &ron.Command{
		Command: []string{"sh", "-c", "sleep 30 & echo $! > \"$0\"; exit 7", pidFile},
	})
	if code != 7 {
		t.Errorf("exit code = %v, want 7", code)
	}
	if !strings.Contains(stderr, "output was still open") {
		t.Errorf("stderr = %q, want a note about the open output", stderr)
	}
}

// A command that ends with all its output read has no note.
func TestRunCommandNoNoteWhenDrained(t *testing.T) {
	fakeServer(t)

	for name, c := range map[string]*ron.Command{
		"captured": {Command: []string{"sh", "-c", "echo out; exit 3"}},
		"plumbed":  {Command: []string{"sh", "-c", "echo out; exit 3"}, Stdout: "out", Stderr: "err"},
	} {
		t.Run(name, func(t *testing.T) {
			_, stderr, code := runWithin(t, 5*time.Second, c)
			if code != 3 || stderr != "" {
				t.Errorf("got %q %v, want no note and exit code 3", stderr, code)
			}
		})
	}
}

// With a pipe for its output, a command that starts a daemon must return too.
func TestRunCommandPlumbedDaemon(t *testing.T) {
	msgs := fakeServer(t)
	shortWaitDelay(t, 200*time.Millisecond)

	pidFile := filepath.Join(t.TempDir(), "pid")
	defer killPidFile(t, pidFile)

	_, stderr, code := runWithin(t, 5*time.Second, &ron.Command{
		Command: []string{"sh", "-c", "sleep 30 & echo $! > \"$0\"; echo started", pidFile},
		Stdout:  "out",
		Stderr:  "err",
	})
	if code != 0 {
		t.Errorf("exit code = %v, want 0", code)
	}
	if !strings.Contains(stderr, "output was still open") {
		t.Errorf("stderr = %q, want a note about the open output", stderr)
	}

	var got strings.Builder
	waitFor(t, "data", func() bool {
		got.WriteString(pipeData(msgs, "out"))
		return got.String() == "started\n"
	})
}

// The agent must forward all output of a command. The command ends while a
// part of its output is still in the pipe. With StdoutPipe, Wait closed the
// pipe then, and that part was lost.
func TestRunCommandPlumbedKeepsTail(t *testing.T) {
	// a slow server, so that output is still in the pipe when the command ends
	serverReadDelay.Store(int64(time.Millisecond))
	t.Cleanup(func() { serverReadDelay.Store(0) })

	msgs := fakeServer(t)

	const lines = 300
	_, _, code := runWithin(t, 10*time.Second, &ron.Command{
		Command: []string{"sh", "-c", "head -c 300000 /dev/zero | tr '\\0' a | fold -w 1000"},
		Stdout:  "out",
	})
	if code != 0 {
		t.Fatalf("exit code = %v", code)
	}

	want := strings.Repeat(strings.Repeat("a", 1000)+"\n", lines)
	var got strings.Builder
	waitFor(t, "data", func() bool {
		got.WriteString(pipeData(msgs, "out"))
		return got.Len() >= len(want)
	})
	if got.String() != want {
		t.Errorf("got %d bytes, want %d", got.Len(), len(want))
	}
}

// The timeout must work while another goroutine holds client.Lock, as dial
// does while the client reconnects.
func TestTimeoutWhileClientLocked(t *testing.T) {
	fakeServer(t)

	pidFile := filepath.Join(t.TempDir(), "pid")

	client.Lock()
	var unlock sync.Once
	defer unlock.Do(client.Unlock)

	code := make(chan int, 1)
	go func() {
		_, _, c := runCommand(&ron.Command{
			Command: []string{"sh", "-c", "echo $$ > \"$0\"; exec sleep 30", pidFile},
			Timeout: 200 * time.Millisecond,
		})
		code <- c
	}()

	// runCommand cannot call Wait yet, so the killed command is a zombie
	waitFor(t, "the timeout to kill the command", func() bool {
		b, err := os.ReadFile(pidFile)
		if err != nil {
			return false
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
		return err == nil && gone(pid)
	})

	unlock.Do(client.Unlock)
	select {
	case c := <-code:
		if c != -1 {
			t.Errorf("exit code = %v, want -1", c)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("command did not return")
	}
}

// A timer that fires after its command ended must not mark the command as
// timed out.
func TestTimeoutIgnoresEndedCommand(t *testing.T) {
	fakeServer(t)

	// the timeout is long enough for the command to end first on a busy host
	afterEnd = func() { time.Sleep(1300 * time.Millisecond) }
	t.Cleanup(func() { afterEnd = nil })

	_, stderr, code := runWithin(t, 10*time.Second, &ron.Command{
		Command: []string{"true"},
		Timeout: time.Second,
	})
	if code != 0 || stderr != "" {
		t.Errorf("got %q %v, want no note and exit code 0", stderr, code)
	}
}

// A shell that exits 0 while its child keeps the output open still times out
// with exit code -1.
func TestTimeoutExitCode(t *testing.T) {
	fakeServer(t)

	_, stderr, code := runWithin(t, 5*time.Second, &ron.Command{
		Command: []string{"sh", "-c", "sleep 30 &"},
		Timeout: 300 * time.Millisecond,
	})
	if code != -1 || !strings.Contains(stderr, "timed out") {
		t.Errorf("got %q %v, want a note and exit code -1", stderr, code)
	}
}

// Output of a foreground command is capped, and the child must not block.
func TestRunCommandCapsOutput(t *testing.T) {
	fakeServer(t)

	old := maxOutput
	maxOutput = 1024
	defer func() { maxOutput = old }()

	for _, fd := range []string{"1", "2"} {
		t.Run("fd"+fd, func(t *testing.T) {
			stdout, stderr, code := runWithin(t, 10*time.Second, &ron.Command{
				Command: []string{"sh", "-c", "head -c 300000 /dev/zero | tr '\\0' a >&" + fd},
			})
			if code != 0 {
				t.Errorf("exit code = %v, want 0", code)
			}

			got := stdout
			if fd == "2" {
				got = stderr
			}
			if want := strings.Repeat("a", 1024) + "\n[output truncated after 1024 bytes]\n"; got != want {
				t.Errorf("got %d bytes %q", len(got), got[:min(len(got), 80)])
			}
		})
	}
}

// Output that fits is returned as is.
func TestRunCommandOutputUnderCap(t *testing.T) {
	fakeServer(t)

	old := maxOutput
	maxOutput = 3
	defer func() { maxOutput = old }()

	stdout, _, _ := runWithin(t, 5*time.Second, &ron.Command{Command: []string{"printf", "abc"}})
	if stdout != "abc" {
		t.Errorf("stdout = %q", stdout)
	}
}

// Nobody reads the output of a background command, so it must go to the null
// device and not to a buffer that grows.
func TestRunCommandBackgroundDiscardsOutput(t *testing.T) {
	fakeServer(t)

	out := filepath.Join(t.TempDir(), "out")
	runWithin(t, 5*time.Second, &ron.Command{
		Command:    []string{"sh", "-c", "o=$(readlink /proc/$$/fd/1); e=$(readlink /proc/$$/fd/2); echo $o $e > \"$0\"", out},
		Background: true,
	})

	waitFor(t, "output file", func() bool {
		b, _ := os.ReadFile(out)
		return string(b) == "/dev/null /dev/null\n"
	})
	waitForNoProcesses(t)
}

// A command that cannot start reports why.
func TestRunCommandStartFailure(t *testing.T) {
	fakeServer(t)

	// executable, but not a program: exec fails with "exec format error"
	bad := filepath.Join(t.TempDir(), "bad")
	if err := os.WriteFile(bad, []byte("not a program\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	for _, bg := range []bool{false, true} {
		t.Run("background="+strconv.FormatBool(bg), func(t *testing.T) {
			_, stderr, code := runWithin(t, 5*time.Second, &ron.Command{Command: []string{bad}, Background: bg})
			if code != -1 {
				t.Errorf("exit code = %v, want -1", code)
			}
			if !strings.Contains(stderr, "exec format error") {
				t.Errorf("stderr = %q", stderr)
			}
			if n := processCount(); n != 0 {
				t.Errorf("%v processes in the table", n)
			}
		})
	}
}

// pipeData returns the data that the client sent to the pipe.
func pipeData(msgs <-chan *ron.Message, pipe string) string {
	var sb strings.Builder
	for {
		select {
		case m := <-msgs:
			if m.Pipe == pipe && m.PipeMode == ron.PIPE_DATA {
				sb.WriteString(m.PipeData)
			}
		default:
			return sb.String()
		}
	}
}

// resetResponses empties the response queue now and when the test ends.
func resetResponses(t *testing.T) {
	t.Helper()

	client.Lock()
	client.Responses = nil
	client.Unlock()

	t.Cleanup(func() {
		setEncoder(nil)
		client.Lock()
		client.Responses = nil
		client.Unlock()
	})
}

// If a file the command needs does not arrive, the command must not run and the
// operator must see the error.
func TestProcessCommandSkipsCommandWhenFileFails(t *testing.T) {
	setupFiles(t)
	resetResponses(t)
	setEncoder(nil)

	marker := filepath.Join(t.TempDir(), "ran")
	processCommand(&ron.Command{
		ID:        7,
		FilesSend: []string{"a"},
		Command:   []string{"touch", marker},
	}, newSession(nil))

	if _, err := os.Stat(marker); err == nil {
		t.Fatal("command ran although its file failed")
	}

	r := client.Responses[0]
	if r.ExitCode != -1 || !r.RecordExitCode || !strings.Contains(r.Stderr, "a") {
		t.Fatalf("failure not reported: %+v", r)
	}
}

// A file the command should send back must report failure in the response.
func TestProcessCommandReportsSendFailure(t *testing.T) {
	resetResponses(t)
	newProcessTable(t)

	processCommand(&ron.Command{
		ID:        8,
		Command:   []string{"true"},
		FilesRecv: []string{"["}, // bad glob pattern
	}, newSession(nil))

	r := client.Responses[0]
	if r.ExitCode != -1 || !r.RecordExitCode || r.Stderr == "" {
		t.Fatalf("failure not reported: %+v", r)
	}
}

// A command that fails by itself keeps its own stderr next to the file error.
// The exit code is -1 for every transfer failure, as the help says.
func TestFailResponseKeepsStderr(t *testing.T) {
	r := &ron.Response{Stderr: "boom", ExitCode: 3}

	failResponse(r, errors.New("file x failed"))

	if r.Stderr != "boom\nfile x failed" || r.ExitCode != -1 || !r.RecordExitCode {
		t.Fatalf("unexpected response: %+v", r)
	}
}

// A command with no file trouble runs and reports its exit code.
func TestProcessCommandRunsCommand(t *testing.T) {
	resetResponses(t)
	newProcessTable(t)

	marker := filepath.Join(t.TempDir(), "ran")
	processCommand(&ron.Command{
		ID:      9,
		Command: []string{"touch", marker},
	}, newSession(nil))

	if _, err := os.Stat(marker); err != nil {
		t.Fatal("command did not run")
	}

	r := client.Responses[0]
	if r.ExitCode != 0 || !r.RecordExitCode || r.Stderr != "" {
		t.Fatalf("unexpected response: %+v", r)
	}
}

// Bug: a background command that could not start had no exit code.
func TestProcessCommandBackgroundExitCode(t *testing.T) {
	newProcessTable(t)
	setVar(t, f_path, t.TempDir())

	for name, want := range map[string]ron.Response{
		"nosuch-prog": {ExitCode: -1, RecordExitCode: true},
		"true":        {},
	} {
		resetResponses(t)
		processCommand(&ron.Command{Command: []string{name}, Background: true}, newSession(nil))

		r := client.Responses[0]
		if r.ExitCode != want.ExitCode || r.RecordExitCode != want.RecordExitCode || (r.Stderr != "") != want.RecordExitCode {
			t.Errorf("%v: response = %+v, want the exit code %v, recorded %v", name, *r, want.ExitCode, want.RecordExitCode)
		}
	}
	waitForNoProcesses(t)
}

// The connection test runs when the files arrived. It does not run, and does
// not hide the file error, when they did not.
func TestProcessCommandConnTest(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	test := &ron.ConnTest{Endpoint: "tcp://" + l.Addr().String(), Wait: time.Second}

	resetResponses(t)
	processCommand(&ron.Command{ID: 10, ConnTest: test}, newSession(nil))
	if r := client.Responses[0]; !strings.HasSuffix(r.Stdout, "| pass") {
		t.Fatalf("connection test did not run: %+v", r)
	}

	setupFiles(t)
	setEncoder(nil)
	processCommand(&ron.Command{ID: 11, ConnTest: test, FilesSend: []string{"a"}}, newSession(nil))
	if r := client.Responses[1]; r.Stdout != "" || r.Stderr == "" {
		t.Fatalf("connection test ran or hid the file error: %+v", r)
	}
}

// A handler of a lost connection must not take a command of the new
// connection. Each connection has its own queue.
func TestCommandHandlerKeepsOtherSessionCommands(t *testing.T) {
	resetResponses(t)

	oldS, newS := newSession(nil), newSession(nil)
	oldS.close()
	newS.queue(queued{cmd: &ron.Command{ID: 1}})

	commandHandler(oldS)

	if _, ok := newS.next(); !ok {
		t.Fatal("the old handler took the command of the new connection")
	}
}

// A handler of a lost connection runs no command. It leaves the commands in
// the queue, in order, and next gives none of them.
func TestCommandHandlerExitsWhenDone(t *testing.T) {
	resetResponses(t)

	s := newSession(nil)
	s.close()
	for id := 1; id <= 3; id++ {
		s.queue(queued{cmd: &ron.Command{ID: id}})
	}

	commandHandler(s)

	if q, ok := s.next(); ok {
		t.Fatalf("next gave command %v after the session ended", q.cmd.ID)
	}
	if got := pendingIDs(s); !reflect.DeepEqual(got, []int{1, 2, 3}) {
		t.Fatalf("queue is %v, want [1 2 3]", got)
	}

	client.Lock()
	defer client.Unlock()
	if len(client.Responses) != 0 {
		t.Fatalf("handler ran %v commands", len(client.Responses))
	}
}

// pendingIDs returns the IDs of the commands that wait in the queue of s.
func pendingIDs(s *session) []int {
	s.mu.Lock()
	defer s.mu.Unlock()

	var ids []int
	for _, q := range s.pending {
		ids = append(ids, q.cmd.ID)
	}

	return ids
}

// A line longer than the default scanner limit must go through the pipe.
func TestRunCommandPlumbedLongLine(t *testing.T) {
	msgs := fakeServer(t)

	line := strings.Repeat("a", 200000)
	_, _, code := runWithin(t, 10*time.Second, &ron.Command{
		Command: []string{"sh", "-c", "head -c 200000 /dev/zero | tr '\\0' a; printf '\\nnext\\n'"},
		Stdout:  "out",
	})
	if code != 0 {
		t.Fatalf("exit code = %v", code)
	}

	// Wait for the data, not for a message count. The close message is not
	// sent while a writer of an earlier test still uses the pipe.
	want := line + "\nnext\n"
	var got strings.Builder
	waitFor(t, "data", func() bool {
		got.WriteString(pipeData(msgs, "out"))
		return got.Len() >= len(want)
	})
	if got.String() != want {
		t.Errorf("got %d bytes, want %d", got.Len(), len(want))
	}
}

// A line that is too long for the pipe must not block the command.
func TestRunCommandPlumbedHugeLine(t *testing.T) {
	fakeServer(t)

	for _, fd := range []string{"1", "2"} {
		t.Run("fd"+fd, func(t *testing.T) {
			c := &ron.Command{Command: []string{"sh", "-c", "head -c 3000000 /dev/zero | tr '\\0' a >&" + fd}}
			if fd == "1" {
				c.Stdout = "out"
			} else {
				c.Stderr = "err"
			}

			_, _, code := runWithin(t, 10*time.Second, c)
			if code != 0 {
				t.Errorf("exit code = %v, want 0", code)
			}
		})
	}
}

// The command socket must survive an Accept error.
type errListener struct {
	net.Listener
	n atomic.Int32
}

func (l *errListener) Accept() (net.Conn, error) {
	if l.n.Add(1) == 1 {
		return nil, errors.New("temporary failure")
	}
	return nil, net.ErrClosed
}

func TestCommandSocketServeAcceptError(t *testing.T) {
	l := &errListener{}
	old := acceptRetry
	acceptRetry = 50 * time.Millisecond
	defer func() { acceptRetry = old }()

	start := time.Now()
	done := make(chan struct{})
	go func() {
		commandSocketServe(l)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("commandSocketServe did not return after the listener closed")
	}

	if n := l.n.Load(); n != 2 {
		t.Errorf("Accept called %v times, want 2", n)
	}
	if d := time.Since(start); d < acceptRetry {
		t.Errorf("returned after %v, no wait after the error", d)
	}
}

// testConnect must wait between tries and not use all of the CPU.
func TestTestConnectWaitsBetweenTries(t *testing.T) {
	var tries atomic.Int32
	old := dialTimeout
	dialTimeout = func(network, addr string, d time.Duration) (net.Conn, error) {
		if d != 500*time.Millisecond {
			t.Errorf("dial timeout = %v, want 500ms", d)
		}
		tries.Add(1)
		return nil, errors.New("refused")
	}
	defer func() { dialTimeout = old }()

	stdout, _ := testConnect(&ron.ConnTest{Endpoint: "tcp://127.0.0.1:1", Wait: time.Second})
	if stdout != "127.0.0.1:1 | fail" {
		t.Errorf("stdout = %q", stdout)
	}
	if n := tries.Load(); n < 2 || n > 8 {
		t.Errorf("%v tries in a second, want about 4", n)
	}
}

func TestCapWriter(t *testing.T) {
	w := &capWriter{max: 3}

	for _, in := range []string{"", "a", "bc", "d", "ef"} {
		if n, err := w.Write([]byte(in)); n != len(in) || err != nil {
			t.Fatalf("Write(%q) = %v, %v", in, n, err)
		}
		if in == "bc" && w.truncated {
			t.Fatal("output that fits was marked as truncated")
		}
	}

	if want := "abc\n[output truncated after 3 bytes]\n"; w.String() != want {
		t.Errorf("got %q, want %q", w.String(), want)
	}
}

// safeBuffer is a log or output destination that many goroutines can write to.
// It does not embed the buffer, because io.Copy calls ReadFrom with no lock.
type safeBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *safeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *safeBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// killProcess logs when the kill fails, and only then.
func TestKillProcessLogsError(t *testing.T) {
	var logs safeBuffer
	log.AddLogger("test-kill", &logs, log.ERROR, false)
	defer log.DelLogger("test-kill")

	cmd := exec.Command("sleep", "30")
	setProcessGroup(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	killProcess(cmd.Process)
	cmd.Wait()
	if got := logs.String(); got != "" {
		t.Fatalf("killing a running process logged %q", got)
	}

	// the process group is gone now
	killProcess(cmd.Process)
	if got := logs.String(); !strings.Contains(got, "no such process") {
		t.Errorf("log = %q, want the error", got)
	}
}

// newProcessTable gives the test an empty process table. It takes the client
// lock, because timers and waiters of earlier commands can still read the
// table.
func newProcessTable(t *testing.T) {
	t.Helper()

	reset := func() {
		client.Lock()
		defer client.Unlock()
		client.Processes = make(map[int]*Process)
	}
	reset()
	t.Cleanup(reset)
}

// A kill command does not wait in the queue behind a command that does not end.
func TestKillBypassesQueue(t *testing.T) {
	tests := map[string]*ron.Command{
		"pid":     {ID: 2},
		"killall": {ID: 2, KillAll: "sleep 30"},
	}

	for name, kc := range tests {
		t.Run(name, func(t *testing.T) {
			fakeServer(t)
			client.Lock()
			client.Responses = nil
			client.Unlock()

			s, exited := newSession(nil), make(chan struct{})
			defer func() {
				s.close()
				<-exited
			}()
			go func() {
				commandHandler(s)
				close(exited)
			}()

			dispatchCommands(s, map[int]*ron.Command{1: {ID: 1, Command: []string{"sleep", "30"}}})

			var pid int
			waitFor(t, "process to be listed", func() bool {
				client.Lock()
				defer client.Unlock()
				for pid = range client.Processes {
					return true
				}
				return false
			})

			if name == "pid" {
				kc.PID = pid
			}
			start := time.Now()
			dispatchCommands(s, map[int]*ron.Command{2: kc})

			waitFor(t, "both responses", func() bool {
				client.Lock()
				defer client.Unlock()
				return len(client.Responses) == 2
			})
			if d := time.Since(start); d > 2*time.Second {
				t.Errorf("kill took %v", d)
			}

			client.Lock()
			defer client.Unlock()
			got := map[int]*ron.Response{}
			for _, r := range client.Responses {
				got[r.ID] = r
			}
			if r := got[1]; r == nil || r.ExitCode != -1 || !r.RecordExitCode {
				t.Errorf("response of the killed command = %+v", r)
			}
			if r := got[2]; r == nil || r.Stdout != "" || r.Stderr != "" || r.RecordExitCode {
				t.Errorf("response of the kill command = %+v", r)
			}
		})
	}
}

// A kill command that comes with other work keeps its place in the queue.
func TestKillWithOtherWorkIsQueued(t *testing.T) {
	for _, c := range []*ron.Command{
		{PID: 1, Command: []string{"true"}},
		{PID: 1, FilesSend: []string{"x"}},
		{PID: 1, FilesRecv: []string{"x"}},
		{PID: 1, ConnTest: &ron.ConnTest{}},
		{},
	} {
		if killOnly(c) {
			t.Errorf("killOnly(%+v) = true", c)
		}
	}
	if !killOnly(&ron.Command{KillAll: "x"}) || !killOnly(&ron.Command{PID: -1}) {
		t.Error("kill-only command not detected")
	}
}

// A kill command does not run before a command with a lower ID from the same
// message. The kill finds the process that the earlier command starts.
func TestKillWaitsForEarlierCommandInBatch(t *testing.T) {
	fakeServer(t)
	client.Lock()
	client.Responses = nil
	client.Unlock()

	s, exited := newSession(nil), make(chan struct{})
	defer func() {
		s.close()
		<-exited
	}()
	go func() {
		commandHandler(s)
		close(exited)
	}()

	dispatchCommands(s, map[int]*ron.Command{
		1: {ID: 1, Background: true, Command: []string{"sleep", "30"}},
		2: {ID: 2, KillAll: "sleep 30"},
	})

	waitFor(t, "both responses", func() bool {
		client.Lock()
		defer client.Unlock()
		return len(client.Responses) == 2
	})
	waitFor(t, "process to be killed", func() bool {
		client.Lock()
		defer client.Unlock()
		return len(client.Processes) == 0
	})
}

// A kill runs before the later commands of the same message. It must not kill
// the process that a later command starts.
func TestKillEndsBeforeLaterCommandInBatch(t *testing.T) {
	fakeServer(t)
	client.Lock()
	client.Responses = nil
	client.Unlock()

	s, exited := newSession(nil), make(chan struct{})
	defer func() {
		s.close()
		<-exited
	}()
	go func() {
		commandHandler(s)
		close(exited)
	}()

	pidFile := filepath.Join(t.TempDir(), "pid")
	defer killPidFile(t, pidFile)

	// The kill waits for the lock, so the later command must wait too.
	client.Lock()
	dispatchCommands(s, map[int]*ron.Command{
		1: {ID: 1, KillAll: "sleep 31"},
		2: {ID: 2, Background: true, Command: []string{"sh", "-c", "echo $$ > \"$0\"; exec sleep 31", pidFile}},
	})
	time.Sleep(300 * time.Millisecond)
	_, err := os.Stat(pidFile)
	client.Unlock()
	if err == nil {
		t.Fatal("the later command started before the kill ended")
	}

	waitFor(t, "both responses", func() bool {
		client.Lock()
		defer client.Unlock()
		return len(client.Responses) == 2
	})
	waitFor(t, "the later command to start", func() bool {
		client.Lock()
		defer client.Unlock()
		return len(client.Processes) == 1
	})
	// the process is listed before the shell wrote the file
	waitForPidFile(t, pidFile)
}

// A short wait ends at its time, also when the endpoint refuses at once.
func TestTestConnectStopsAtWait(t *testing.T) {
	old := dialTimeout
	dialTimeout = func(network, addr string, d time.Duration) (net.Conn, error) {
		return nil, errors.New("refused")
	}
	defer func() { dialTimeout = old }()

	start := time.Now()
	stdout, _ := testConnect(&ron.ConnTest{Endpoint: "tcp://127.0.0.1:1", Wait: 50 * time.Millisecond})
	if stdout != "127.0.0.1:1 | fail" {
		t.Errorf("stdout = %q", stdout)
	}
	if d := time.Since(start); d >= 200*time.Millisecond {
		t.Errorf("returned after %v, want about 50ms", d)
	}
}

// Output that is slow after the command ended is not a timeout. Here a process
// outside the group keeps the output open, and the group is empty.
func TestTimeoutIgnoresSlowOutput(t *testing.T) {
	fakeServer(t)
	shortWaitDelay(t, time.Second)

	pidFile := filepath.Join(t.TempDir(), "pid")
	defer killPidFile(t, pidFile)

	_, stderr, code := runWithin(t, 5*time.Second, &ron.Command{
		Command: []string{"sh", "-c", "setsid sleep 30 & echo $! > \"$0\"", pidFile},
		Timeout: 200 * time.Millisecond,
	})
	if code != 0 || strings.Contains(stderr, "timed out") {
		t.Errorf("got %q %v, want exit code 0 and no timeout", stderr, code)
	}
	if !strings.Contains(stderr, "output was still open") {
		t.Errorf("stderr = %q, want a note about the open output", stderr)
	}
}

// A file that does not exist is a failure, not a success with nothing sent.
func TestProcessCommandReportsMissingSendFile(t *testing.T) {
	resetResponses(t)

	missing := filepath.Join(t.TempDir(), "nothing-here")
	processCommand(&ron.Command{ID: 9, FilesRecv: []string{missing}}, newSession(nil))

	r := client.Responses[0]
	if r.ExitCode != -1 || !strings.Contains(r.Stderr, missing) {
		t.Fatalf("missing file not reported: %+v", r)
	}
}

// mux never waits for the command handler, so it can always read a kill or
// see a lost connection.
func TestDispatchNeverBlocks(t *testing.T) {
	s := newSession(nil)

	done := make(chan struct{})
	go func() {
		defer close(done)
		for id := 1; id <= 5000; id++ {
			dispatchCommands(s, map[int]*ron.Command{id: {ID: id, Command: []string{"true"}}})
		}
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("dispatch blocks without a command handler")
	}
	if len(s.pending) != 5000 {
		t.Fatalf("%v batches queued, want 5000", len(s.pending))
	}
	// a handler that was not waiting yet must still wake up
	if len(s.ready) != 1 {
		t.Fatal("queue left no wakeup for the command handler")
	}
}

// deliver returns c as the client gets it: a copy that went through gob.
func deliver(t *testing.T, c *ron.Command) *ron.Command {
	t.Helper()

	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(&ron.Message{Commands: map[int]*ron.Command{c.ID: c.Copy()}}); err != nil {
		t.Fatal(err)
	}

	var m ron.Message
	if err := gob.NewDecoder(&buf).Decode(&m); err != nil {
		t.Fatal(err)
	}

	return m.Commands[c.ID]
}

// The server sends a command without Once again on a new connection. If the
// client still has that command in its queue, it drops the copy, so the
// command runs once and in its place. A new command with the same ID, after cc
// clear commands, still runs.
func TestDispatchDropsResentCopy(t *testing.T) {
	cmd := &ron.Command{ID: 2, Command: []string{"mkdir", "/tmp/x"}, Filter: &ron.Filter{UUID: "a"}}
	first := deliver(t, cmd)

	// what the server changes when it sends the command
	cmd.Issued++
	cmd.CheckedIn = append(cmd.CheckedIn, "other")
	cmd.Filter = &ron.Filter{UUID: "a", Tags: map[string]string{"k": "v"}}
	again := deliver(t, cmd)

	old, s := newSession(nil), newSession(nil)
	old.queue(queued{cmd: first})
	old.close()
	s.takeCommands(old)

	reused := deliver(t, &ron.Command{ID: 3, Command: []string{"true"}})
	s.resent[3] = &ron.Command{ID: 3, Command: []string{"false"}}

	dispatchCommands(s, map[int]*ron.Command{
		2: again,
		3: reused,
		4: deliver(t, &ron.Command{ID: 4, Command: []string{"true"}}),
	})

	if got := pendingIDs(s); !reflect.DeepEqual(got, []int{2, 3, 4}) {
		t.Fatalf("queue is %v, want [2 3 4]", got)
	}

	// only the first command message on a connection carries resent copies
	dispatchCommands(s, map[int]*ron.Command{2: again})
	if got := pendingIDs(s); !reflect.DeepEqual(got, []int{2, 3, 4, 2}) {
		t.Fatalf("queue is %v, want [2 3 4 2]", got)
	}
}

// A server that sends serials tells a resent command from a new one with the
// same ID and content, made after cc clear commands while the client was away.
func TestDispatchUsesSerial(t *testing.T) {
	read := []string{"cat", "/tmp/value"}

	old, s := newSession(nil), newSession(nil)
	old.queue(
		queued{cmd: &ron.Command{ID: 2, Serial: 7, Command: read}},
		queued{cmd: &ron.Command{ID: 3, Serial: 8, Command: read}},
	)
	old.close()
	s.takeCommands(old)

	dispatchCommands(s, map[int]*ron.Command{
		2: deliver(t, &ron.Command{ID: 2, Serial: 7, Command: read}), // resent
		3: deliver(t, &ron.Command{ID: 3, Serial: 9, Command: read}), // made again
	})

	if got := pendingIDs(s); !reflect.DeepEqual(got, []int{2, 3, 3}) {
		t.Fatalf("queue is %v, want [2 3 3]", got)
	}
}

// A kill that comes after the resent copy of a command that waits in the
// queue waits for that command, although the copy does not run. Otherwise the
// kill finds no process, and the process starts later and stays.
func TestKillWaitsForCarriedStart(t *testing.T) {
	fakeServer(t)
	resetResponses(t)

	start := &ron.Command{ID: 1, Background: true, Command: []string{"sleep", "33"}}

	old, s := newSession(nil), newSession(nil)
	old.queue(queued{cmd: start})
	old.close()
	s.takeCommands(old)

	dispatchCommands(s, map[int]*ron.Command{
		1: deliver(t, start),
		2: {ID: 2, KillAll: "sleep 33"},
	})

	time.Sleep(200 * time.Millisecond)
	client.Lock()
	n := len(client.Responses)
	client.Unlock()
	if n != 0 {
		t.Fatal("the kill ran before the command that it must find")
	}
	if got := pendingIDs(s); !reflect.DeepEqual(got, []int{1, 2}) {
		t.Fatalf("queue is %v, want [1 2]", got)
	}
}

// A command that waits for a kill stays in the queue if the connection is lost
// during the wait, so the handler of the next session runs it.
func TestCommandWaitingForKillStaysOnDrop(t *testing.T) {
	resetResponses(t)

	kill := make(chan struct{})
	defer close(kill)

	s := newSession(nil)
	s.queue(queued{cmd: &ron.Command{ID: 1, Command: []string{"true"}}, after: kill})
	s.startHandler()

	time.Sleep(100 * time.Millisecond)
	s.close()
	<-s.idle

	if got := pendingIDs(s); !reflect.DeepEqual(got, []int{1}) {
		t.Fatalf("queue is %v, want [1]", got)
	}

	client.Lock()
	defer client.Unlock()
	if len(client.Responses) != 0 {
		t.Fatal("the command ran on the lost connection")
	}
}

// If the connection is lost while a command runs, the handler of the next
// session waits for that command to end. The commands of the old queue that
// did not start then run first, on the new session.
func TestCommandHandlerWaitsForOldHandler(t *testing.T) {
	fakeServer(t)
	resetResponses(t)

	gate := filepath.Join(t.TempDir(), "gate")
	wait := []string{"sh", "-c", "while [ ! -e \"$0\" ]; do sleep 0.05; done", gate}

	old := newSession(nil)
	old.queue(
		queued{cmd: &ron.Command{ID: 1, Once: true, Command: wait}},
		queued{cmd: &ron.Command{ID: 2, Once: true, Command: []string{"true"}}},
		queued{cmd: &ron.Command{ID: 3, Command: []string{"true"}}},
	)
	old.startHandler()

	waitFor(t, "command 1 to start", func() bool {
		client.Lock()
		defer client.Unlock()
		return len(client.Processes) == 1
	})
	old.close()

	s := newSession(nil)
	s.takeCommands(old)
	s.queue(queued{cmd: &ron.Command{ID: 4, Once: true, Command: []string{"true"}}})
	s.startHandler()
	defer func() {
		s.close()
		<-s.idle
	}()

	time.Sleep(300 * time.Millisecond)
	client.Lock()
	n := len(client.Responses)
	client.Unlock()
	if n != 0 {
		t.Fatalf("%v commands ran while command 1 still ran", n)
	}

	if err := os.WriteFile(gate, nil, 0600); err != nil {
		t.Fatal(err)
	}

	waitFor(t, "four responses", func() bool {
		client.Lock()
		defer client.Unlock()
		return len(client.Responses) == 4
	})

	client.Lock()
	defer client.Unlock()
	for i, want := range []int{1, 2, 3, 4} {
		if got := client.Responses[i].ID; got != want {
			t.Fatalf("response %v is for command %v, want %v", i, got, want)
		}
	}
}

// A command that only sets the log level cannot start a process, so a kill
// after it in the same message runs at once.
func TestKillDoesNotWaitForLogLevel(t *testing.T) {
	fakeServer(t)
	resetResponses(t)

	level, err := log.GetLevel("stderr")
	if err != nil {
		level = log.ERROR
	}

	s := newSession(nil)
	dispatchCommands(s, map[int]*ron.Command{
		1: {ID: 1, Level: &level},
		2: {ID: 2, KillAll: "no-such-process-miniccc-test"},
	})

	waitFor(t, "the kill to run without a command handler", func() bool {
		client.Lock()
		defer client.Unlock()
		return len(client.Responses) == 1 && client.Responses[0].ID == 2
	})
	if q, ok := s.next(); !ok || q.cmd.ID != 1 {
		t.Fatalf("log level command not queued: %+v", q)
	}
}

// A kill of a process that already runs does not wait behind an earlier
// command of the same message. For example, after a reconnect the server
// sends the command that started the process again, together with the kill.
func TestKillOfRunningProcessSkipsQueue(t *testing.T) {
	fakeServer(t)
	resetResponses(t)

	s := newSession(nil)
	s.startHandler()
	defer func() {
		s.close()
		<-s.idle
	}()

	dispatchCommands(s, map[int]*ron.Command{1: {ID: 1, Command: []string{"sleep", "30"}}})

	var pid int
	waitFor(t, "process to be listed", func() bool {
		client.Lock()
		defer client.Unlock()
		for pid = range client.Processes {
			return true
		}
		return false
	})

	dispatchCommands(s, map[int]*ron.Command{
		2: {ID: 2, Command: []string{"true"}},
		3: {ID: 3, PID: pid},
	})

	waitFor(t, "the kill and the killed command", func() bool {
		client.Lock()
		defer client.Unlock()
		return len(client.Responses) >= 2
	})
}

// A kill-only message holds back the commands of later messages until the kill
// ends. Otherwise the kill can find a process that a later command started.
func TestLaterMessageWaitsForKill(t *testing.T) {
	fakeServer(t)
	resetResponses(t)

	s := newSession(nil)
	s.startHandler()
	defer func() {
		s.close()
		<-s.idle
	}()

	pidFile := filepath.Join(t.TempDir(), "pid")
	defer killPidFile(t, pidFile)

	// The kill waits for the lock, so the later command must wait too.
	client.Lock()
	dispatchCommands(s, map[int]*ron.Command{1: {ID: 1, KillAll: "sleep 32"}})
	dispatchCommands(s, map[int]*ron.Command{
		2: {ID: 2, Background: true, Command: []string{"sh", "-c", "echo $$ > \"$0\"; exec sleep 32", pidFile}},
	})
	time.Sleep(300 * time.Millisecond)
	_, err := os.Stat(pidFile)
	client.Unlock()
	if err == nil {
		t.Fatal("the command of the later message started before the kill ended")
	}

	waitForPidFile(t, pidFile)
}

// A second handshake acknowledgement does not start a second handler.
func TestStartHandlerTwice(t *testing.T) {
	s := newSession(nil)
	s.startHandler()
	s.startHandler()
	s.close()

	select {
	case <-s.idle:
	case <-time.After(5 * time.Second):
		t.Fatal("handler did not stop")
	}

	// a second handler would close idle again and panic
	time.Sleep(200 * time.Millisecond)
}

// waitForPidFile waits until the shell wrote its whole PID to path.
func waitForPidFile(t *testing.T, path string) {
	t.Helper()

	waitFor(t, "the pid file", func() bool {
		b, err := os.ReadFile(path)
		return err == nil && strings.HasSuffix(string(b), "\n")
	})
}

// Bug: a command that could not open its named pipe had no error text.
func TestRunCommandReportsPipeError(t *testing.T) {
	newProcessTable(t)
	setEncoder(nil)

	for name, c := range map[string]*ron.Command{
		"stdin":             {Stdin: "p"},
		"stdout":            {Stdout: "p"},
		"stderr":            {Stderr: "p"},
		"background stderr": {Stderr: "p", Background: true},
	} {
		marker := filepath.Join(t.TempDir(), "ran")
		c.Command = []string{"touch", marker}
		if _, stderr, code := runCommand(c); stderr != errNotConnected.Error() || code != -1 {
			t.Errorf("%v: stderr %q, exit code %v, want %q and -1", name, stderr, code, errNotConnected)
		}
		if _, err := os.Stat(marker); err == nil {
			t.Errorf("%v: the command ran without its pipe", name)
		}
	}
}

// The session option does nothing on Linux, but an unknown one is an error.
func TestRunCommandSession(t *testing.T) {
	newProcessTable(t)

	for session, want := range map[ron.Session][]any{
		ron.SessionUser: {"hi\n", "", 0},
		"x":             {"", "unknown session: x", -1},
	} {
		stdout, stderr, code := runCommand(&ron.Command{Command: []string{"echo", "hi"}, Session: session})
		if got := []any{stdout, stderr, code}; !reflect.DeepEqual(got, want) {
			t.Errorf("session %v: got %q, want %q", session, got, want)
		}
	}
}

func TestRunCommandNotFound(t *testing.T) {
	setVar(t, f_path, "/nosuch")

	for name, want := range map[string]string{
		"nosuch-prog": `exec: "/nosuch/files/nosuch-prog": stat /nosuch/files/nosuch-prog: no such file or directory`,
		"./nosuch":    `exec: "./nosuch": executable file not found in $PATH`,
	} {
		if _, stderr, code := runCommand(&ron.Command{Command: []string{name}}); stderr != want || code != -1 {
			t.Errorf("%v: stderr %q, exit code %v, want %q and -1", name, stderr, code, want)
		}
	}
}

func TestKillUnknownPID(t *testing.T) {
	newProcessTable(t)
	var logs safeBuffer
	log.AddLogger("test-kill-pid", &logs, log.ERROR, false)
	defer log.DelLogger("test-kill-pid")

	kill(4194305) // more than the largest PID of Linux
	if got := logs.String(); !strings.Contains(got, "no such process: 4194305") {
		t.Errorf("log = %q, want the error", got)
	}
}

// A UDP test passes only when the endpoint answers the packet.
func TestTestConnectUDP(t *testing.T) {
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	go func() {
		buf := make([]byte, 16)
		for {
			n, addr, err := conn.ReadFrom(buf)
			if err != nil {
				return
			}
			if string(buf[:n]) == "ping" {
				conn.WriteTo([]byte("pong"), addr)
			}
		}
	}()

	host := conn.LocalAddr().String()
	for packet, want := range map[string]string{"ping": " | pass", "other": " | fail", "": " | fail"} {
		if got, stderr := testConnect(&ron.ConnTest{Endpoint: "udp://" + host, Packet: []byte(packet), Wait: 5 * time.Second}); got != host+want || stderr != "" {
			t.Errorf("packet %q: got %q %q, want %q", packet, got, stderr, host+want)
		}
	}

	const bad = "tcp://h:port"
	if got, stderr := testConnect(&ron.ConnTest{Endpoint: bad}); got != "" || !strings.HasPrefix(stderr, "unable to parse test URI "+bad) {
		t.Errorf("bad endpoint: got %q %q, want an error", got, stderr)
	}
}

func TestBothDone(t *testing.T) {
	a, b := make(chan struct{}), make(chan struct{})
	both := bothDone(a, b)
	close(b)
	select {
	case <-both:
		t.Fatal("done before the first channel")
	case <-time.After(20 * time.Millisecond):
	}
	close(a)
	polltest.Within(t, "both channels", func() { <-both })
}

// Each command runs in the order of the IDs, also when the connection is lost
// again and again. A Once command runs one time.
func TestCommandsAcrossReconnects(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		s := newSession(nil)
		sent := map[int]*ron.Command{} // each command of the server
		runs := map[int]int{}
		var firsts []int
		connections := 1

		run := func(limit int) {
			for ; limit > 0; limit-- {
				q, ok := s.next()
				if !ok {
					return
				}
				if runs[q.cmd.ID]++; runs[q.cmd.ID] == 1 {
					firsts = append(firsts, q.cmd.ID)
				}
			}
		}

		t.Repeat(map[string]func(*rapid.T){
			"post": func(t *rapid.T) {
				batch := map[int]*ron.Command{}
				for range rapid.IntRange(1, 3).Draw(t, "commands") {
					id := len(sent) + 1
					sent[id] = &ron.Command{ID: id, Serial: uint64(id), Once: rapid.Bool().Draw(t, "once"), Command: []string{"true"}}
					batch[id] = sent[id].Copy()
				}
				dispatchCommands(s, batch)
			},
			"run": func(t *rapid.T) { run(rapid.IntRange(1, 4).Draw(t, "runs")) },
			"reconnect": func(t *rapid.T) {
				s.close()
				next := newSession(nil)
				next.takeCommands(s)
				s = next
				connections++
				// the server sends each command without Once again
				again := map[int]*ron.Command{}
				for id, c := range sent {
					if !c.Once {
						again[id] = c.Copy()
					}
				}
				if len(again) != 0 {
					dispatchCommands(s, again)
				}
			},
			"": func(t *rapid.T) {
				ids := pendingIDs(s)
				slices.Sort(ids)
				if len(slices.Compact(slices.Clone(ids))) != len(ids) {
					t.Fatalf("the queue holds a command two times: %v", ids)
				}
			},
		})

		run(math.MaxInt)
		if !slices.IsSorted(firsts) || len(firsts) != len(sent) {
			t.Fatalf("first runs %v, want each of %d commands in order", firsts, len(sent))
		}
		for id, n := range runs {
			if sent[id].Once && n != 1 || n > connections {
				t.Fatalf("command %+v ran %d times on %d connections", sent[id], n, connections)
			}
		}
	})
}
