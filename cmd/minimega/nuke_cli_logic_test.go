// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

func TestNukeBridgeNames(t *testing.T) {
	setupClearVLANsBlacklist(t)
	logs := nsTLog(t, log.WARN)
	if got := nukeBridgeNames(true); got != nil {
		t.Errorf("no file: %q", got)
	}

	path := cliTWrite(t, *f_base, "bridges", "Bridge Existed VLANs\nb0 false 1\nb1 true 2\nx\nb2 false 3\n")
	if diff := cmp.Diff([]string{"b0", "b2"}, nukeBridgeNames(false)); diff != "" {
		t.Errorf("new bridges (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff([]string{"b0", "b1", "b2"}, nukeBridgeNames(true)); diff != "" {
		t.Errorf("all bridges (-want +got):\n%s", diff)
	}

	// Bug: nukeBridgeNames left the bridges file open.
	fds, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	for _, fd := range fds {
		if dst, err := os.Readlink(filepath.Join("/proc/self/fd", fd.Name())); err == nil && dst == path {
			t.Errorf("descriptor %v of %v is open", fd.Name(), path)
		}
	}
	if got := logs.String(); got != "" {
		t.Errorf("log = %q", got)
	}

	// Bug: a line that is too long ended the list with no error.
	cliTWrite(t, *f_base, "bridges", "Bridge Existed VLANs\nb0 false 1\nb1 false "+strings.Repeat("x", 1<<16)+"\nb2 false 2\n")
	nukeBridgeNames(false)
	if want := "unable to read all of the bridges file: "; !strings.Contains(logs.String(), want) {
		t.Errorf("log = %q, want %q", logs, want)
	}
}
