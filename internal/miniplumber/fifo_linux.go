// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

//go:build linux

package miniplumber

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// protectedFIFOs is the file of the fs.protected_fifos setting. It is a
// variable only so that tests can replace it.
var protectedFIFOs = "/proc/sys/fs/protected_fifos"

// checkProtectedFIFO applies fs.protected_fifos to fi, the FIFO that was opened
// at path. The kernel applies it only to an open with O_CREATE.
func checkProtectedFIFO(fi os.FileInfo, path string) error {
	// a setting that cannot be read is 0, which is off
	data, _ := os.ReadFile(protectedFIFOs)
	setting, _ := strconv.Atoi(strings.TrimSpace(string(data)))
	if setting < 1 {
		return nil
	}

	// The owner of the FIFO can replace it with a link after the open, so look at
	// the folder in path too.
	folders := []string{filepath.Dir(path)}
	if target, err := filepath.EvalSymlinks(path); err == nil {
		folders = append(folders, filepath.Dir(target))
	} else if now, statErr := os.Stat(path); statErr != nil || !os.SameFile(fi, now) {
		// else a pipe with no name, such as /dev/stdout, which is in no folder
		return err
	}

	fifoUID := fi.Sys().(*syscall.Stat_t).Uid
	for _, folder := range folders {
		dir, err := os.Stat(folder)
		if err != nil {
			return err
		}

		dirUID := dir.Sys().(*syscall.Stat_t).Uid
		if refuseFIFO(dir.Mode(), dirUID, fifoUID, uint32(os.Geteuid()), setting) {
			return &os.PathError{Op: "open", Path: path, Err: syscall.EACCES}
		}
	}

	return nil
}

// refuseFIFO is the rule of may_create_in_sticky in the Linux kernel for a FIFO
// in a folder, where setting is the value of fs.protected_fifos.
func refuseFIFO(dirMode os.FileMode, dirUID, fifoUID, euid uint32, setting int) bool {
	if setting < 1 || dirMode&os.ModeSticky == 0 || fifoUID == euid || fifoUID == dirUID {
		return false
	}

	return dirMode&0002 != 0 || setting >= 2 && dirMode&0020 != 0
}
