// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// baseLock holds the shared lock on the base directory until minimega exits.
var baseLock *os.File

// lockBase calls clean if no other minimega holds a lock on the base
// directory. A PID check would miss a minimega in a container that shares it.
func lockBase(clean func()) error {
	f, err := os.Open(*f_base)
	if err != nil {
		return err
	}

	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err == nil {
		clean()
	} else if errors.Is(err, syscall.EWOULDBLOCK) {
		log.Warn("another minimega is using %v", *f_base)
	} else {
		f.Close()
		return err
	}

	// blocks until another minimega finishes its clean-up
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH); err != nil {
		f.Close()
		return err
	}
	baseLock = f

	return nil
}

// containerCleanDead removes the files of a crashed minimega's dead containers,
// which would break a new container with the same VM ID. The caller must hold
// the exclusive lock on the base directory.
func containerCleanDead() {
	links, _ := filepath.Glob(filepath.Join(containerNetnsDir, "meganet_*"))
	for _, link := range links {
		if containerNetnsRuns(link) {
			log.Warn("%v is the network namespace of a running container, use nuke to kill it", link)
		} else if err := os.Remove(link); err != nil {
			log.Error("unable to remove netns symlink of dead container: %v", err)
		}
	}

	entries, err := os.ReadDir(*f_base)
	if err != nil {
		log.Error("unable to scan for dead containers: %v", err)
		return
	}

	for _, e := range entries {
		if _, err := strconv.Atoi(e.Name()); err != nil || !e.IsDir() {
			continue
		}

		// a link that remains belongs to a running container
		if _, err := os.Lstat(filepath.Join(containerNetnsDir, "meganet_"+e.Name())); err == nil {
			continue
		}

		if err := containerRemoveDead(filepath.Join(*f_base, e.Name())); err != nil {
			log.Error("unable to remove files of dead container %v: %v", e.Name(), err)
		}
	}
}

// containerNetnsRuns returns true if link points to a network namespace other
// than minimega's own, which a reused PID of a dead container can share.
func containerNetnsRuns(link string) bool {
	target, err := os.Stat(link)
	if err != nil {
		return !os.IsNotExist(err)
	}

	own, err := os.Stat("/proc/self/ns/net")

	return err != nil || !os.SameFile(target, own)
}

// containerRemoveDead removes the overlay and instance directory of a dead
// container. It ignores the directory of any other VM type.
func containerRemoveDead(dir string) error {
	fs, snapshot, ok := containerSaved(dir)
	if !ok {
		return nil
	}

	log.Info("removing files of dead container: %v", dir)

	if err := containerUnmountDead(dir); err != nil {
		return err
	}

	if !snapshot && fs != "" {
		if err := removeDeadSocket(filepath.Join(fs, "cc")); err != nil {
			return err
		}
	}

	if err := removeAliases(dir); err != nil {
		return err
	}

	return os.RemoveAll(dir)
}

// removeAliases removes every namespace alias that points to the VM directory
// dir.
func removeAliases(dir string) error {
	root := filepath.Join(filepath.Dir(dir), "namespaces")

	return filepath.WalkDir(root, func(path string, _ os.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}

		if target, err := os.Readlink(path); err == nil && target == dir {
			return os.Remove(path)
		}

		return nil
	})
}

// containerSaved returns the filesystem of the container in dir and whether it
// used a snapshot. ok is false if dir belongs to another type of VM.
func containerSaved(dir string) (fs string, snapshot, ok bool) {
	exists := func(name string) bool {
		_, err := os.Lstat(filepath.Join(dir, name))
		return err == nil
	}
	snapshot = exists("fs_work")

	// a failed launch wrote no config, but only a container has these files
	if !exists("config") {
		return "", snapshot, snapshot || exists("uuid")
	}

	f, err := os.Open(filepath.Join(dir, "config"))
	if err != nil {
		return "", false, false
	}
	defer f.Close()

	// a later VM may reuse the directory of an old container, so the files
	// above prove nothing. Only a container's config has a filesystem.
	for scanner := newConfigScanner(f); scanner.Scan(); {
		if args := splitArgs(scanner.Text()); len(args) == 4 && args[2] == "filesystem" {
			return args[3], snapshot, true
		}
	}

	return "", false, false
}

// containerUnmountDead unmounts the overlay below dir. Any other mount below
// dir is an error, since the caller deletes everything below dir.
func containerUnmountDead(dir string) error {
	// the mount table has absolute paths with symlinks resolved
	dir, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	if dir, err = filepath.EvalSymlinks(dir); err != nil {
		return err
	}

	mounts, err := os.ReadFile(containerMounts)
	if err != nil {
		return err
	}

	fs := filepath.Join(dir, "fs")
	for _, l := range strings.Split(string(mounts), "\n") {
		f := strings.Fields(l)
		if len(f) < 2 || !strings.HasPrefix(f[1], ccMountEscape.Replace(dir)+"/") {
			continue
		}

		if f[1] != ccMountEscape.Replace(fs) || !strings.HasPrefix(f[0], "megamount_") {
			return fmt.Errorf("%v is still mounted", f[1])
		}
		if err := containerUnmount(fs, 0); err != nil {
			return fmt.Errorf("overlay unmount %v: %w", fs, err)
		}
	}

	return nil
}

// removeDeadSocket removes a unix socket that no process listens on.
func removeDeadSocket(path string) error {
	fi, err := os.Lstat(path)
	if err != nil || fi.Mode()&os.ModeSocket == 0 {
		return nil
	}

	conn, err := net.Dial("unix", path)
	if err == nil {
		return conn.Close()
	}
	if !errors.Is(err, syscall.ECONNREFUSED) {
		return err
	}

	return os.Remove(path)
}
