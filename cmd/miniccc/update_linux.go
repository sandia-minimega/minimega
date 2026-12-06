// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

//go:build linux

package main

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// execUpdated replaces the process with the updated binary.
var execUpdated = syscall.Exec

func restartUpdated(path, update string) error {
	restore, err := installUpdate(path, update)
	if err != nil {
		return err
	}

	// A new binary that stops cannot restore the old one. The supervisor does
	// that, so only a supervised agent writes the marker.
	if supervised {
		if err := writeUpdateMarker(updateBackupPath(path)); err != nil {
			return errors.Join(fmt.Errorf("write update marker: %w", err), restore())
		}
	}
	// The exec skips the deferred cleanup of a command that runs now.
	os.Remove(inflightPath())
	if err := execUpdated(path, os.Args, agentEnviron()); err != nil {
		clearUpdateMarker()
		return errors.Join(fmt.Errorf("start updated client: %w", err), restore())
	}
	return nil
}

func writeUpdateMarker(backup string) error {
	return os.WriteFile(updateMarkerPath(), []byte(backup), 0600)
}

// rollbackUpdate restores the backup of an update that the marker names. It
// deletes the marker first, so each marker causes one rollback. It reports
// whether it restored the backup.
func rollbackUpdate(exe string) (bool, error) {
	backup, err := os.ReadFile(updateMarkerPath())
	if err != nil {
		return false, nil
	}
	clearUpdateMarker()

	if err := os.Rename(string(backup), exe); err != nil {
		return false, err
	}
	return true, nil
}
