// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package miniclient

import (
	"encoding/json"
	"errors"
	"io"
	"net"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
)

const testPipe = "ns//p"

// checkPipeRequest fails t unless the server got exactly one pipe request.
func checkPipeRequest(t *testing.T, fs *fakeServer) {
	t.Helper()

	// Pipe can end before the server reads the request.
	polltest.Until(t, "the pipe request", func() bool { return len(fs.requests()) > 0 })

	want := []Request{{PlumbPipe: testPipe}}
	if diff := cmp.Diff(want, fs.requests()); diff != "" {
		t.Errorf("server requests mismatch (-want +got):\n%s", diff)
	}
}

// Bug: the Pipe goroutines read and wrote done with no synchronization (data race).
func TestPipeReadsLines(t *testing.T) {
	fs := newFakeServer(t, pipeServer(func(enc *json.Encoder) bool {
		return enc.Encode("x\n") == nil && enc.Encode("y\n") == nil
	}))
	mm := dial(t, fs)

	rr, ww := mm.Pipe(testPipe)

	buf := make([]byte, 4)
	if _, err := io.ReadFull(rr, buf); err != nil {
		t.Fatalf("read the pipe: %v", err)
	}

	if got := string(buf); got != "x\ny\n" {
		t.Errorf("pipe read %q, want %q", got, "x\ny\n")
	}

	if err := ww.Close(); err != nil {
		t.Fatalf("close the write end: %v", err)
	}

	waitPipeDone(t)

	if got := drain(t, rr); got != "" {
		t.Errorf("pipe read %q after the lines, want nothing", got)
	}

	if err := mm.Error(); err != nil {
		t.Errorf("Error() = %v, want nil", err)
	}

	if diff := cmp.Diff([]string(nil), fs.pipeLines(), cmpopts.EquateEmpty()); diff != "" {
		t.Errorf("server pipe lines mismatch (-want +got):\n%s", diff)
	}

	checkPipeRequest(t, fs)
}

// Bug: the Pipe reader goroutine wrote mm.err without the lock that Error takes (data race).
func TestPipeErrors(t *testing.T) {
	tests := []struct {
		name          string
		script        func(enc *json.Encoder) bool
		wantErr       string
		wantErrPrefix string
	}{
		{
			name:    "server disconnects",
			script:  func(*json.Encoder) bool { return false },
			wantErr: "server disconnected",
		},
		{
			name:          "not a string",
			script:        func(enc *json.Encoder) bool { return enc.Encode(5) == nil },
			wantErrPrefix: "local command gob decode: json: cannot unmarshal number",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fs := newFakeServer(t, pipeServer(tc.script))
			mm := dial(t, fs)

			rr, ww := mm.Pipe(testPipe)

			polltest.Until(t, "the pipe error", func() bool { return mm.Error() != nil })

			if err := ww.Close(); err != nil {
				t.Fatalf("close the write end: %v", err)
			}

			waitPipeDone(t)
			drain(t, rr)

			checkErr(t, mm.Error(), tc.wantErr, tc.wantErrPrefix)
			checkPipeRequest(t, fs)
		})
	}
}

// checkErr fails t unless err has the text want, or, when wantPrefix is set,
// starts with wantPrefix. Both empty means err must be nil.
func checkErr(t *testing.T, err error, want, wantPrefix string) {
	t.Helper()

	switch {
	case want == "" && wantPrefix == "":
		if err != nil {
			t.Errorf("Error() = %v, want nil", err)
		}
	case err == nil:
		t.Errorf("Error() = nil, want %q%q", want, wantPrefix)
	case wantPrefix != "":
		if !strings.HasPrefix(err.Error(), wantPrefix) {
			t.Errorf("Error() = %q, want the prefix %q", err, wantPrefix)
		}
	case err.Error() != want:
		t.Errorf("Error() = %q, want %q", err, want)
	}
}

func TestPipeWritesLines(t *testing.T) {
	fs := newFakeServer(t, pipeServer(nil))
	mm := dial(t, fs)

	rr, ww := mm.Pipe(testPipe)

	if _, err := io.WriteString(ww, "a\nb\n"); err != nil {
		t.Fatalf("write the pipe: %v", err)
	}

	if err := ww.Close(); err != nil {
		t.Fatalf("close the write end: %v", err)
	}

	want := []string{"a\n", "b\n"}
	polltest.Until(t, "the server to get both lines", func() bool {
		return cmp.Equal(want, fs.pipeLines())
	})
	waitPipeDone(t)

	if got := drain(t, rr); got != "" {
		t.Errorf("pipe read %q, want nothing", got)
	}

	if err := mm.Error(); err != nil {
		t.Errorf("Error() = %v, want nil", err)
	}

	checkPipeRequest(t, fs)
}

func TestPipeWriteError(t *testing.T) {
	send := make(chan struct{})
	fs := newFakeServer(t, pipeServer(func(enc *json.Encoder) bool {
		<-send

		return enc.Encode("x\n") == nil
	}))
	mm := dial(t, fs)

	rr, ww := mm.Pipe(testPipe)

	if err := rr.(io.Closer).Close(); err != nil {
		t.Fatalf("close the read end: %v", err)
	}

	close(send)

	polltest.Until(t, "the pipe error", func() bool { return mm.Error() != nil })

	if err := ww.Close(); err != nil {
		t.Fatalf("close the write end: %v", err)
	}

	waitPipeDone(t)

	err := mm.Error()
	if !strings.HasPrefix(err.Error(), "write: ") || !strings.Contains(err.Error(), "broken pipe") {
		t.Errorf("Error() = %q, want a write error with broken pipe", err)
	}

	checkPipeRequest(t, fs)
}

// Bug: Pipe never closed wr, the read end of the pipe behind ww (fd leak).
func TestPipeClosesItsFiles(t *testing.T) {
	// A GC would close the leaked file through its finalizer and hide the leak.
	gcPercent := debug.SetGCPercent(-1)
	t.Cleanup(func() { debug.SetGCPercent(gcPercent) })

	fs := newFakeServer(t, pipeServer(nil))
	mm := dial(t, fs)
	before := openPipes(t)

	rr, ww := mm.Pipe(testPipe)

	if err := ww.Close(); err != nil {
		t.Fatalf("close the write end: %v", err)
	}

	waitPipeDone(t)
	drain(t, rr)

	polltest.Until(t, "Pipe to close its pipe fds", func() bool {
		return len(newPipes(t, before)) == 0
	})

	if err := mm.Error(); err != nil {
		t.Errorf("Error() = %v, want nil", err)
	}

	checkPipeRequest(t, fs)
}

func TestPipeClosedConn(t *testing.T) {
	fs := newFakeServer(t, pipeServer(nil))
	mm := dial(t, fs)

	if err := mm.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	r, w := mm.Pipe(testPipe)
	if r != nil || w != nil {
		t.Errorf("Pipe() = %v, %v, want nil, nil", r, w)
	}

	checkErr(t, mm.Error(), "", "local pipe gob encode: ")
}

// Bug: the Pipe reader goroutine closed rr on a disconnect, so the caller lost the unread lines.
func TestPipeKeepsLinesAfterDisconnect(t *testing.T) {
	fs := newFakeServer(t, pipeServer(func(enc *json.Encoder) bool {
		for _, s := range []string{"a\n", "b\n", "c\n"} {
			if enc.Encode(s) != nil {
				return false
			}
		}

		return false
	}))
	mm := dial(t, fs)

	rr, ww := mm.Pipe(testPipe)

	polltest.Until(t, "the pipe error", func() bool { return mm.Error() != nil })

	got, err := io.ReadAll(rr)
	if err != nil {
		t.Errorf("read the pipe after the disconnect: %v", err)
	}

	if want := "a\nb\nc\n"; string(got) != want {
		t.Errorf("pipe read %q, want %q", got, want)
	}

	if err := ww.Close(); err != nil {
		t.Fatalf("close the write end: %v", err)
	}

	waitPipeDone(t)
	drain(t, rr)

	checkErr(t, mm.Error(), "server disconnected", "")
	checkPipeRequest(t, fs)
}

// Bug: the Pipe reader goroutine closed rr in the normal end, so the caller's last reads failed.
func TestPipeReadEndOpenAfterClose(t *testing.T) {
	fs := newFakeServer(t, pipeServer(func(enc *json.Encoder) bool {
		return enc.Encode("x\n") == nil
	}))
	mm := dial(t, fs)

	rr, ww := mm.Pipe(testPipe)

	buf := make([]byte, 2)
	if _, err := io.ReadFull(rr, buf); err != nil {
		t.Fatalf("read the pipe: %v", err)
	}

	if err := ww.Close(); err != nil {
		t.Fatalf("close the write end: %v", err)
	}

	waitPipeDone(t)

	if got := drain(t, rr); got != "" {
		t.Errorf("pipe read %q after the close, want nothing", got)
	}

	if err := mm.Error(); err != nil {
		t.Errorf("Error() = %v, want nil", err)
	}

	checkPipeRequest(t, fs)
}

// Bug: the Pipe writer goroutine ended the process with log.Fatal on a gob encode error.
func TestPipeEncodeError(t *testing.T) {
	fs := newFakeServer(t, pipeServer(func(*json.Encoder) bool { return false }))
	mm := dial(t, fs)

	rr, ww := mm.Pipe(testPipe)

	polltest.Until(t, "the disconnect", func() bool { return mm.Error() != nil })

	if _, err := io.WriteString(ww, "x\n"); err != nil {
		t.Fatalf("write the pipe: %v", err)
	}

	waitPipeDone(t)

	// The first error stays.
	checkErr(t, mm.Error(), "server disconnected", "")

	if err := ww.Close(); err != nil {
		t.Fatalf("close the write end: %v", err)
	}

	drain(t, rr)
	checkPipeRequest(t, fs)
}

// Bug: the Pipe writer goroutine ended the process with log.Fatal on a scanner error.
func TestPipeLineTooLong(t *testing.T) {
	fs := newFakeServer(t, pipeServer(func(*json.Encoder) bool { return false }))
	mm := dial(t, fs)

	rr, ww := mm.Pipe(testPipe)

	polltest.Until(t, "the disconnect", func() bool { return mm.Error() != nil })

	// The write fails with a broken pipe when the scanner stops before the end.
	_, _ = io.WriteString(ww, strings.Repeat("x", 2*TOKEN_MAX))

	waitPipeDone(t)

	// The first error stays.
	checkErr(t, mm.Error(), "server disconnected", "")

	if err := ww.Close(); err != nil {
		t.Fatalf("close the write end: %v", err)
	}

	drain(t, rr)
	checkPipeRequest(t, fs)
}

// Guard: Error keeps the scanner error. The reader must not replace it with the decode error of the connection that Pipe then closes.
func TestPipeLineTooLongConnected(t *testing.T) {
	fs := newFakeServer(t, pipeServer(nil))
	mm := dial(t, fs)

	rr, ww := mm.Pipe(testPipe)

	// The write fails with a broken pipe when the scanner stops before the end.
	_, _ = io.WriteString(ww, strings.Repeat("x", 2*TOKEN_MAX))

	waitPipeDone(t)

	checkErr(t, mm.Error(), "read: bufio.Scanner: token too long", "")

	if err := ww.Close(); err != nil {
		t.Fatalf("close the write end: %v", err)
	}

	drain(t, rr)
	checkPipeRequest(t, fs)
}

// Guard: Error keeps the encode error. The reader must not replace it with the decode error of the connection that Pipe then closes.
func TestPipeEncodeErrorConnected(t *testing.T) {
	shut := make(chan struct{})
	stop := make(chan struct{})
	fs := newFakeServer(t, func(fs *fakeServer, c net.Conn, _ *json.Encoder, dec *json.Decoder) {
		var req Request
		if dec.Decode(&req) != nil {
			return
		}

		fs.record(req)

		// A shut read side makes each client write fail, and the client reads still block.
		if err := c.(*net.UnixConn).CloseRead(); err != nil {
			t.Errorf("close the server read side: %v", err)
		}
		close(shut)

		<-stop
	})
	t.Cleanup(func() { close(stop) })
	mm := dial(t, fs)

	rr, ww := mm.Pipe(testPipe)

	polltest.Within(t, "the server to shut its read side", func() { <-shut })

	if _, err := io.WriteString(ww, "x\n"); err != nil {
		t.Fatalf("write the pipe: %v", err)
	}

	waitPipeDone(t)

	checkErr(t, mm.Error(), "", "local command gob encode: ")

	if err := ww.Close(); err != nil {
		t.Fatalf("close the write end: %v", err)
	}

	drain(t, rr)
	checkPipeRequest(t, fs)
}

// Bug: when the writer failed, the caller could read io.EOF before Error returned the cause.
func TestPipeStoresErrorBeforeEOF(t *testing.T) {
	tests := []struct {
		name          string
		closeRead     bool   // the server shuts its read side, so that a send fails
		input         string // makes the writer fail
		wantErr       string
		wantErrPrefix string
	}{
		{name: "encode error", closeRead: true, input: "x\n", wantErrPrefix: "local command gob encode: "},
		{name: "line too long", input: strings.Repeat("x", TOKEN_MAX), wantErr: "read: bufio.Scanner: token too long"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ready := make(chan struct{})
			hangUp := make(chan struct{})
			stop := sync.OnceFunc(func() { close(hangUp) })
			fs := newFakeServer(t, func(fs *fakeServer, c net.Conn, _ *json.Encoder, dec *json.Decoder) {
				var req Request
				if dec.Decode(&req) != nil {
					return
				}

				fs.record(req)

				if tc.closeRead {
					if err := c.(*net.UnixConn).CloseRead(); err != nil {
						t.Errorf("close the server read side: %v", err)
					}
				}
				close(ready)

				<-hangUp
			})
			t.Cleanup(stop)
			mm := dial(t, fs)

			rr, ww := mm.Pipe(testPipe)

			polltest.Within(t, "the server to get the request", func() { <-ready })

			// With the lock held, the writer stops at the point where it stores its error.
			mm.lock.Lock()
			unlock := sync.OnceFunc(mm.lock.Unlock)
			t.Cleanup(unlock)

			if _, err := io.WriteString(ww, tc.input); err != nil {
				t.Fatalf("write the pipe: %v", err)
			}

			// waiting counts the Pipe goroutines that wait for a lock in a call of fn.
			waiting := func(fn string) (n int) {
				for _, s := range pipeStacks() {
					if strings.Contains(s, fn) && strings.Contains(s, "sync.(*Mutex).Lock") {
						n++
					}
				}

				return n
			}

			polltest.Until(t, "the writer to store its error", func() bool { return waiting("miniclient.(*Conn).setErr(") == 1 })

			stop()

			// The reader must also wait. If it ends, the caller reads io.EOF.
			ended := false
			polltest.Until(t, "the reader to see the hang-up", func() bool {
				ended = len(pipeStacks()) < 2

				return ended || waiting("sync.(*Once).Do(") == 2
			})

			if ended {
				t.Errorf("the reader ended with the error %v in the client, want it to wait for the error of the writer", mm.err)
			}

			unlock()
			waitPipeDone(t)

			checkErr(t, mm.Error(), tc.wantErr, tc.wantErrPrefix)

			if err := ww.Close(); err != nil {
				t.Fatalf("close the write end: %v", err)
			}

			drain(t, rr)
			checkPipeRequest(t, fs)
		})
	}
}

// Bug: Pipe ended the process with log.Fatalln when os.Pipe failed.
func TestPipeNoFreeFDs(t *testing.T) {
	tests := []struct {
		name string
		free int // fds that are free when Pipe runs
	}{
		{name: "first pipe", free: 0},
		{name: "second pipe", free: 2},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fs := newFakeServer(t, pipeServer(nil))
			mm := dial(t, fs)
			before := openPipes(t)

			// The server must hold its fd for the connection before the fds run out.
			polltest.Until(t, "the server to accept", func() bool {
				fs.mu.Lock()
				defer fs.mu.Unlock()

				return len(fs.conns) == 1
			})

			release := fillFDs(t, tc.free)
			r, w := mm.Pipe(testPipe)
			release()

			if r != nil || w != nil {
				t.Errorf("Pipe() = %v, %v, want nil, nil", r, w)
				w.Close()
				waitPipeDone(t)
				drain(t, r)
			}

			err := mm.Error()
			checkErr(t, err, "", "local pipe: ")

			if err != nil && !strings.Contains(err.Error(), "too many open files") {
				t.Errorf("Error() = %q, want too many open files", err)
			}

			if added := newPipes(t, before); len(added) != 0 {
				t.Errorf("Pipe left the pipe fds %v open", added)
			}

			checkPipeRequest(t, fs)
		})
	}
}

func TestDial(t *testing.T) {
	tests := []struct {
		name    string
		setup   func(t *testing.T) string
		wantErr error
	}{
		{
			name: "listening",
			setup: func(t *testing.T) string {
				t.Helper()

				return newFakeServer(t, serveCommands).dir
			},
		},
		{
			name:    "no socket",
			setup:   func(t *testing.T) string { t.Helper(); return t.TempDir() },
			wantErr: syscall.ENOENT,
		},
		{
			name: "refused",
			setup: func(t *testing.T) string {
				t.Helper()

				dir := t.TempDir()

				ln, err := net.Listen("unix", filepath.Join(dir, "minimega"))
				if err != nil {
					t.Fatalf("listen: %v", err)
				}

				ln.(*net.UnixListener).SetUnlinkOnClose(false)
				ln.Close()

				return dir
			},
			wantErr: syscall.ECONNREFUSED,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := tc.setup(t)

			var (
				mm  *Conn
				err error
			)

			polltest.Within(t, "Dial", func() { mm, err = Dial(dir) })

			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Errorf("Dial() error = %v, want %v", err, tc.wantErr)
				}

				if mm != nil {
					t.Errorf("Dial() = %v, want nil", mm)
				}

				return
			}

			if err != nil {
				t.Fatalf("Dial() error = %v", err)
			}

			t.Cleanup(func() { mm.Close() })

			if want := filepath.Join(dir, "minimega"); mm.url != want {
				t.Errorf("url = %q, want %q", mm.url, want)
			}
		})
	}
}

func TestClose(t *testing.T) {
	mm := dial(t, newFakeServer(t, serveCommands))

	if err := mm.Close(); err != nil {
		t.Errorf("first Close() = %v, want nil", err)
	}

	if err := mm.Close(); !errors.Is(err, net.ErrClosed) {
		t.Errorf("second Close() = %v, want net.ErrClosed", err)
	}
}

func TestRun(t *testing.T) {
	tests := []struct {
		name          string
		tty           bool
		closeFirst    bool
		cmds          []string
		want          []Response
		wantErr       string
		wantErrPrefix string
		wantReqs      []Request
	}{
		{
			name:     "empty command sends nothing",
			cmds:     []string{"", "x"},
			want:     []Response{echoReply("x")},
			wantReqs: []Request{{Command: "x"}},
		},
		{
			name:     "one reply",
			cmds:     []string{"x"},
			want:     []Response{echoReply("x")},
			wantReqs: []Request{{Command: "x"}},
		},
		{
			name:     "more replies",
			cmds:     []string{"more", "x"},
			want:     append(append([]Response(nil), moreReplies...), echoReply("x")),
			wantReqs: []Request{{Command: "more"}, {Command: "x"}},
		},
		{
			name:     "status replies",
			cmds:     []string{"status"},
			want:     statusReplies,
			wantReqs: []Request{{Command: "status"}},
		},
		{
			name:     "tty",
			tty:      true,
			cmds:     []string{"x"},
			want:     []Response{echoReply("x")},
			wantReqs: []Request{{Command: "x", TTY: true}},
		},
		{
			name:     "server disconnects",
			cmds:     []string{"die"},
			wantErr:  "server disconnected",
			wantReqs: []Request{{Command: "die"}},
		},
		{
			name:          "bad reply",
			cmds:          []string{"garbage"},
			wantErrPrefix: "local command gob decode: ",
			wantReqs:      []Request{{Command: "garbage"}},
		},
		{
			name:          "closed connection",
			closeFirst:    true,
			cmds:          []string{"x"},
			wantErrPrefix: "local command gob encode: ",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fs := newFakeServer(t, serveCommands)
			mm := dial(t, fs)
			mm.TTY = tc.tty

			if tc.closeFirst {
				if err := mm.Close(); err != nil {
					t.Fatalf("Close: %v", err)
				}
			}

			var got []Response

			polltest.Within(t, "the Run responses", func() {
				for _, cmd := range tc.cmds {
					for r := range mm.Run(cmd) {
						got = append(got, *r)
					}
				}
			})

			if diff := cmp.Diff(tc.want, got, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("responses mismatch (-want +got):\n%s", diff)
			}

			if diff := cmp.Diff(tc.wantReqs, fs.requests(), cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("server requests mismatch (-want +got):\n%s", diff)
			}

			checkErr(t, mm.Error(), tc.wantErr, tc.wantErrPrefix)
		})
	}
}

func TestRunAndPrint(t *testing.T) {
	tests := []struct {
		name       string
		cmd        string
		page       bool
		pager      bool
		wantStdout string
		wantStderr string
		wantPages  []string
	}{
		{name: "print", cmd: "x", pager: true, wantStdout: "ran: x\n"},
		{name: "page", cmd: "x", page: true, pager: true, wantPages: []string{"ran: x"}},
		{name: "page without pager prints", cmd: "x", page: true, wantStdout: "ran: x\n"},
		{name: "each reply", cmd: "more", wantStdout: "one\ntwo\n"},
		{name: "error to stderr", cmd: "error", wantStderr: "Error (h): boom\n"},
		{
			name:       "page empty and error",
			cmd:        "error",
			page:       true,
			pager:      true,
			wantStderr: "Error (h): boom\n",
			wantPages:  []string{""},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mm := dial(t, newFakeServer(t, serveCommands))

			rec := &pageRecorder{}
			if tc.pager {
				mm.Pager = rec
			}

			stdout, stderr := captureOutput(t, func() {
				polltest.Within(t, "RunAndPrint", func() { mm.RunAndPrint(tc.cmd, tc.page) })
			})

			if stdout != tc.wantStdout {
				t.Errorf("stdout = %q, want %q", stdout, tc.wantStdout)
			}

			if stderr != tc.wantStderr {
				t.Errorf("stderr = %q, want %q", stderr, tc.wantStderr)
			}

			if diff := cmp.Diff(tc.wantPages, rec.got(), cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("pages mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestSuggest(t *testing.T) {
	tests := []struct {
		name          string
		closeFirst    bool
		input         string
		want          []string
		wantErr       string
		wantErrPrefix string
		wantReqs      []Request
	}{
		{
			name:     "suggestions",
			input:    "vm st",
			want:     []string{"vm st1", "vm st2"},
			wantReqs: []Request{{Suggest: "vm st"}},
		},
		{
			name:     "server disconnects",
			input:    "die",
			wantErr:  "server disconnected",
			wantReqs: []Request{{Suggest: "die"}},
		},
		{
			name:          "bad reply",
			input:         "garbage",
			wantErrPrefix: "local command gob decode: ",
			wantReqs:      []Request{{Suggest: "garbage"}},
		},
		{
			name:          "closed connection",
			closeFirst:    true,
			input:         "x",
			wantErrPrefix: "local command gob encode: ",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fs := newFakeServer(t, serveCommands)
			mm := dial(t, fs)

			if tc.closeFirst {
				if err := mm.Close(); err != nil {
					t.Fatalf("Close: %v", err)
				}
			}

			var got []string

			polltest.Within(t, "Suggest", func() { got = mm.Suggest(tc.input) })

			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("Suggest(%q) mismatch (-want +got):\n%s", tc.input, diff)
			}

			if diff := cmp.Diff(tc.wantReqs, fs.requests(), cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("server requests mismatch (-want +got):\n%s", diff)
			}

			checkErr(t, mm.Error(), tc.wantErr, tc.wantErrPrefix)
		})
	}
}

// FuzzRunStream feeds Run arbitrary reply streams. Error must be nil exactly
// when the stream ends with a final reply: not a status, and no more to come.
func FuzzRunStream(f *testing.F) {
	for _, seed := range []string{
		`{"Rendered":"a"}`,
		`{"More":true}{"Rendered":"b"}`,
		`{"Status":true}`,
		`{"Status":true}{"More":false}`,
		`{"Resp":5}`,
		``,
		`garbage`,
		`{"More":true}`,
	} {
		f.Add([]byte(seed))
	}

	f.Fuzz(func(t *testing.T, stream []byte) {
		client, server := net.Pipe()
		done := make(chan struct{})

		go func() {
			defer close(done)
			defer server.Close()

			var req Request
			if json.NewDecoder(server).Decode(&req) != nil {
				return
			}

			_, _ = server.Write(stream)
		}()

		mm := &Conn{url: "fuzz", conn: client, enc: json.NewEncoder(client), dec: json.NewDecoder(client)}

		var (
			last  *Response
			final bool
		)

		for r := range mm.Run("cmd") {
			if final {
				t.Errorf("Run sent %+v after the final reply %+v", *r, *last)
			}

			last = r
			final = !r.Status && !r.More
		}

		client.Close()
		<-done

		if err := mm.Error(); (err == nil) != final {
			t.Errorf("Error() = %v with the last reply %+v; want nil only after a final reply", err, last)
		}
	})
}
