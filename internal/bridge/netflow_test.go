// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package bridge

import (
	"errors"
	"strings"
	"testing"

	"go.uber.org/goleak"
)

// NewNetflow left the UDP socket and its reader when ovs-vsctl failed.
func TestNewNetflowFailure(t *testing.T) {
	fail := true
	failOVS(t, &fail, "ovs down")

	opt := goleak.IgnoreCurrent()
	b := newTestBridge(&fakeReaper{})

	if nf, err := b.NewNetflow(10); err == nil || !strings.Contains(err.Error(), "ovs down") || nf != nil {
		t.Errorf("NewNetflow = %v, %v, want the error of ovs-vsctl", nf, err)
	}
	if _, err := b.GetNetflow(); !errors.Is(err, ErrNoNetflow) {
		t.Errorf("GetNetflow after a failed NewNetflow: %v, want %v", err, ErrNoNetflow)
	}

	goleak.VerifyNone(t, opt)
}
