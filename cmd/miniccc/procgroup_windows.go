// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

//go:build windows

package main

import (
	"os"
	"os/exec"
)

// setProcessGroup does nothing on Windows.
func setProcessGroup(cmd *exec.Cmd) {}

// killGroup kills the command. It does not kill the processes that the
// command started.
func killGroup(p *os.Process) error {
	return p.Kill()
}
