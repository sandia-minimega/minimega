// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

//go:build live

package docs

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/sandia-minimega/minimega/v2/tests/live/harness"
)

// docsScreenshots makes the miniweb screenshots of the documentation while the
// experiment of chapter 5 runs, if run.sh got LIVE_SCREENSHOTS=1.
func docsScreenshots(t *testing.T) {
	script := os.Getenv("LIVE_SCREENSHOTS_SCRIPT")
	if script == "" {
		return
	}

	dir := filepath.Join(os.Getenv("LIVE_ARTIFACTS"), "screenshots")
	out, err := exec.Command(script, harness.MiniwebURL, dir).CombinedOutput()
	t.Logf("%s", out)
	if err != nil {
		t.Errorf("%v: %v", filepath.Base(script), err)
	}
}
