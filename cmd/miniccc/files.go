// Copyright 2015-2023 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/ron"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// sendFiles reads the files and sends them in multiple chunks to the server.
// It tries every file and returns all errors.
func sendFiles(ID int, files []string) error {
	var errs []error

	// expand and try to read each of the files
	for _, f := range files {
		log.Info("sending file %v", f)

		names, err := filepath.Glob(f)
		if err != nil {
			errs = append(errs, err)
			continue
		}

		if len(names) == 0 {
			errs = append(errs, fmt.Errorf("no such file: %v", f))
			continue
		}

		for _, name := range names {
			if err := sendFile(ID, name); err != nil {
				errs = append(errs, err)
				continue
			}
		}
	}

	return errors.Join(errs...)
}

func sendFile(ID int, filename string) error {
	log.Debug("sendFile: %v for command %v", filename, ID)

	// SendFile reports a file that it cannot read to the server and then
	// returns nil. Keep that error for the response of the command.
	var failed error

	// TODO: Change PART_SIZE based on memory size?
	err := ron.SendFile("/", filename, ID, ron.PART_SIZE, func(m *ron.Message) error {
		if m.Error != "" {
			failed = fmt.Errorf("file %v: %v", filename, m.Error)
		}
		return sendMessage(m)
	})

	return errors.Join(err, failed)
}

// How long to wait for the next chunk of a file before we give up.
var fileIdleTimeout = 30 * time.Second

// recvFiles retrieves a list of files from the ron server by requesting each
// one individually. It stops at the first error. It also stops if the session
// ends, which means the connection is lost.
func recvFiles(files []string, destination string, s *session) error {
	start := time.Now()
	var size int64
	destDir := recvDir(*f_path, destination)

	for _, v := range files {
		log.Info("requesting file %v", v)

		dst := filepath.Join(destDir, v)

		// A handler of a lost connection must not send a request on the new
		// connection.
		select {
		case <-s.done:
			return fmt.Errorf("connection lost before file %v", v)
		default:
		}

		// Chunks of an earlier transfer are no use now.
		s.drain()

		// Opening a FIFO waits for a writer, and nothing can stop that.
		if fi, err := os.Stat(dst); err == nil && !fi.Mode().IsRegular() {
			return fmt.Errorf("file %v: %v is not a regular file", v, dst)
		}

		m := &ron.Message{
			Type: ron.MESSAGE_FILE,
			UUID: client.UUID,
			File: &ron.File{
				Name: v,
			},
		}

		// Tell the server about our copy. A server that has the same file
		// answers Unchanged. An old server ignores this and sends the file.
		m.File.Size, m.File.Hash = hashFile(dst)

		// Hashing can take long. The send fails if the connection was lost.
		if err := s.send(m); err != nil {
			return fmt.Errorf("requesting file %v: %w", v, err)
		}

		n, err := recvFile(v, dst, s)
		if err != nil {
			return err
		}

		size += n
	}

	d := time.Since(start)
	rate := (float64(size) / 1024 / d.Seconds())

	log.Debug("received %v bytes in %v (%v KBps)", size, d, rate)

	return nil
}

// recvFile receives all parts of one file and returns its size. If it gives
// up while the server may still send chunks, it drops the connection.
func recvFile(name, dst string, s *session) (size int64, err error) {
	// the temporary file of the transfer
	var tmp string
	defer func() {
		if err != nil {
			os.Remove(tmp) // nothing to remove if there is no tmp
		}
	}()

	idle := time.NewTimer(fileIdleTimeout)
	defer idle.Stop()

	for {
		var resp *ron.Message

		select {
		case resp = <-s.files:
		case <-s.done:
			return size, fmt.Errorf("connection lost while receiving file %v", name)
		case <-idle.C:
			// Chunks that come later would look like the answer to the next
			// request.
			s.drop()
			return size, fmt.Errorf("timed out waiting for file %v", name)
		}

		if resp.File.Name != name {
			// A late chunk of an earlier transfer. The idle timer limits
			// the wait for our own chunks.
			log.Info("dropping chunk of %v while receiving %v", resp.File.Name, name)
			continue
		}

		idle.Reset(fileIdleTimeout)

		// unable to retrieve this file, and no more chunks follow
		if resp.Error != "" {
			return size, fmt.Errorf("file %v: %v", name, resp.Error)
		}

		// the server has the same file as our copy
		if resp.File.Unchanged {
			log.Info("file %v is up to date", dst)
			return size, nil
		}

		// a chunk is missing, and the file would have a hole
		if resp.File.Offset != size {
			s.drop()
			return size, fmt.Errorf("file %v: chunk at offset %v, want %v", name, resp.File.Offset, size)
		}

		if err := resp.File.Recv(dst, &tmp); err != nil {
			s.drop()
			return size, fmt.Errorf("file %v: %w", name, err)
		}

		size += int64(len(resp.File.Data))

		if resp.File.EOF {
			return size, nil
		}
	}
}

// hashFile returns the size and the sha256 (hex) of the file. The hash is
// empty if there is no file to compare.
func hashFile(path string) (n int64, sum string) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()

	h := sha256.New()
	if n, err = io.Copy(h, f); err != nil {
		return n, ""
	}

	return n, hex.EncodeToString(h.Sum(nil))
}

// recvDir returns the client directory that receives sent files. A relative
// destination is below the files directory in base.
func recvDir(base, destination string) string {
	dir := filepath.Join(base, "files")

	if destination == "" {
		return dir
	}

	// On Windows, IsAbs is false for a path such as \opt that has no drive.
	if filepath.IsAbs(destination) || os.IsPathSeparator(destination[0]) {
		return filepath.Clean(destination)
	}

	return filepath.Join(dir, destination)
}
