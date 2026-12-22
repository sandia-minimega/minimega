// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package vnc

import (
	"bytes"
	"compress/gzip"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
)

// newFIFO makes an empty FIFO. It returns the path and a descriptor that reads
// and writes it.
func newFIFO(t *testing.T) (string, int) {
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

	return path, fd
}

// fillFIFO writes to the FIFO until it has no free space. It returns the count
// of bytes that it wrote.
func fillFIFO(t *testing.T, fd int) int {
	t.Helper()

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

	return filled
}

// fullFIFO makes a FIFO that has no free space. It returns the path, a
// descriptor that reads it, and the count of bytes in it.
func fullFIFO(t *testing.T) (string, int, int) {
	t.Helper()

	path, fd := newFIFO(t)
	return path, fd, fillFIFO(t, fd)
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

// fbStops has each call that stops the fb recording of vm.
var fbStops = map[string]func(*Recorder) error{
	"StopFB": func(rec *Recorder) error { return rec.StopFB("vm") },
	"StopVM": func(rec *Recorder) error { return rec.StopVM("vm") },
	"Clear":  func(rec *Recorder) error { rec.Clear(); return nil },
}

// A stop held the lock of the Recorder while the reader wrote its last bytes,
// so a slow file stopped the VNC clients of all VMs.
func TestFBRecordStopDoesNotBlockRoute(t *testing.T) {
	for name, stop := range fbStops {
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

// While a stop waits for the reader, no recording can truncate the file, and
// another stop also waits, so that minimega does not exit before the file is
// complete.
func TestFBRecordStopKeepsFile(t *testing.T) {
	for name, stop := range fbStops {
		t.Run(name, func(t *testing.T) {
			s, addr := newFBServer(t, 0)
			s2, addr2 := newFBServer(t, 0)
			path, fd, _ := fullFIFO(t)
			path2 := filepath.Join(t.TempDir(), "fb2")
			link := filepath.Join(t.TempDir(), "link")
			if err := os.Symlink(path, link); err != nil {
				t.Fatal(err)
			}

			rec := NewRecorder()
			t.Cleanup(rec.Clear)
			if err := rec.RecordFB("vm", addr, path); err != nil {
				t.Fatal(err)
			}
			rec.mu.RLock()
			old := rec.fb["vm"]
			rec.mu.RUnlock()

			// only a recording that stops keeps its file
			if err := rec.RecordKB("vm-3", addr2, path); err != nil {
				t.Errorf("recording to the file of a recording that runs: %v", err)
			} else if err := rec.StopKB("vm-3"); err != nil {
				t.Error(err)
			}

			stopped := make(chan error, 1)
			go func() { stopped <- stop(rec) }()
			drain := sync.OnceFunc(func() {
				if _, err := drainFIFO(t, fd, stopped); err != nil {
					t.Errorf("%v: %v", name, err)
				}
			})
			t.Cleanup(drain)

			// the stop closed the connection, and it waits for the reader
			recv(t, s.ended, "server end")

			for _, tt := range []struct {
				name, id, path, want string
				record               func(id, rhost, filename string) error
			}{
				{"fb recording of the same VM", "vm", path, "already running", rec.RecordFB},
				{"fb recording of another VM", "vm-2", path, "still writes to", rec.RecordFB},
				{"kb recording of another VM", "vm-2", path, "still writes to", rec.RecordKB},
				{"kb recording through a link", "vm-2", link, "still writes to", rec.RecordKB},
			} {
				err := within(t, tt.name, func() error { return tt.record(tt.id, addr2, tt.path) })
				if err == nil || !strings.Contains(err.Error(), tt.want) {
					t.Errorf("%v to the same file = %v, want an error with %q", tt.name, err, tt.want)
				}
			}
			polltest.Until(t, "the refused recordings have no open connection", func() bool { return s2.active.Load() == 0 })

			if err := within(t, "RecordFB", func() error { return rec.RecordFB("vm-2", addr2, path2) }); err != nil {
				t.Errorf("recording to another file: %v", err)
			}

			returned := make(chan string, len(fbStops))
			for name, stop := range fbStops {
				go func() {
					_ = stop(rec)
					returned <- name
				}()
			}
			select {
			case second := <-returned:
				t.Fatalf("a second stop with %v returned before the reader closed the file", second)
			case <-time.After(200 * time.Millisecond):
			}

			drain()
			for range fbStops {
				recv(t, returned, "second stop")
			}

			if info := rec.Info(); len(info) != 0 {
				t.Errorf("recordings after the stops: %q", info)
			}
			if err := rec.RecordFB("vm", addr2, path2); err != nil {
				t.Errorf("recording after the stops: %v", err)
			}

			// a stop that waited for the old recording can end after the new one starts
			_ = rec.finishFB("vm", old)
			if info := rec.Info(); len(info) != 1 {
				t.Errorf("recordings after a late end of the old stop: %q, want the new one", info)
			}
		})
	}
}

// After the server closes the connection, the recording stays in the list until
// its file is closed. Until then, a stop waits, no recording can truncate the
// file, and other VMs do not wait.
func TestFBRecordServerCloseSlowFile(t *testing.T) {
	for name, stop := range fbStops {
		t.Run(name, func(t *testing.T) {
			s, addr := newFBServer(t, 0)
			_, addr2 := newFBServer(t, 0)
			path, fd := newFIFO(t)
			logs := captureLog(t)

			rec, _ := newTestKBRecorder(t, "vm-2")
			if err := rec.RecordFB("vm", addr, path); err != nil {
				t.Fatal(err)
			}

			// the gzip writer writes its header with the first frame, and keeps the
			// small frames in its buffer until the end
			polltest.Until(t, "gzip header", func() bool {
				n, err := unix.Read(fd, make([]byte, 64))
				return err == nil && n > 0
			})
			fillFIFO(t, fd)
			s.closeConns()

			polltest.Until(t, "end of the recording", func() bool {
				rec.mu.RLock()
				defer rec.mu.RUnlock()
				return rec.fb["vm"].stopping
			})

			within(t, "Route", func() error { rec.Route("vm-2", &KeyEvent{DownFlag: 1, Key: 'a'}); return nil })
			for id, want := range map[string]string{"vm": "already running", "vm-3": "still writes to"} {
				err := within(t, "RecordFB", func() error { return rec.RecordFB(id, addr2, path) })
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Errorf("recording of %v to the same file = %v, want an error with %q", id, err, want)
				}
			}

			stopped := make(chan error, 1)
			go func() { stopped <- stop(rec) }()
			drain := sync.OnceFunc(func() {
				if _, err := drainFIFO(t, fd, stopped); err != nil {
					t.Errorf("%v: %v", name, err)
				}
			})
			t.Cleanup(drain)

			select {
			case err := <-stopped:
				t.Fatalf("%v returned %v before the reader closed the file", name, err)
			case <-time.After(200 * time.Millisecond):
			}
			if l := logs.lines("fb recording of vm to"); len(l) != 0 {
				t.Errorf("log lines before the file is closed: %q", l)
			}

			drain()

			if err := rec.StopFB("vm"); err == nil || !strings.Contains(err.Error(), "not found") {
				t.Errorf("StopFB after the end = %v, want a not found error", err)
			}
			if l := logs.lines("fb recording of vm to"); len(l) != 1 {
				t.Errorf("got %d log lines for the end, want 1: %q", len(l), l)
			}
			rec.Clear()
		})
	}
}

// A stop returns the write error of a recording, and Clear logs it. Each write
// error of a kb recording is also logged when it occurs.
func TestRecordDiskFull(t *testing.T) {
	// the frames are larger than the buffers of the gzip writer
	noise := fbUpdate(imageRect(noiseImage(200, 200, 1)))

	for _, stop := range []string{"StopFB", "StopVM"} {
		t.Run("fb large frames, "+stop, func(t *testing.T) {
			large := &fakeRFB{width: 200, height: 200, pf: clientFormat}
			large.handle = func(c net.Conn, m ClientMessage) error {
				if _, ok := m.(*FramebufferUpdateRequest); ok {
					_, err := c.Write(noise)
					return err
				}
				return nil
			}

			rec := NewRecorder()
			t.Cleanup(rec.Clear)
			if err := rec.RecordFB("vm", large.listen(t), "/dev/full"); err != nil {
				t.Fatal(err)
			}

			rec.mu.RLock()
			fb := rec.fb["vm"]
			rec.mu.RUnlock()
			recv(t, fb.fileDone, "file close")
			if info := rec.Info(); len(info) != 1 {
				t.Errorf("recordings after the write error: %q, want one until the stop", info)
			}
			polltest.Until(t, "the end of the update requests", func() bool {
				n := len(large.msgs)
				time.Sleep(3 * fbRequestInterval)
				return len(large.msgs) == n
			})

			checkDiskFull(t, rec, stop)
		})
	}

	t.Run("fb server close", func(t *testing.T) {
		logs := captureLog(t)
		_, addr := newFBServer(t, 1)
		rec := NewRecorder()
		t.Cleanup(rec.Clear)
		if err := rec.RecordFB("vm", addr, "/dev/full"); err != nil {
			t.Fatal(err)
		}

		polltest.Until(t, "no recording", func() bool { return len(rec.Info()) == 0 })
		// the write and the end of the gzip stream each give an error
		l := logs.lines("fb recording of vm to /dev/full ended", "closed the connection: EOF", "no space left")
		if len(l) != 1 || strings.Count(l[0], "no space left") != 2 {
			t.Errorf("log lines %q, want one with the cause and the two write errors", logs.lines("fb recording"))
		}
	})

	t.Run("Clear", func(t *testing.T) {
		logs := captureLog(t)
		_, addr := newFBServer(t, 0)
		rec := NewRecorder()
		if err := rec.RecordFB("vm", addr, "/dev/full"); err != nil {
			t.Fatal(err)
		}

		within(t, "Clear", func() error { rec.Clear(); return nil })
		if l := logs.lines("ERROR", "no space left"); len(l) != 1 {
			t.Errorf("got %d error lines, want 1: %q", len(l), logs.lines("ERROR"))
		}
	})

	for name, stop := range map[string]func(*Recorder) error{
		"kb StopKB": func(rec *Recorder) error { return rec.StopKB("vm") },
		"kb StopVM": func(rec *Recorder) error { return rec.StopVM("vm") },
		"kb Clear":  func(rec *Recorder) error { rec.Clear(); return nil },
	} {
		t.Run(name, func(t *testing.T) {
			logs := captureLog(t)
			f := &fakeRFB{width: 4, height: 4, pf: clientFormat}
			rec := NewRecorder()
			t.Cleanup(rec.Clear)
			if err := rec.RecordKB("vm", f.listen(t), "/dev/full"); err != nil {
				t.Fatal(err)
			}

			rec.Route("vm", &KeyEvent{DownFlag: 1, Key: 'a'})

			// a write to a read-only file gives a different error
			readOnly, err := os.Open("/dev/full")
			if err != nil {
				t.Fatal(err)
			}
			kb := rec.kb["vm"]
			kb.file.Close()
			kb.file = readOnly
			rec.Route("vm", &KeyEvent{DownFlag: 1, Key: 'a'})

			l := logs.lines("ERROR", "unable to write kb recording /dev/full")
			if len(l) != 2 || !strings.Contains(l[0], "no space left") || !strings.Contains(l[1], "bad file descriptor") {
				t.Errorf("error lines %q, want one for each write", logs.lines("ERROR"))
			}

			// the stop gives only the first write error
			const want = "write /dev/full: no space left on device"
			err = within(t, name, func() error { return stop(rec) })
			if name == "kb Clear" {
				if l := logs.lines("ERROR"); len(l) != 3 || !strings.HasSuffix(l[2], want) || strings.Contains(l[2], "unable to write") {
					t.Errorf("error lines after Clear = %q, want a third one with %q", l, want)
				}
			} else if err == nil || err.Error() != want {
				t.Errorf("%v = %v, want %q", name, err, want)
			}
			if info := rec.Info(); len(info) != 0 {
				t.Errorf("recordings after the stop: %q", info)
			}
			polltest.Until(t, "no open connection", func() bool { return f.active.Load() == 0 })
		})
	}
}

// checkDiskFull stops the fb recording of vm with the named call of fbStops,
// and checks that the stop gives the write error and removes the recording.
func checkDiskFull(t *testing.T, rec *Recorder, stop string) {
	t.Helper()

	err := within(t, stop, func() error { return fbStops[stop](rec) })
	if err == nil || !strings.Contains(err.Error(), "no space left") {
		t.Errorf("%v = %v, want a no space left error", stop, err)
	}
	if info := rec.Info(); len(info) != 0 {
		t.Errorf("recordings after %v: %q", stop, info)
	}
}
