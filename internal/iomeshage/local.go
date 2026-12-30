// Copyright 2017-2021 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package iomeshage

import (
	"errors"
	"fmt"
	"io"
	"io/ioutil"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// FileInfo is used by the calling API to describe existing files.
type FileInfo struct {
	// Path is the absolute path to the file
	Path string

	// Size of the file
	Size int64

	// Modification time of the file
	ModTime time.Time

	// Murmur3 hash of the file
	Hash string

	// embed
	os.FileMode
}

func newFileInfo(path, hash string, fi os.FileInfo) FileInfo {
	return FileInfo{
		Path:     path,
		Size:     fi.Size(),
		ModTime:  fi.ModTime(),
		Hash:     hash,
		FileMode: fi.Mode(),
	}
}

func (f FileInfo) numParts() int64 {
	if f.IsDir() {
		return 0
	}

	return (f.Size + PART_SIZE - 1) / PART_SIZE
}

func (iom *IOMeshage) Rel(info FileInfo) string {
	rel, err := filepath.Rel(iom.base, info.Path)
	if err != nil {
		log.Error("file info from outside iomBase: %v", info.Path)
		return ""
	}

	return rel

}

// List files and directories on the local node. List on a file returns the
// info for that file only. List on a directory returns the contents of that
// directory. Supports expanding globs. When recursive is true, reports all
// files and directories below the specified path(s). A symlink to a directory
// is followed only if path names it, and never back to a parent directory when
// recursive is true.
func (iom *IOMeshage) List(path string, recurse bool) ([]FileInfo, error) {
	pattern := iom.cleanPath(path)
	glob, err := filepath.Glob(pattern)
	if err != nil {
		return nil, err
	}

	// the only match is the file that the caller named
	exact := len(glob) == 1 && glob[0] == pattern

	var res []FileInfo

	for _, f := range glob {
		// in-progress transfers are not files to serve
		if iom.isTransferPath(f) {
			continue
		}

		info, err := os.Stat(f)
		if !exact && (os.IsNotExist(err) || errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.ENOTDIR)) {
			log.Info("skipping broken symlink: %v", f)
			continue
		} else if err != nil {
			return nil, err
		}

		if !info.IsDir() {
			res = append(res, newFileInfo(f, iom.getHash(f), info))
			continue
		}

		if !recurse {
			files, err := ioutil.ReadDir(f)
			if err != nil {
				return nil, err
			}

			for _, info := range files {
				path := filepath.Join(f, info.Name())
				if iom.isTransferPath(path) {
					continue
				}
				res = append(res, newFileInfo(path, iom.getHash(path), info))
			}

			continue
		}

		// Recurse on a directory. The trailing slash makes Walk follow f if it
		// is a symlink. Walk does not follow the symlinks below f.
		root := f + string(filepath.Separator)
		if iom.leadsBack(f) {
			root = f
		}
		err = filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
			if errors.Is(err, os.ErrNotExist) && path != root {
				// removed during the walk, such as a transfer that finished
				return nil
			} else if err != nil {
				return err
			}

			if iom.isTransferPath(path) {
				if info.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}

			if !info.IsDir() {
				res = append(res, newFileInfo(path, iom.getHash(path), info))
			}

			return nil
		})

		if err != nil {
			return nil, err
		}
	}

	return res, nil
}

// leadsBack reports whether f is a symlink to a directory above it. A node
// that followed it would request the files below it forever.
func (iom *IOMeshage) leadsBack(f string) bool {
	if f == iom.base || !isLink(f) {
		return false
	}

	target, err := filepath.EvalSymlinks(f)
	if err != nil {
		return true
	}

	for dir := filepath.Dir(f); ; dir = filepath.Dir(dir) {
		resolved, err := filepath.EvalSymlinks(dir)
		if err != nil {
			return true
		}
		if rel, err := filepath.Rel(target, resolved); err == nil && filepath.IsLocal(rel) {
			return true
		}

		// a base directory whose name is a pattern can match another directory
		if dir == iom.base || dir == filepath.Dir(dir) {
			return false
		}
	}
}

// Delete a file or directory on the local node. Supports Globs. "/" deletes all
// files, but an empty path is an error.
func (iom *IOMeshage) Delete(path string) error {
	if path == "" {
		return errors.New("empty file name")
	}

	glob, err := filepath.Glob(iom.cleanPath(path))
	if err != nil {
		return err
	}

	for _, f := range glob {
		if f == iom.base {
			// the user *probably* doesn't want to actually remove the iom.base
			// directory since them they wouldn't be able to transfer any more
			// files. Instead, remove all its contents.
			log.Info("deleting iomeshage directory contents")
			files, err := ioutil.ReadDir(f)
			if err != nil {
				return err
			}

			for _, file := range files {
				if err := os.RemoveAll(filepath.Join(f, file.Name())); err != nil {
					return err
				}
			}

			continue
		}

		if err := os.RemoveAll(f); err != nil {
			return err
		}
	}

	return nil
}

// cleanPath returns the a full path rooted in the iom base directory.
func (iom *IOMeshage) cleanPath(path string) string {
	// prepend a "/" to the directory so that commands can't affect files above
	// the iom.base directory. For example, filepath.Clean will replace "/../"
	// with "/".
	path = filepath.Join(iom.base, filepath.Clean("/"+path))
	log.Debug("cleaned path is %v", path)

	return path
}

// Read a filepart and return a byteslice.
func (iom *IOMeshage) readPart(filename string, part int64) ([]byte, error) {
	if !strings.HasPrefix(filename, iom.base) {
		filename = filepath.Join(iom.base, filename)
	}
	f, err := os.Open(filename)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	// we do have the file, calculate the number of parts
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}

	parts := (fi.Size() + PART_SIZE - 1) / PART_SIZE // integer divide with ceiling instead of floor
	if part < 0 || part >= parts {
		return nil, fmt.Errorf("part %v is beyond the %v parts of the file", part, parts)
	}

	return readPartAt(f, part)
}

// readPartAt reads up to PART_SIZE bytes of part from f.
func readPartAt(f io.ReaderAt, part int64) ([]byte, error) {
	data := make([]byte, PART_SIZE)
	n, err := f.ReadAt(data, part*PART_SIZE)
	if err != nil && err != io.EOF {
		return nil, err
	}
	if n == 0 {
		return nil, fmt.Errorf("part %v is empty", part)
	}

	return data[:n], nil
}

func (iom *IOMeshage) getHash(path string) string {
	if !filepath.IsAbs(path) {
		path = iom.cleanPath(path)
	}

	iom.hashLock.RLock()
	defer iom.hashLock.RUnlock()

	return iom.hashes[path]
}

func (iom *IOMeshage) updateHash(path, hash string) {
	if !filepath.IsAbs(path) {
		path = iom.cleanPath(path)
	}

	iom.hashLock.Lock()
	defer iom.hashLock.Unlock()

	if hash == "" {
		delete(iom.hashes, path)
	} else {
		iom.hashes[path] = hash
	}
}

// deleteHashes removes the hash of path and of everything below it.
func (iom *IOMeshage) deleteHashes(path string) {
	if !filepath.IsAbs(path) {
		path = iom.cleanPath(path)
	}

	below := path + string(filepath.Separator)

	iom.hashLock.Lock()
	defer iom.hashLock.Unlock()

	for p := range iom.hashes {
		if p == path || strings.HasPrefix(p, below) {
			delete(iom.hashes, p)
		}
	}
}

// stream reads a file from the local node's filesystem and returns the parts
// via a channel.
func stream(fname string) (chan StreamPart, error) {
	out := make(chan StreamPart)

	f, err := os.Open(fname)
	if err != nil {
		return nil, err
	}

	go func() {
		defer f.Close()
		defer close(out)

		for {
			buf := make([]byte, PART_SIZE)

			n, err := f.Read(buf)
			if err == io.EOF {
				log.Info("finished streaming: %v", fname)
				return
			} else if err != nil {
				log.Error("streaming %v failed: %v", fname, err)
				out <- StreamPart{Err: err}
				return
			}

			out <- StreamPart{Data: buf[:n]}
		}
	}()

	return out, nil
}

// touch creates an empty file and all its parent directories.
func touch(fname string, perm os.FileMode) error {
	// create parent directories
	if err := os.MkdirAll(filepath.Dir(fname), 0755); err != nil {
		return err
	}

	f, err := os.Create(fname)
	if err != nil {
		return err
	}
	f.Close()

	log.Debug("changing permissions: %v %v", fname, perm)
	return os.Chmod(fname, perm)
}
