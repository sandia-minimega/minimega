// Copyright 2019-2021 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package ron

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// File sent from server to client or client to server. The ID and name
// uniquely identify the transfer. Perm is only used for the first chunk. EOF
// signals that this is the last data chunk.
type File struct {
	ID     int         // command that requested the file
	Name   string      // name of the file
	Perm   os.FileMode // permissions
	Update bool        // file is a miniccc auto-update binary

	Data   []byte // data chunk
	Offset int64  // offset for this chunk
	EOF    bool   // final chunk in file

	// Size and Hash are set in a file request when the client has a copy of
	// the file. The server replies with one Unchanged message if its file is
	// the same. Old peers ignore these fields.
	Size      int64  // size of the client copy
	Hash      string // sha256 of the client copy, in hex
	Unchanged bool   // reply: the copy is the same, no data follows
}

// errNoFirstPart is the error for a part of a file whose first part did not
// arrive.
var errNoFirstPart = errors.New("the file did not start at offset 0")

// Recv part of a file. It writes the data to a temporary file next to fpath.
// tmp holds the name of that file between calls. It starts empty. The chunk at
// offset 0 starts a new temporary file, and the last chunk renames it to
// fpath. This replaces an existing file in one step. The name is random, so it
// cannot be the name of another file that the same transfer installs. The name
// is short, so it fits when the name of fpath is long.
func (f *File) Recv(fpath string, tmp *string) error {
	if f.Offset == 0 {
		// An older transfer that stopped leaves a file. Remove it.
		if *tmp != "" {
			os.Remove(*tmp)
		}
		*tmp = filepath.Join(filepath.Dir(fpath), fmt.Sprintf(".partial-%x", rand.Uint64()))
	} else if *tmp == "" {
		return fmt.Errorf("file %v: chunk at offset %v without the first chunk", f.Name, f.Offset)
	}

	if err := f.Write(*tmp); err != nil {
		return err
	}

	if f.EOF {
		err := os.Rename(*tmp, fpath)
		if err == nil {
			*tmp = ""
		}
		return err
	}

	return nil
}

// Write file data to fpath at the appropriate permissions and offset. Creates
// the parent directory if needed.
func (f *File) Write(fpath string) error {
	dir := filepath.Dir(fpath)

	if err := os.MkdirAll(dir, os.FileMode(0770)); err != nil {
		return err
	}

	// The chunk at offset 0 starts the file. Drop the data of an older copy,
	// or its tail stays after a shorter file.
	flags := os.O_RDWR | os.O_CREATE
	if f.Offset == 0 {
		flags |= os.O_TRUNC
	}

	file, err := os.OpenFile(fpath, flags, f.Perm)
	if err != nil {
		return err
	}
	defer file.Close()

	n, err := file.WriteAt(f.Data, f.Offset)
	if n < len(f.Data) {
		log.Error("partial write of file %v, check disk", f.Name)
	}
	return err
}

// recvInRoot is like Recv, but writes f.Name inside root, which is opened at
// dir. It refuses names that leave root. tmp holds the base name of the
// temporary file, which is next to the final file. Uploaded modes lose the
// setuid, setgid, and sticky bits and all write bits except the owner's.
func (f *File) recvInRoot(root *os.Root, dir string, tmp *string) error {
	name := filepath.Clean(f.Name)
	parent := filepath.Dir(name)

	flag := os.O_RDWR
	if f.Offset == 0 {
		// only the first part of a file can create it and its directories
		if err := mkdirAllInRoot(root, parent); err != nil {
			return err
		}

		// An older transfer that stopped leaves a file. Remove it.
		if *tmp != "" {
			root.Remove(filepath.Join(parent, *tmp))
		}
		*tmp = fmt.Sprintf(".partial-%x", rand.Uint64())
		flag |= os.O_CREATE | os.O_EXCL
	} else if *tmp == "" {
		return errNoFirstPart
	}
	part := filepath.Join(parent, *tmp)

	file, err := root.OpenFile(part, flag, uploadMode(f.Perm))
	if err != nil {
		return err
	}

	n, err := file.WriteAt(f.Data, f.Offset)
	if n < len(f.Data) {
		log.Error("partial write of file %v, check disk", f.Name)
	}
	if cerr := file.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}

	if f.EOF {
		// os.Root has no Rename before Go 1.25. root already resolved the
		// parent of part, and name has the same parent.
		if err := os.Rename(filepath.Join(dir, part), filepath.Join(dir, name)); err != nil {
			return err
		}
		*tmp = ""
	}

	return nil
}

func mkdirAllInRoot(root *os.Root, dir string) error {
	if dir == "." {
		return nil
	}

	var cur string
	for _, elem := range strings.Split(filepath.ToSlash(dir), "/") {
		cur = filepath.Join(cur, elem)
		if err := root.Mkdir(cur, os.FileMode(0770)); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
	}

	return nil
}

func uploadMode(perm os.FileMode) os.FileMode {
	if perm&0111 != 0 {
		return perm & 0755
	}

	return perm & 0644
}

func sendFileError(ID int, name string, err error, send func(m *Message) error) error {
	return send(&Message{
		Type: MESSAGE_FILE,
		File: &File{
			ID:   ID,
			Name: name,
		},
		Error: err.Error(),
	})
}

// SendFile sends a file in chunks using the send func.
func SendFile(dir, fpath string, ID int, chunkSize int64, send func(m *Message) error) error {
	rel, err := filepath.Rel(dir, fpath)
	if err != nil {
		return err
	}

	f, err := os.Open(fpath)
	if err != nil {
		log.Error("cannot open file %v: %v", fpath, err)
		return sendFileError(ID, rel, err, send)
	}
	defer f.Close()

	return sendOpenFile(f, rel, ID, chunkSize, send)
}

// sendOpenFile sends the open file f in chunks with the name rel.
func sendOpenFile(f *os.File, rel string, ID int, chunkSize int64, send func(m *Message) error) error {
	fpath := f.Name()

	sendError := func(err error) error {
		return sendFileError(ID, rel, err, send)
	}

	// we do have the file, calculate the number of parts
	fi, err := f.Stat()
	if err != nil {
		log.Error("cannot stat file %v: %v", fpath, err)
		return sendError(err)
	}

	if fi.IsDir() {
		// can't send directory
		return sendError(errors.New("cannot send directory"))
	}

	var offset int64

	for {
		data := make([]byte, chunkSize)

		n, err := f.Read(data)
		if err != nil && err != io.EOF {
			log.Error("cannot read file %v: %v", fpath, err)
			return sendError(err)
		}

		m := &Message{
			Type: MESSAGE_FILE,
			File: &File{
				ID:     ID,
				Name:   rel,
				Perm:   fi.Mode() & os.ModePerm,
				Data:   data[:n],
				EOF:    err == io.EOF,
				Offset: offset,
			},
		}

		offset += int64(n)

		if err := send(m); err != nil {
			return err
		}

		if err == io.EOF {
			break
		}
	}

	return nil
}
