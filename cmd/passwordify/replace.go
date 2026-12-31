// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"crypto/rand"
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

// replaceFile calls write with a new file, then moves it to path with the owner
// and mode of the old one. If write fails, path is unchanged. A destination
// that is not a regular file, such as a named pipe, goes to write directly. It opens the
// directory and the destination only once: another user can own the directory
// and swap its names at any time.
func replaceFile(path string, write func(out *os.File) error) error {
	folder, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer folder.Close()

	name := filepath.Base(path)
	info, err := folder.Lstat(name)
	exists, link := err == nil, false
	if exists && info.Mode()&os.ModeSymlink != 0 {
		link = true
		_, err = os.Stat(path)
		exists = !errors.Is(err, os.ErrNotExist)
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}

	var out *os.File    // the destination, if it exists
	var old os.FileInfo // of out
	rename := !link     // a rename replaces a symlink, and only one of two hard links
	toStdout := false   // out is the same file as stdout
	if exists {
		if out, err = openDestination(folder, path, link); err != nil {
			return err
		}
		defer out.Close()
		if old, err = out.Stat(); err != nil {
			return err
		}
		if !old.Mode().IsRegular() {
			return errors.Join(write(out), out.Close())
		}
		if stdout, err := os.Stdout.Stat(); err == nil {
			toStdout = link && os.SameFile(old, stdout)
		}
		rename = rename && old.Sys().(*syscall.Stat_t).Nlink == 1
	}

	var f *os.File // the new image
	tmp := ".passwordify-" + rand.Text()
	if rename {
		perm := os.FileMode(0666)
		if out != nil {
			perm = 0600 // until it gets the owner and mode of the old one
		}
		f, err = folder.OpenFile(tmp, os.O_RDWR|os.O_CREATE|os.O_EXCL, perm)
		if err == nil {
			defer folder.Remove(tmp) // a no-op after the rename
		} else if out != nil && errors.Is(err, unix.EROFS) {
			rename = false // the destination is a mount in a read-only directory
		} else {
			return err
		}
	}
	if !rename {
		if f, err = os.CreateTemp("", "passwordify-image"); err != nil {
			return err
		}
		if err := os.Remove(f.Name()); err != nil {
			return err
		}
	}
	defer f.Close()

	if err := write(f); err != nil {
		return err
	}
	if rename {
		if err := renameFile(folder, f, tmp, name, old); out == nil || !errors.Is(err, unix.EBUSY) {
			return err
		}
		// the destination is a mount
	}

	if toStdout {
		// write at the offset of stdout: the file can hold output of other programs
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return err
		}
		_, err := io.Copy(os.Stdout, f)
		return err
	}
	if out == nil { // a dangling symlink
		if out, err = openDestination(folder, path, link); err != nil {
			return err
		}
		defer out.Close()
	}
	return errors.Join(overwrite(out, f), out.Close())
}

// overwrite copies f into out. It writes past the end of the old data first, so
// that a full disk fails before the old data changes.
func overwrite(out, f *os.File) error {
	outInfo, err1 := out.Stat()
	info, err2 := f.Stat()
	if err := errors.Join(err1, err2); err != nil {
		return err
	}

	old, size := outInfo.Size(), info.Size()
	if size > old {
		_, err := io.Copy(io.NewOffsetWriter(out, old), io.NewSectionReader(f, old, size-old))
		if err == nil {
			err = out.Sync() // some filesystems report a full disk only now
		}
		if err != nil {
			return errors.Join(err, out.Truncate(old))
		}
	}
	if _, err := io.Copy(io.NewOffsetWriter(out, 0), io.NewSectionReader(f, 0, min(size, old))); err != nil {
		return err
	}
	return out.Truncate(size)
}

// renameFile renames the open file f from tmp to name, both in folder. f gets
// the owner and mode of old, if any.
func renameFile(folder *os.Root, f *os.File, tmp, name string, old os.FileInfo) error {
	if old != nil {
		stat := old.Sys().(*syscall.Stat_t)
		if err := errors.Join(f.Chown(int(stat.Uid), int(stat.Gid)), f.Chmod(old.Mode())); err != nil {
			return err
		}
	}
	// the new image must be on disk before the old one is gone
	if err := f.Sync(); err != nil {
		return err
	}
	dir, err := folder.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	return unix.Renameat(int(dir.Fd()), tmp, int(dir.Fd()), name)
}

// openDestination opens path for writing, as a shell redirect does: the kernel
// decides whether to follow a symlink or to open another user's file in /tmp.
// Only a symlink is opened by path: other names must not lead out of folder.
// The open of a named pipe waits for a reader, or for a signal.
func openDestination(folder *os.Root, path string, link bool) (*os.File, error) {
	var f *os.File
	opened := make(chan error, 1)
	go func() {
		const flags = os.O_WRONLY | os.O_CREATE // the kernel checks more with O_CREATE
		var err error
		if link {
			f, err = os.OpenFile(path, flags, 0666)
		} else {
			f, err = folder.OpenFile(filepath.Base(path), flags, 0666)
		}
		opened <- err
	}()

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case err := <-opened:
		return f, err
	}
}
