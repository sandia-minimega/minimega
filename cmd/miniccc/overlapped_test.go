// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/internal/ron"
)

// fakePort is a serial port whose writes have the given results.
type fakePort struct {
	calls []string
	limit time.Duration // of the last waitWrite

	done      bool // the write ends in time
	waitErr   error
	cancelErr error
	n         int
	resultErr error
}

func (p *fakePort) waitWrite(limit time.Duration) (bool, error) {
	p.calls, p.limit = append(p.calls, "wait"), limit
	return p.done, p.waitErr
}

func (p *fakePort) cancelWrite() error {
	p.calls = append(p.calls, "cancel")
	return p.cancelErr
}

func (p *fakePort) writeResult() (int, error) {
	p.calls = append(p.calls, "result")
	return p.n, p.resultErr
}

// Bug: a write to the serial port of Windows had no time limit, so the agent did
// not go on when the host did not read.
func TestFinishWrite(t *testing.T) {
	aborted, failed := errors.New("aborted"), errors.New("failed")

	for _, tc := range []struct {
		name     string
		port     fakePort
		deadline time.Duration // from now, or 0 for none
		calls    string
		n        int
		err      error
	}{
		{"in time", fakePort{done: true, n: 5}, time.Minute, "wait result", 5, nil},
		{"error in time", fakePort{done: true, resultErr: failed}, time.Minute, "wait result", 0, failed},
		{"no deadline", fakePort{n: 5}, 0, "result", 5, nil},
		{"too late", fakePort{n: 2, resultErr: aborted}, time.Minute, "wait cancel result", 2, os.ErrDeadlineExceeded},
		{"deadline in the past", fakePort{resultErr: aborted}, -time.Minute, "wait cancel result", 0, os.ErrDeadlineExceeded},
		{"ends before the cancel", fakePort{n: 5}, time.Minute, "wait cancel result", 5, nil},
		{"wait fails", fakePort{waitErr: failed, resultErr: aborted}, time.Minute, "wait cancel result", 0, failed},
		// the result would wait for good
		{"cancel fails", fakePort{cancelErr: failed}, time.Minute, "wait cancel", 0, failed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var deadline time.Time
			if tc.deadline != 0 {
				deadline = time.Now().Add(tc.deadline)
			}

			n, err := finishWrite(&tc.port, deadline)
			if n != tc.n || !errors.Is(err, tc.err) {
				t.Errorf("finishWrite = %v, %v, want %v, %v", n, err, tc.n, tc.err)
			}
			if diff := cmp.Diff(strings.Fields(tc.calls), tc.port.calls); diff != "" {
				t.Errorf("calls (-want +got):\n%s", diff)
			}
			// less than the deadline, because some time went by since
			low, high := max(tc.deadline-30*time.Second, 0), max(tc.deadline, 0)
			if got := tc.port.limit; got < low || got > high {
				t.Errorf("wait of %v, want %v to %v", got, low, high)
			}
		})
	}
}

// stuckPort is a serial port that the host does not read.
type stuckPort struct {
	io.Reader
	deadline  time.Time
	cancelled chan struct{}
	closed    bool
}

func (p *stuckPort) SetWriteDeadline(d time.Time) error { p.deadline = d; return nil }
func (p *stuckPort) Write([]byte) (int, error)          { return finishWrite(p, p.deadline) }
func (p *stuckPort) Close() error                       { p.closed = true; return nil }
func (p *stuckPort) cancelWrite() error                 { close(p.cancelled); return nil }

func (p *stuckPort) waitWrite(limit time.Duration) (bool, error) {
	select {
	case <-p.cancelled:
		return true, nil
	case <-time.After(limit):
		return false, nil
	}
}

func (p *stuckPort) writeResult() (int, error) {
	<-p.cancelled
	return 0, errors.New("aborted")
}

// The agent closes a port that the host does not read, and mux then connects again.
func TestSendMessageStuckPort(t *testing.T) {
	shortWriteTimeout(t, 50*time.Millisecond)
	port := &stuckPort{cancelled: make(chan struct{})}
	setWriter(port)
	t.Cleanup(func() { setEncoder(nil) })

	var err error
	polltest.Within(t, "the end of the send", func() {
		err = sendMessage(&ron.Message{Type: ron.MESSAGE_CLIENT})
	})
	if !errors.Is(err, os.ErrDeadlineExceeded) || !port.closed {
		t.Errorf("sendMessage = %v, closed %v, want a timeout and a closed port", err, port.closed)
	}
}
