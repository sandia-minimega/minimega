// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"go.uber.org/goleak"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

// TestExtraArgument checks that miniweb exits when its command line has an
// argument that is not a flag. The flag package ignores each flag after such
// an argument, so miniweb would start without -passwords, -cert, and -key.
func TestExtraArgument(t *testing.T) {
	if os.Getenv("MINIWEB_TEST_MAIN") == "1" {
		os.Args = []string{"miniweb", "-addr=127.0.0.1:0", "stray", "-passwords=/nonexistent"}
		main()
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer

	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestExtraArgument$")
	cmd.Env = append(os.Environ(), "MINIWEB_TEST_MAIN=1")
	// an empty directory has no web root, so miniweb cannot start a server
	cmd.Dir = t.TempDir()
	cmd.Stdout = &out
	cmd.Stderr = &out

	err = cmd.Run()
	if ctx.Err() != nil {
		t.Fatalf("miniweb did not exit: %v", out.String())
	}
	if err == nil {
		t.Fatalf("miniweb exited with status 0: %v", out.String())
	}
	if !strings.Contains(out.String(), `unexpected argument "stray"`) {
		t.Fatalf("miniweb did not report the argument: %v", out.String())
	}
}
