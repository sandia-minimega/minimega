// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package miniclient

import (
	"encoding/json"
	"io"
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
