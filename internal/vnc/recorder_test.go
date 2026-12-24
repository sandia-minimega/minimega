// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package vnc

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
)

// kbLines returns the lines of a kb file without their delays.
func kbLines(t *testing.T, path string) []string {
	t.Helper()

	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	var res []string
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if line == "" {
			continue
		}
		delay, ev, ok := strings.Cut(line, ":")
		if _, err := strconv.ParseInt(delay, 10, 64); !ok || err != nil {
			t.Fatalf("malformed kb line %q", line)
		}
		res = append(res, ev)
	}

	return res
}

// KeyEvent and 255/0 give the same line, and keysym 0 is skipped.
func TestKBRecordKeys(t *testing.T) {
	rec, path := newTestKBRecorder(t, "vm")
	logs := captureLog(t)

	for _, m := range []ClientMessage{
		&KeyEvent{DownFlag: 1, Key: 'a'},
		&QEMUExtendedKeyEvent{DownFlag: 1, Keysym: 'a', Keycode: 0x1e},
		&KeyEvent{DownFlag: 1, Key: 0},
		&QEMUExtendedKeyEvent{DownFlag: 1, Keysym: 0, Keycode: 0x56},
		&QEMUExtendedKeyEvent{DownFlag: 0, Keysym: 'a', Keycode: 0x1e},
		&KeyEvent{DownFlag: 0, Key: 'a'},
		&SetDesktopSize{Width: 800, Height: 600},
		&ExtendedClientCutText{Data: []byte{0, 0, 0, 1}},
		&ClientFence{},
		&QEMUAudioMessage{Operation: QEMUAudioEnable},
	} {
		rec.Route("vm", m)
	}
	if err := rec.StopKB("vm"); err != nil {
		t.Fatal(err)
	}

	want := []string{"KeyEvent,true,a", "KeyEvent,true,a", "KeyEvent,false,a", "KeyEvent,false,a"}
	if got := kbLines(t, path); !reflect.DeepEqual(got, want) {
		t.Errorf("kb lines = %q, want %q", got, want)
	}
	if n := len(logs.lines("keysym 0")); n != 2 {
		t.Errorf("got %d keysym 0 log lines, want 2", n)
	}
	if lines := logs.lines("unexpected"); len(lines) != 0 {
		t.Errorf("unexpected message logs: %q", lines)
	}
}

// The 9-bit mask is written and parsed with bit size 16, including the
// Back and Forward bits.
func TestKBRecordPointerMask(t *testing.T) {
	rec, path := newTestKBRecorder(t, "vm")

	rec.Route("vm", &PointerEvent{ButtonMask: 0x05, XPosition: 1, YPosition: 2})
	rec.Route("vm", &ExtendedPointerEvent{ButtonMask: 0x81, XPosition: 3, YPosition: 4, HighButtons: 0x01})
	rec.Route("vm", &ExtendedPointerEvent{ButtonMask: 0x80, XPosition: 5, YPosition: 6, HighButtons: 0x02})
	rec.Route("vm", &ExtendedPointerEvent{ButtonMask: 0xff, XPosition: 7, YPosition: 8, HighButtons: 0x03})
	if err := rec.StopKB("vm"); err != nil {
		t.Fatal(err)
	}

	want := []string{
		"PointerEvent,5,1,2",
		"PointerEvent,129,3,4",
		"PointerEvent,256,5,6",
		"PointerEvent,511,7,8",
	}
	got := kbLines(t, path)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("kb lines = %q, want %q", got, want)
	}

	for _, line := range got {
		e, err := parseEvent(line)
		if err != nil {
			t.Errorf("parse %q: %v", line, err)
			continue
		}
		if s := e.(fmt.Stringer).String(); s != line {
			t.Errorf("parse %q gives %q", line, s)
		}
	}
}

// Concurrent Route calls to one recording.
func TestKBRecordConcurrentRoute(t *testing.T) {
	rec, path := newTestKBRecorder(t, "vm")

	const workers, events = 8, 100

	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < events; j++ {
				rec.Route("vm", &KeyEvent{DownFlag: 1, Key: 'a'})
			}
		}()
	}
	wg.Wait()

	if err := rec.StopKB("vm"); err != nil {
		t.Fatal(err)
	}

	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
	if len(lines) != workers*events {
		t.Fatalf("got %d lines, want %d", len(lines), workers*events)
	}
	re := regexp.MustCompile(`^[0-9]+:KeyEvent,true,a$`)
	for _, line := range lines {
		if !re.MatchString(line) {
			t.Fatalf("malformed line %q", line)
		}
	}
}

// Stop with a Close error still deletes the entry.
func TestRecorderStopCloseError(t *testing.T) {
	rec, _ := newTestKBRecorder(t, "vm")
	rec.kb["vm"].file.Close()

	if err := rec.StopKB("vm"); err == nil {
		t.Error("StopKB with a closed file gave no error")
	}
	if _, ok := rec.kb["vm"]; ok {
		t.Error("StopKB with a Close error did not delete the recording")
	}
	if err := rec.StopKB("vm"); err == nil {
		t.Error("second StopKB gave no error")
	}

	rec, _ = newTestKBRecorder(t, "vm")
	rec.kb["vm"].file.Close()
	if err := rec.StopVM("vm"); err == nil {
		t.Error("StopVM with a closed file gave no error")
	}

	logs := captureLog(t)
	rec, path := newTestKBRecorder(t, "vm")
	rec.kb["vm"].file.Close()
	rec.Clear()
	if l := logs.lines("ERROR", "close "+path); len(l) != 1 {
		t.Errorf("Clear with a closed file logged %d errors, want 1: %q", len(l), logs.lines("ERROR"))
	}
}

// The recordings of a VM stop on kill and flush (StopVM), and a VM that
// is launched again with the same name records into a new file.
func TestRecorderStopVM(t *testing.T) {
	f := &fakeRFB{width: 4, height: 4, pf: clientFormat}
	addr := f.listen(t)
	dir := t.TempDir()
	oldKB, oldFB, newKB := filepath.Join(dir, "old.kb"), filepath.Join(dir, "old.fb"), filepath.Join(dir, "new.kb")

	rec := NewRecorder()
	if err := rec.RecordKB("vm", addr, oldKB); err != nil {
		t.Fatal(err)
	}
	if err := rec.RecordFB("vm", addr, oldFB); err != nil {
		t.Fatal(err)
	}
	rec.Route("vm", &KeyEvent{DownFlag: 1, Key: 'a'})

	if err := rec.StopVM("vm"); err != nil {
		t.Fatalf("StopVM: %v", err)
	}
	if info := rec.Info(); len(info) != 0 {
		t.Fatalf("recordings after StopVM: %q", info)
	}
	if err := rec.StopVM("vm"); err != nil {
		t.Errorf("StopVM with no recordings: %v", err)
	}

	if err := rec.RecordKB("vm", addr, newKB); err != nil {
		t.Fatalf("record the relaunched VM: %v", err)
	}
	rec.Route("vm", &KeyEvent{DownFlag: 0, Key: 'a'})
	if err := rec.StopKB("vm"); err != nil {
		t.Fatal(err)
	}

	if got, want := kbLines(t, oldKB), []string{"KeyEvent,true,a"}; !reflect.DeepEqual(got, want) {
		t.Errorf("old kb lines = %q, want %q", got, want)
	}
	if got, want := kbLines(t, newKB), []string{"KeyEvent,false,a"}; !reflect.DeepEqual(got, want) {
		t.Errorf("new kb lines = %q, want %q", got, want)
	}
	readFBFile(t, oldFB)
}

// Clear (clear vnc) stops the recordings of all VMs. It closes each
// connection, and it completes each file.
func TestRecorderClear(t *testing.T) {
	f := &fakeRFB{width: 4, height: 4, pf: clientFormat}
	addr := f.listen(t)
	dir := t.TempDir()

	rec := NewRecorder()
	for _, vm := range []string{"vm-1", "vm-2"} {
		if err := rec.RecordKB(vm, addr, filepath.Join(dir, vm+".kb")); err != nil {
			t.Fatal(err)
		}
		if err := rec.RecordFB(vm, addr, filepath.Join(dir, vm+".fb")); err != nil {
			t.Fatal(err)
		}
		rec.Route(vm, &KeyEvent{DownFlag: 1, Key: 'a'})
	}
	if info := rec.Info(); len(info) != 4 {
		t.Fatalf("recordings before Clear: %q, want 4", info)
	}

	within(t, "Clear", func() error { rec.Clear(); return nil })

	if info := rec.Info(); len(info) != 0 {
		t.Fatalf("recordings after Clear: %q", info)
	}
	polltest.Until(t, "no open connection", func() bool { return f.active.Load() == 0 })

	for _, vm := range []string{"vm-1", "vm-2"} {
		if got, want := kbLines(t, filepath.Join(dir, vm+".kb")), []string{"KeyEvent,true,a"}; !reflect.DeepEqual(got, want) {
			t.Errorf("%v kb lines = %q, want %q", vm, got, want)
		}
		readFBFile(t, filepath.Join(dir, vm+".fb"))
	}

	if err := rec.RecordKB("vm-1", addr, filepath.Join(dir, "new.kb")); err != nil {
		t.Errorf("record after Clear: %v", err)
	}
	if err := rec.StopKB("vm-1"); err != nil {
		t.Error(err)
	}
}

// readFBFile reads an fb recording to EOF and returns the recorded server
// bytes.
func readFBFile(t *testing.T, path string) []byte {
	t.Helper()

	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	zr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatalf("fb file is not gzip: %v", err)
	}
	b, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("read fb file to EOF: %v", err)
	}

	var data []byte
	r := bufio.NewReader(bytes.NewReader(b))
	for {
		hdr, err := r.ReadString('\n')
		if err == io.EOF && hdr == "" {
			return data
		} else if err != nil {
			t.Fatalf("read chunk header: %v", err)
		}

		var offset, n int64
		if _, err := fmt.Sscanf(hdr, "%d %d\r\n", &offset, &n); err != nil || offset < 0 || n <= 0 {
			t.Fatalf("malformed chunk header %q: %v", hdr, err)
		}

		chunk := make([]byte, n+2)
		if _, err := io.ReadFull(r, chunk); err != nil {
			t.Fatalf("read chunk: %v", err)
		}
		if !bytes.HasSuffix(chunk, []byte("\r\n")) {
			t.Fatalf("chunk has no trailer")
		}
		data = append(data, chunk[:n]...)
	}
}

// fbServer is a fake server that answers each FramebufferUpdateRequest with
// one update. It closes the connection after limit updates, if limit > 0.
type fbServer struct {
	*fakeRFB

	limit int

	mu   sync.Mutex
	sent []byte
	reqs []FramebufferUpdateRequest
}

func newFBServer(t *testing.T, limit int) (*fbServer, string) {
	s := &fbServer{fakeRFB: &fakeRFB{width: 640, height: 480, pf: clientFormat}, limit: limit}
	s.handle = func(c net.Conn, m ClientMessage) error {
		req, ok := m.(*FramebufferUpdateRequest)
		if !ok {
			return nil
		}

		s.mu.Lock()
		defer s.mu.Unlock()

		s.reqs = append(s.reqs, *req)
		n := len(s.reqs)
		b := fbUpdate(rawRect(0, 0, 4, 3, uint32(n)))
		if _, err := c.Write(b); err != nil {
			return err
		}
		s.sent = append(s.sent, b...)

		if s.limit > 0 && n >= s.limit {
			return io.EOF
		}
		return nil
	}

	return s, s.listen(t)
}

func (s *fbServer) state() ([]byte, []FramebufferUpdateRequest) {
	s.mu.Lock()
	defer s.mu.Unlock()

	return append([]byte(nil), s.sent...), append([]FramebufferUpdateRequest(nil), s.reqs...)
}

// stopFB calls StopFB and fails the test if it does not return at once.
func stopFB(t *testing.T, rec *Recorder, id string) {
	t.Helper()

	done := make(chan error, 1)
	start := time.Now()
	go func() { done <- rec.StopFB(id) }()

	if err := recv(t, done, "StopFB"); err != nil {
		t.Errorf("StopFB: %v", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("StopFB took %v", d)
	}
}

// When the server closes the connection, an fb recording ends without a stop.
// Its file holds every frame and is a complete gzip stream.
func TestFBRecordServerClose(t *testing.T) {
	const frames = 5

	s, addr := newFBServer(t, frames)
	path := filepath.Join(t.TempDir(), "fb")
	logs := captureLog(t)

	rec := NewRecorder()
	t.Cleanup(rec.Clear)
	if err := rec.RecordFB("vm", addr, path); err != nil {
		t.Fatal(err)
	}
	rec.mu.RLock()
	fb := rec.fb["vm"]
	rec.mu.RUnlock()

	recv(t, s.ended, "server end")
	polltest.Until(t, "no recording", func() bool { return len(rec.Info()) == 0 })

	if err := fb.Conn.SetDeadline(time.Time{}); !errors.Is(err, net.ErrClosed) {
		t.Errorf("use of the connection = %v, want %v", err, net.ErrClosed)
	}
	if _, err := fb.file.Stat(); !errors.Is(err, os.ErrClosed) {
		t.Errorf("use of the file = %v, want %v", err, os.ErrClosed)
	}
	if l := logs.lines(" WARN ", "fb recording of vm to "+path+" ended", "the VNC server closed the connection"); len(l) != 1 {
		t.Errorf("got %d warnings for the end, want 1: %q", len(l), logs.lines("fb recording"))
	}
	if err := rec.StopFB("vm"); err == nil || err.Error() != "fb recording vm not found" {
		t.Errorf("StopFB after the end = %v, want a not found error", err)
	}
	if err := rec.StopVM("vm"); err != nil {
		t.Errorf("StopVM after the end: %v", err)
	}

	sent, reqs := s.state()
	if got := readFBFile(t, path); !bytes.Equal(got, sent) {
		t.Errorf("recorded %d bytes, server sent %d bytes", len(got), len(sent))
	}
	if len(reqs) != frames {
		t.Fatalf("server got %d requests, want %d", len(reqs), frames)
	}
	for i, req := range reqs {
		if req.X != 0 || req.Y != 0 || req.Width != 0xffff || req.Height != 0xffff {
			t.Errorf("request %d = %+v, want 0,0,65535,65535", i, req)
		}
	}

	_, addr = newFBServer(t, 0)
	if err := rec.RecordFB("vm", addr, path); err != nil {
		t.Errorf("recording after the end: %v", err)
	}
}

// Vnc stop fb ends at once while the server sends frames, and the file
// is complete. The log does not say that the server closed the connection.
func TestFBRecordStop(t *testing.T) {
	s, addr := newFBServer(t, 0)
	path := filepath.Join(t.TempDir(), "fb")
	logs := captureLog(t)

	rec := NewRecorder()
	if err := rec.RecordFB("vm", addr, path); err != nil {
		t.Fatal(err)
	}

	polltest.Until(t, "3 requests", func() bool {
		_, reqs := s.state()
		return len(reqs) >= 3
	})

	stopFB(t, rec, "vm")
	recv(t, s.ended, "server end")

	sent, _ := s.state()
	got := readFBFile(t, path)
	if len(got) == 0 || !bytes.HasPrefix(sent, got) {
		t.Errorf("recorded %d bytes that are not a prefix of the %d bytes sent", len(got), len(sent))
	}
	if info := rec.Info(); len(info) != 0 {
		t.Errorf("recordings after StopFB: %q", info)
	}
	if l := logs.lines("the VNC server closed the connection"); len(l) != 0 {
		t.Errorf("log lines for a server close after StopFB: %q", l)
	}
}

// A Recorder held its lock while it dialed, so a slow dial stopped the VNC
// clients of all VMs. A stop during the dial cancels the recording, and the
// end of that dial does not change a recording that dials after the stop.
func TestRecordSlowDial(t *testing.T) {
	stops := map[string]func(rec *Recorder, kind string) error{
		"StopVM": func(rec *Recorder, _ string) error { return rec.StopVM("vm-1") },
		"Clear":  func(rec *Recorder, _ string) error { rec.Clear(); return nil },
		"Stop": func(rec *Recorder, kind string) error {
			if kind == "kb" {
				return rec.StopKB("vm-1")
			}
			return rec.StopFB("vm-1")
		},
	}

	for _, kind := range []string{"kb", "fb"} {
		for name, stop := range stops {
			t.Run(kind+" "+name, func(t *testing.T) {
				f := &fakeRFB{width: 4, height: 4, pf: clientFormat}
				addr, accepted, open := gatedRFB(t, f, 1)
				path := filepath.Join(t.TempDir(), "recording")

				rec, _ := newTestKBRecorder(t, "vm-2")
				t.Cleanup(rec.Clear)
				record := rec.RecordKB
				if kind == "fb" {
					record = rec.RecordFB
				}

				res := make(chan error, 1)
				go func() { res <- record("vm-1", addr, path) }()
				recv(t, accepted, "dial")

				within(t, "Route", func() error { rec.Route("vm-2", &KeyEvent{DownFlag: 1, Key: 'a'}); return nil })
				within(t, "Info", func() error { rec.Info(); return nil })
				err := within(t, "second recording", func() error { return record("vm-1", addr, path) })
				if err == nil || !strings.Contains(err.Error(), "already running") {
					t.Errorf("second recording during the dial = %v, want an already running error", err)
				}

				if err := within(t, name, func() error { return stop(rec, kind) }); err != nil {
					t.Errorf("%v during the dial: %v", name, err)
				}

				f2 := &fakeRFB{width: 4, height: 4, pf: clientFormat}
				addr2, accepted2, open2 := gatedRFB(t, f2, 1)
				path2 := filepath.Join(t.TempDir(), "recording2")
				res2 := make(chan error, 1)
				go func() { res2 <- record("vm-1", addr2, path2) }()
				recv(t, accepted2, "dial after the stop")

				open()

				err = recv(t, res, "recording")
				if err == nil || !strings.Contains(err.Error(), "stopped before it started") {
					t.Errorf("recording stopped during the dial = %v, want a stopped before it started error", err)
				}
				if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("file of the stopped recording: %v, want no file", err)
				}

				err = within(t, "third recording", func() error { return record("vm-1", addr2, path2) })
				if err == nil || !strings.Contains(err.Error(), "already running") {
					t.Errorf("third recording during the second dial = %v, want an already running error", err)
				}

				open2()

				if err := recv(t, res2, "recording after the stop"); err != nil {
					t.Errorf("recording after the stop: %v", err)
				}
				if err := within(t, name, func() error { return stop(rec, kind) }); err != nil {
					t.Errorf("%v of the recording after the stop: %v", name, err)
				}
				polltest.Until(t, "no open connection", func() bool { return f.active.Load() == 0 })
			})
		}
	}
}

// A recording that does not start leaves no connection and no entry, so a
// good recording of the same VM starts after it.
func TestRecordErrors(t *testing.T) {
	for _, kind := range []string{"kb", "fb"} {
		for _, tt := range []struct {
			name, want string
			fail       func(record func(id, rhost, filename string) error, stop func(string) error, addr, path string) error
		}{
			{"dial", "connection refused", func(record func(id, rhost, filename string) error, _ func(string) error, _, path string) error {
				return record("vm", closedAddr(t), path)
			}},
			{"missing folder", "no such file", func(record func(id, rhost, filename string) error, _ func(string) error, addr, path string) error {
				return record("vm", addr, filepath.Join(path, "missing"))
			}},
			{"no recording", kind + " recording vm not found", func(_ func(id, rhost, filename string) error, stop func(string) error, _, _ string) error {
				return stop("vm")
			}},
		} {
			t.Run(kind+" "+tt.name, func(t *testing.T) {
				f := &fakeRFB{width: 4, height: 4, pf: clientFormat}
				addr := f.listen(t)
				path := filepath.Join(t.TempDir(), "recording")

				rec := NewRecorder()
				t.Cleanup(rec.Clear)
				record, stop := rec.RecordKB, rec.StopKB
				if kind == "fb" {
					record, stop = rec.RecordFB, rec.StopFB
				}

				err := within(t, tt.name, func() error { return tt.fail(record, stop, addr, path) })
				if err == nil || !strings.Contains(err.Error(), tt.want) {
					t.Errorf("error = %v, want one with %q", err, tt.want)
				}
				if info := rec.Info(); len(info) != 0 {
					t.Errorf("recordings = %q, want none", info)
				}
				polltest.Until(t, "no open connection", func() bool { return f.active.Load() == 0 })

				if err := record("vm", addr, path); err != nil {
					t.Fatalf("good recording: %v", err)
				}
				conns := f.connCount()
				if err := record("vm", addr, path); err == nil || !strings.Contains(err.Error(), "already running") {
					t.Errorf("second recording = %v, want an already running error", err)
				}
				if n := f.connCount(); n != conns {
					t.Error("the second recording made a connection")
				}
				if info := rec.Info(); len(info) != 1 || info[0][0] != "vm" || info[0][1] != "record "+kind || info[0][3] != path {
					t.Errorf("recordings = %q, want the good recording", info)
				}
				if err := stop("vm"); err != nil {
					t.Errorf("stop: %v", err)
				}
			})
		}
	}
}

// Bug: two recordings could write one file, also from two namespaces, and each
// one has a Recorder.
func TestRecordOneFile(t *testing.T) {
	f := &fakeRFB{width: 4, height: 4, pf: clientFormat}
	addr := f.listen(t)
	dir := t.TempDir()
	path, link := filepath.Join(dir, "recording"), filepath.Join(dir, "link")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}

	rec, other := NewRecorder(), NewRecorder()
	t.Cleanup(rec.Clear)
	t.Cleanup(other.Clear)

	for _, tt := range []struct {
		kind   string
		record func(id, rhost, filename string) error
		stop   func(id string) error
	}{
		{"kb", rec.RecordKB, rec.StopKB},
		{"fb", rec.RecordFB, rec.StopFB},
	} {
		polltest.Until(t, "the server has no connection", func() bool { return f.active.Load() == 0 })
		if err := tt.record("vm", addr, path); err != nil {
			t.Fatal(err)
		}

		want := "the " + tt.kind + " recording of vm still writes to "
		for name, second := range map[string]func() error{
			"kb of another VM":        func() error { return rec.RecordKB("vm-2", addr, path) },
			"fb through a link":       func() error { return rec.RecordFB("vm-2", addr, link) },
			"kb in another namespace": func() error { return other.RecordKB("vm", addr, path) },
			"fb in another namespace": func() error { return other.RecordFB("vm", addr, path) },
		} {
			if err := second(); err == nil || !strings.HasPrefix(err.Error(), want) {
				t.Errorf("%v while a %v recording runs: %v, want the error %q", name, tt.kind, err, want)
			}
		}
		polltest.Until(t, "the refused recordings have no connection", func() bool { return f.active.Load() == 1 })

		if err := tt.stop("vm"); err != nil {
			t.Fatal(err)
		}
		if err := other.RecordKB("vm", addr, path); err != nil {
			t.Errorf("a recording after the stop: %v", err)
		} else if err := other.StopKB("vm"); err != nil {
			t.Error(err)
		}
	}

	// a device is not one file
	for _, id := range []string{"vm", "vm-2"} {
		if err := rec.RecordFB(id, addr, os.DevNull); err != nil {
			t.Errorf("recording of %v to %v: %v", id, os.DevNull, err)
		}
	}

	recordingFilesLock.Lock()
	defer recordingFilesLock.Unlock()
	for file, name := range recordingFiles {
		if file.Name() == path {
			t.Errorf("the list still has the file of the %v, which ended", name)
		}
	}
}

// A playback of a kb recording sends the key and pointer events that the
// client sent, with the 7 mask bits that a plain PointerEvent has.
func TestRecordPlayRoundTrip(t *testing.T) {
	names := slices.Sorted(maps.Keys(keysym))
	key := rapid.OneOf(
		rapid.Map(rapid.SampledFrom(names), func(s string) uint32 { return keysym[s] }),
		rapid.Uint32Min(1),
	)
	down := func(v bool) uint8 {
		if v {
			return 1
		}
		return 0
	}

	rapid.Check(t, func(rt *rapid.T) {
		rec, path := newTestKBRecorder(t, "vm")

		var want []byte
		for range rapid.IntRange(0, 30).Draw(rt, "messages") {
			x, y := rapid.Uint16().Draw(rt, "x"), rapid.Uint16().Draw(rt, "y")

			switch rapid.IntRange(0, 3).Draw(rt, "type") {
			case 0:
				m := &KeyEvent{DownFlag: rapid.Uint8().Draw(rt, "down"), Key: key.Draw(rt, "key")}
				rec.Route("vm", m)
				want = append(want, encode(t, &KeyEvent{DownFlag: down(m.DownFlag != 0), Key: m.Key})...)
			case 1:
				m := &QEMUExtendedKeyEvent{DownFlag: rapid.Uint16().Draw(rt, "down"), Keysym: key.Draw(rt, "key"), Keycode: 1}
				rec.Route("vm", m)
				want = append(want, encode(t, &KeyEvent{DownFlag: down(m.DownFlag != 0), Key: m.Keysym})...)
			case 2:
				m := &PointerEvent{ButtonMask: rapid.Uint8Max(0x7f).Draw(rt, "mask"), XPosition: x, YPosition: y}
				rec.Route("vm", m)
				want = append(want, encode(t, m)...)
			case 3:
				mask := rapid.Uint8Max(0x7f).Draw(rt, "mask")
				rec.Route("vm", &ExtendedPointerEvent{ButtonMask: 0x80 | mask, XPosition: x, YPosition: y, HighButtons: rapid.Uint8().Draw(rt, "high")})
				want = append(want, encode(t, &PointerEvent{ButtonMask: mask, XPosition: x, YPosition: y})...)
			}
		}
		if err := rec.StopKB("vm"); err != nil {
			rt.Fatal(err)
		}

		got, left, err := playKB(t, path)
		if err != nil {
			rt.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			rt.Fatalf("server got % x, want % x", got, want)
		}
		if left != 0 {
			rt.Fatalf("remaining at the end = %v, want 0", left)
		}
	})
}
