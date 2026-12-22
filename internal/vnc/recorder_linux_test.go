// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package vnc

import (
	"bytes"
	"compress/gzip"
	"io"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// fullFIFO makes a FIFO that has no free space. It returns the path, a
// descriptor that reads it, and the count of bytes in it.
func fullFIFO(t *testing.T) (string, int, int) {
	t.Helper()

	path := filepath.Join(t.TempDir(), "fb")
	if err := unix.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { unix.Close(fd) })

	// fill each page of the FIFO, and then each byte that is free
	var filled int
	for _, size := range []int{4096, 1} {
		for {
			n, err := unix.Write(fd, make([]byte, size))
			if err == unix.EAGAIN {
				break
			} else if err != nil {
				t.Fatal(err)
			}
			filled += n
		}
	}

	return path, fd, filled
}

// drainFIFO reads the FIFO until stopped gives a value and the FIFO is
// empty. It returns the bytes and the value.
func drainFIFO(t *testing.T, fd int, stopped <-chan error) ([]byte, error) {
	t.Helper()

	var stopErr error
	returned := false

	var out []byte
	buf := make([]byte, 65536)
	deadline := time.Now().Add(testTimeout)
	for {
		n, err := unix.Read(fd, buf)
		if n > 0 {
			out = append(out, buf[:n]...)
		}
		if err == nil {
			continue
		} else if err != unix.EAGAIN {
			t.Fatal(err)
		}

		if returned {
			return out, stopErr
		}
		select {
		case stopErr = <-stopped:
			returned = true
		case <-time.After(time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatal("timeout waiting for the stop")
		}
	}
}

// StopFB returns after the reader goroutine writes the end of the gzip stream
// and closes the file. The file is a FIFO that the test fills, so the writes
// of the reader wait until the test reads the FIFO.
func TestFBRecordStopWaitsForReader(t *testing.T) {
	_, addr := newFBServer(t, 0)
	path, fd, filled := fullFIFO(t)

	rec := NewRecorder()
	if err := rec.RecordFB("vm", addr, path); err != nil {
		t.Fatal(err)
	}

	stopped := make(chan error, 1)
	go func() { stopped <- rec.StopFB("vm") }()

	select {
	case err := <-stopped:
		t.Fatalf("StopFB returned %v before the reader closed the file", err)
	case <-time.After(200 * time.Millisecond):
	}

	out, err := drainFIFO(t, fd, stopped)
	if err != nil {
		t.Errorf("StopFB: %v", err)
	}
	if len(out) < filled {
		t.Fatalf("read %d bytes from the FIFO, want more than the %d filled", len(out), filled)
	}

	zr, err := gzip.NewReader(bytes.NewReader(out[filled:]))
	if err != nil {
		t.Fatalf("fb file is not gzip: %v", err)
	}
	if _, err := io.ReadAll(zr); err != nil {
		t.Errorf("read fb file to EOF: %v", err)
	}
}

// A stop held the lock of the Recorder while the reader wrote its last bytes,
// so a slow file stopped the VNC clients of all VMs.
func TestFBRecordStopDoesNotBlockRoute(t *testing.T) {
	for name, stop := range map[string]func(*Recorder) error{
		"StopFB": func(rec *Recorder) error { return rec.StopFB("vm") },
		"StopVM": func(rec *Recorder) error { return rec.StopVM("vm") },
		"Clear":  func(rec *Recorder) error { rec.Clear(); return nil },
	} {
		t.Run(name, func(t *testing.T) {
			s, addr := newFBServer(t, 0)
			path, fd, _ := fullFIFO(t)

			rec, _ := newTestKBRecorder(t, "vm-2")
			t.Cleanup(rec.Clear)
			if err := rec.RecordFB("vm", addr, path); err != nil {
				t.Fatal(err)
			}

			stopped := make(chan error, 1)
			go func() { stopped <- stop(rec) }()
			t.Cleanup(func() {
				if _, err := drainFIFO(t, fd, stopped); err != nil {
					t.Errorf("%v: %v", name, err)
				}
			})

			// the stop closed the connection, and it waits for the reader
			recv(t, s.ended, "server end")

			within(t, "Route", func() error { rec.Route("vm-2", &KeyEvent{DownFlag: 1, Key: 'a'}); return nil })
			if len(stopped) != 0 {
				t.Errorf("%v returned before the reader closed the file", name)
			}
		})
	}
}
