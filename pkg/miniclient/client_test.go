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

	polltest.Until(t, "the pipe reader to stop", func() bool { return fileClosed(rr) })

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

			polltest.Until(t, "the pipe reader to stop", func() bool { return fileClosed(rr) })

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
	polltest.Until(t, "the pipe reader to stop", func() bool { return fileClosed(rr) })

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

	polltest.Until(t, "the pipe reader to stop", func() bool { return fileClosed(rr) })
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
