// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package miniclient

import (
	"encoding/json"
	"io"
	"strings"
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
