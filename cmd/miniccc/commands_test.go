package main

import (
	"bytes"
	"encoding/gob"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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
	if n := len(client.Processes); n != 0 {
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

// waitForNoProcesses waits until the process table is empty, which is also
// when a background command no longer uses the client.
func waitForNoProcesses(t *testing.T) {
	t.Helper()

	waitFor(t, "process table to be empty", func() bool {
		client.Lock()
		defer client.Unlock()
		return len(client.Processes) == 0
	})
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

	if n := len(client.Processes); n != 0 {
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
			if n := len(client.Processes); n != 0 {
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

// safeBuffer is a log destination that many goroutines can write to.
type safeBuffer struct {
	sync.Mutex
	bytes.Buffer
}

func (b *safeBuffer) Write(p []byte) (int, error) {
	b.Lock()
	defer b.Unlock()
	return b.Buffer.Write(p)
}

func (b *safeBuffer) String() string {
	b.Lock()
	defer b.Unlock()
	return b.Buffer.String()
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
			client.commandChan = make(chan batch, 8)
			client.Unlock()

			stop, exited := make(chan struct{}), make(chan struct{})
			defer func() {
				close(stop)
				<-exited
			}()
			go func() {
				commandHandler(stop)
				close(exited)
			}()

			dispatchCommands(map[int]*ron.Command{1: {ID: 1, Command: []string{"sleep", "30"}}})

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
			dispatchCommands(map[int]*ron.Command{2: kc})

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
	client.commandChan = make(chan batch, 8)
	client.Unlock()

	stop, exited := make(chan struct{}), make(chan struct{})
	defer func() {
		close(stop)
		<-exited
	}()
	go func() {
		commandHandler(stop)
		close(exited)
	}()

	dispatchCommands(map[int]*ron.Command{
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

// A command that only sets the log level cannot start a process, so a kill
// after it in the same message runs at once.
func TestKillDoesNotWaitForLogLevel(t *testing.T) {
	fakeServer(t)
	client.Lock()
	client.Responses = nil
	client.commandChan = make(chan batch, 8)
	client.Unlock()

	level, err := log.GetLevel("stderr")
	if err != nil {
		level = log.ERROR
	}

	dispatchCommands(map[int]*ron.Command{
		1: {ID: 1, Level: &level},
		2: {ID: 2, KillAll: "no-such-process-miniccc-test"},
	})

	waitFor(t, "the kill to run without a command handler", func() bool {
		client.Lock()
		defer client.Unlock()
		return len(client.Responses) == 1 && client.Responses[0].ID == 2
	})
	select {
	case b := <-client.commandChan:
		if b.commands[1] == nil {
			t.Fatalf("log level command not queued: %v", b.commands)
		}
	default:
		t.Fatal("log level command not queued")
	}
}

// A kill runs before the later commands of the same message. It must not kill
// the process that a later command starts.
func TestKillEndsBeforeLaterCommandInBatch(t *testing.T) {
	fakeServer(t)
	client.Lock()
	client.Responses = nil
	client.commandChan = make(chan batch, 8)
	client.Unlock()

	stop, exited := make(chan struct{}), make(chan struct{})
	defer func() {
		close(stop)
		<-exited
	}()
	go func() {
		commandHandler(stop)
		close(exited)
	}()

	pidFile := filepath.Join(t.TempDir(), "pid")
	defer killPidFile(t, pidFile)

	// The kill waits for the lock, so the later command must wait too.
	client.Lock()
	dispatchCommands(map[int]*ron.Command{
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

// waitForPidFile waits until the shell wrote its whole PID to path.
func waitForPidFile(t *testing.T, path string) {
	t.Helper()

	waitFor(t, "the pid file", func() bool {
		b, err := os.ReadFile(path)
		return err == nil && strings.HasSuffix(string(b), "\n")
	})
}

// A kill of a process that already runs does not wait behind an earlier
// command of the same message. For example, after a reconnect the server
// sends the command that started the process again, together with the kill.
func TestKillOfRunningProcessSkipsQueue(t *testing.T) {
	fakeServer(t)
	client.Lock()
	client.Responses = nil
	client.commandChan = make(chan batch, 8)
	client.Unlock()
	kills = nil

	stop, exited := make(chan struct{}), make(chan struct{})
	defer func() {
		close(stop)
		<-exited
	}()
	go func() {
		commandHandler(stop)
		close(exited)
	}()

	dispatchCommands(map[int]*ron.Command{1: {ID: 1, Command: []string{"sleep", "30"}}})

	var pid int
	waitFor(t, "process to be listed", func() bool {
		client.Lock()
		defer client.Unlock()
		for pid = range client.Processes {
			return true
		}
		return false
	})

	dispatchCommands(map[int]*ron.Command{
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
	client.Lock()
	client.Responses = nil
	client.commandChan = make(chan batch, 8)
	client.Unlock()
	kills = nil

	stop, exited := make(chan struct{}), make(chan struct{})
	defer func() {
		close(stop)
		<-exited
	}()
	go func() {
		commandHandler(stop)
		close(exited)
	}()

	pidFile := filepath.Join(t.TempDir(), "pid")
	defer killPidFile(t, pidFile)

	// The kill waits for the lock, so the later command must wait too.
	client.Lock()
	dispatchCommands(map[int]*ron.Command{1: {ID: 1, KillAll: "sleep 32"}})
	dispatchCommands(map[int]*ron.Command{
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
