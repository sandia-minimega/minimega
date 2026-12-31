//go:build !windows

package main

import (
	"encoding/gob"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/internal/ron"
)

// Opening a FIFO waits for a writer and nothing can stop that. The agent must
// refuse the destination before it opens it.
func TestRecvFilesRefusesFIFO(t *testing.T) {
	dir, wrote := setupFiles(t)
	os.MkdirAll(dir, 0770)
	if err := syscall.Mkfifo(filepath.Join(dir, "a"), 0600); err != nil {
		t.Fatal(err)
	}

	err := recv(t, []string{"a"}, make(chan struct{}))
	if err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("unexpected error: %v", err)
	}
	select {
	case <-wrote:
		t.Fatal("recvFiles sent a request for a FIFO")
	default:
	}
}

// Bug: "cc recv" of a named pipe or of /dev/zero did not end, so no later
// command ran.
func TestRecvOfEndlessFileKeepsQueue(t *testing.T) {
	setupFiles(t)
	resetResponses(t)
	setEncoder(gob.NewEncoder(io.Discard))
	fifo := filepath.Join(t.TempDir(), "fifo")
	link := fifo + "-link"
	if err := errors.Join(syscall.Mkfifo(fifo, 0600), os.Symlink(fifo, link)); err != nil {
		t.Fatal(err)
	}

	s := newSession(nil)
	files := []string{fifo, link, "/dev/zero"}
	for i, f := range files {
		s.queue(queued{cmd: &ron.Command{ID: i, FilesRecv: []string{f}}})
	}
	s.startHandler()
	t.Cleanup(func() {
		s.close()
		polltest.Within(t, "the end of the command handler", func() { <-s.idle })
	})

	polltest.Until(t, "each command has a response", func() bool {
		client.Lock()
		defer client.Unlock()
		return len(client.Responses) == len(files)
	})
	client.Lock()
	defer client.Unlock()
	for i, r := range client.Responses {
		if want := "file " + files[i] + ": cannot send a named pipe or a character device"; r.Stderr != want || r.ExitCode != -1 {
			t.Errorf("response = %q, exit code %v, want %q", r.Stderr, r.ExitCode, want)
		}
	}
}

// A user of the guest can replace a file with a named pipe after the first look at
// it. The open must not wait for a writer.
func TestOpenFileNamedPipe(t *testing.T) {
	fifo := filepath.Join(t.TempDir(), "fifo")
	if err := syscall.Mkfifo(fifo, 0600); err != nil {
		t.Fatal(err)
	}
	polltest.Within(t, "the open of a named pipe", func() {
		if f, err := openFile(fifo); err != errEndless {
			t.Errorf("openFile = %v, %v, want %v", f, err, errEndless)
		}
	})
}

// sendFile must use openFile: here a user replaces the file all the time. The
// links are hard links: on ext4, an open of a symlink that is replaced can end
// at the parent directory.
func TestSendFileReplaced(t *testing.T) {
	setupFiles(t)
	setEncoder(gob.NewEncoder(io.Discard))
	dir := t.TempDir()
	file, fifo, link := filepath.Join(dir, "file"), filepath.Join(dir, "fifo"), filepath.Join(dir, "link")
	if err := errors.Join(os.WriteFile(file, nil, 0600), syscall.Mkfifo(fifo, 0600), os.Link(file, link)); err != nil {
		t.Fatal(err)
	}

	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			for _, target := range []string{fifo, file} {
				if err := errors.Join(os.Link(target, link+"2"), os.Rename(link+"2", link)); err != nil {
					t.Error(err)
					return
				}
			}
			select {
			case <-stop:
				return
			default:
			}
		}
	}()
	defer func() { close(stop); <-stopped }()

	s := newSession(nil)
	polltest.Within(t, "the send of a file that changes", func() {
		for range 1000 {
			if err := sendFile(1, link, s); err != nil && !strings.Contains(err.Error(), errEndless.Error()) {
				t.Errorf("sendFile = %v", err)
				return
			}
		}
	})
}
