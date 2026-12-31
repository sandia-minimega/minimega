// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"
	"fmt"
	"os"
	"time"
)

// overlappedWriter is a Windows serial port with a write in progress.
type overlappedWriter interface {
	// waitWrite waits up to limit, and reports whether the write finished.
	waitWrite(limit time.Duration) (bool, error)
	// cancelWrite cancels the write. A write that already finished is not an error.
	cancelWrite() error
	// writeResult waits for the write to finish and returns its result.
	writeResult() (int, error)
}

// finishWrite cancels the write at the deadline, and sendOn then closes the
// connection. This file builds on every OS so that the tests can run it.
func finishWrite(w overlappedWriter, deadline time.Time) (int, error) {
	if deadline.IsZero() {
		return w.writeResult()
	}

	done, err := w.waitWrite(max(time.Until(deadline), 0))
	if done {
		return w.writeResult()
	}
	if err == nil {
		err = fmt.Errorf("serial write: %w", os.ErrDeadlineExceeded)
	}

	if cerr := w.cancelWrite(); cerr != nil {
		// the write may still be running, and writeResult would wait for it
		return 0, errors.Join(err, fmt.Errorf("canceling serial write: %w", cerr))
	}
	n, rerr := w.writeResult()
	if rerr == nil {
		return n, nil // finished before the cancel
	}

	return n, err
}
