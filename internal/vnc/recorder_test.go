// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package vnc

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"math/rand"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
)

// kbLine is one line of a kb file.
type kbLine struct {
	delay time.Duration
	event string
}

// readKB returns the lines of a kb file.
func readKB(t *testing.T, path string) []kbLine {
	t.Helper()

	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	var res []kbLine
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if line == "" {
			continue
		}
		delay, ev, ok := strings.Cut(line, ":")
		ns, err := strconv.ParseInt(delay, 10, 64)
		if !ok || err != nil {
			t.Fatalf("malformed kb line %q", line)
		}
		res = append(res, kbLine{time.Duration(ns), ev})
	}

	return res
}

// kbLines returns the lines of a kb file without their delays.
func kbLines(t *testing.T, path string) []string {
	t.Helper()

	var res []string
	for _, l := range readKB(t, path) {
		res = append(res, l.event)
	}
	return res
}

// kbEvents returns the kb lines, without delays, of the events in s. In s, +a
// is a press of a, and -a is a release. Other events stay as they are.
func kbEvents(s string) []string {
	var res []string
	for _, e := range strings.Fields(s) {
		if e[0] == '+' || e[0] == '-' {
			e = fmt.Sprintf(keyEventFmt, e[0] == '+', e[1:])
		}
		res = append(res, e)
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
		"PointerEvent,0,7,8", // StopKB releases the buttons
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
	lines, ok := strings.CutSuffix(string(b), "\n0:KeyEvent,false,a\n")
	if !ok {
		t.Error("the file does not end with the release of a")
	}
	presses := strings.Split(lines, "\n")
	if len(presses) != workers*events {
		t.Fatalf("got %d presses, want %d", len(presses), workers*events)
	}
	re := regexp.MustCompile(`^[0-9]+:KeyEvent,true,a$`)
	for _, line := range presses {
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
	if err := rec.RecordFB("vm", addr, oldFB, 0); err != nil {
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

	if got, want := kbLines(t, oldKB), kbEvents("+a -a"); !reflect.DeepEqual(got, want) {
		t.Errorf("old kb lines = %q, want %q", got, want)
	}
	if got, want := kbLines(t, newKB), []string{"KeyEvent,false,a"}; !reflect.DeepEqual(got, want) {
		t.Errorf("new kb lines = %q, want %q", got, want)
	}
	if got := readFBFile(t, oldFB); !bytes.HasSuffix(got, fbUpdate()) {
		t.Error("the fb file does not end with the stop marker")
	}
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
		if err := rec.RecordFB(vm, addr, filepath.Join(dir, vm+".fb"), 0); err != nil {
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
		if got, want := kbLines(t, filepath.Join(dir, vm+".kb")), kbEvents("+a -a"); !reflect.DeepEqual(got, want) {
			t.Errorf("%v kb lines = %q, want %q", vm, got, want)
		}
		if got := readFBFile(t, filepath.Join(dir, vm+".fb")); !bytes.HasSuffix(got, fbUpdate()) {
			t.Errorf("the %v fb file does not end with the stop marker", vm)
		}
	}

	if err := rec.RecordKB("vm-1", addr, filepath.Join(dir, "new.kb")); err != nil {
		t.Errorf("record after Clear: %v", err)
	}
	if err := rec.StopKB("vm-1"); err != nil {
		t.Error(err)
	}
}

// fbChunk is one chunk of an fb recording.
type fbChunk struct {
	offset time.Duration
	data   []byte
}

// readFBFile reads an fb recording to EOF and returns the recorded server
// bytes.
func readFBFile(t *testing.T, path string) []byte {
	t.Helper()

	var data []byte
	for _, c := range readFBChunks(t, path) {
		data = append(data, c.data...)
	}
	return data
}

// readFBChunks reads an fb recording to EOF and returns its chunks. It
// refuses a chunk with more than 4096 bytes.
func readFBChunks(t *testing.T, path string) []fbChunk {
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

	var chunks []fbChunk
	r := bufio.NewReader(bytes.NewReader(b))
	for {
		hdr, err := r.ReadString('\n')
		if err == io.EOF && hdr == "" {
			return chunks
		} else if err != nil {
			t.Fatalf("read chunk header: %v", err)
		}

		var offset, n int64
		if _, err := fmt.Sscanf(hdr, "%d %d\r\n", &offset, &n); err != nil || offset < 0 || n <= 0 || n > 4096 {
			t.Fatalf("malformed chunk header %q: %v", hdr, err)
		}

		chunk := make([]byte, n+2)
		if _, err := io.ReadFull(r, chunk); err != nil {
			t.Fatalf("read chunk: %v", err)
		}
		if !bytes.HasSuffix(chunk, []byte("\r\n")) {
			t.Fatalf("chunk has no trailer")
		}
		chunks = append(chunks, fbChunk{time.Duration(offset), chunk[:n]})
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

// waitFBReader waits until the reader of the fb recording of id ends.
func waitFBReader(t *testing.T, rec *Recorder, id string) {
	t.Helper()

	rec.mu.RLock()
	fb := rec.fb[id]
	rec.mu.RUnlock()
	recv(t, fb.readDone, "fb reader end")
}

// An fb recording of a server that sends a fixed number of frames holds
// every frame and is a complete gzip stream. Only the first request asks for
// the full screen.
func TestFBRecordAllFrames(t *testing.T) {
	const frames = 5

	s, addr := newFBServer(t, frames)
	path := filepath.Join(t.TempDir(), "fb")

	rec := NewRecorder()
	rec.stopGrace = time.Millisecond
	if err := rec.RecordFB("vm", addr, path, 0); err != nil {
		t.Fatal(err)
	}

	recv(t, s.ended, "server end")

	// the reader ends at EOF from the server, after it writes the last chunk
	waitFBReader(t, rec, "vm")

	stopFB(t, rec, "vm")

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
		if want := uint8(min(i, 1)); req.Incremental != want {
			t.Errorf("request %d has Incremental %d, want %d", i, req.Incremental, want)
		}
	}
}

// The file holds only whole updates. The recorder leaves out each other
// message, and an update that the end of the connection cuts.
func TestFBRecordWholeUpdates(t *testing.T) {
	a := fbUpdate(rawRect(0, 0, 64, 64, 1))
	b := fbUpdate(rawRect(0, 0, 64, 64, 2))

	reply := []byte{TypeBell}
	reply = append(reply, TypeServerCutText, 0, 0, 0, 0, 0, 0, 4, 'c', 'l', 'i', 'p')
	reply = append(reply, TypeSetColorMapEntries, 0, 0, 0, 0, 2)
	reply = append(reply, make([]byte, 2*6)...)
	reply = append(reply, a...)
	reply = append(reply, b[:len(b)/2]...)

	f := &fakeRFB{width: 64, height: 64, pf: clientFormat}
	f.handle = func(c net.Conn, m ClientMessage) error {
		if _, ok := m.(*FramebufferUpdateRequest); !ok {
			return nil
		}
		if _, err := c.Write(reply); err != nil {
			return err
		}
		return io.EOF
	}
	addr := f.listen(t)
	path := filepath.Join(t.TempDir(), "fb")

	rec := NewRecorder()
	rec.stopGrace = time.Millisecond
	if err := rec.RecordFB("vm", addr, path, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rec.Clear)

	recv(t, f.ended, "server end")
	waitFBReader(t, rec, "vm")
	stopFB(t, rec, "vm")

	if got := readFBFile(t, path); !bytes.Equal(got, a) {
		t.Errorf("recorded %d bytes, want the %d bytes of the whole update", len(got), len(a))
	}
}

// After a change of the screen size, the recorder asks for the full screen
// before fbKeyFrameInterval ends.
func TestFBRecordResize(t *testing.T) {
	const anyRequest = -1

	// the server sends b for the first request that matches incremental
	phases := []struct {
		incremental int
		b           []byte
	}{
		{0, fbUpdate(rawRect(0, 0, 64, 48, 1))},
		{1, fbUpdate(rawRect(8, 8, 4, 4, 2))},
		{anyRequest, fbUpdate(rect(0, 0, 80, 60, DesktopSizePseudoEncoding))},
		{0, fbUpdate(rawRect(0, 0, 80, 60, 3))},
	}

	var phase atomic.Int32
	var sent []byte // read it after the server ends
	f := &fakeRFB{width: 64, height: 48, pf: clientFormat}
	f.handle = func(c net.Conn, m ClientMessage) error {
		req, ok := m.(*FramebufferUpdateRequest)
		if !ok {
			return nil
		}

		p := phases[phase.Load()]
		if p.incremental != anyRequest && p.incremental != int(req.Incremental) {
			return nil
		}
		if _, err := c.Write(p.b); err != nil {
			return err
		}
		sent = append(sent, p.b...)
		if int(phase.Add(1)) == len(phases) {
			return io.EOF
		}
		return nil
	}
	addr := f.listen(t)
	path := filepath.Join(t.TempDir(), "fb")

	rec := NewRecorder()
	rec.stopGrace = time.Millisecond
	if err := rec.RecordFB("vm", addr, path, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rec.Clear)

	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("the server ended in phase %d", phase.Load())
		}
	})
	recv(t, f.ended, "server end")
	waitFBReader(t, rec, "vm")
	stopFB(t, rec, "vm")

	if got := readFBFile(t, path); !bytes.Equal(got, sent) {
		t.Errorf("recorded %d bytes that are not the %d bytes sent", len(got), len(sent))
	}
}

// Vnc stop fb ends at once while the server sends frames, and the file
// is complete. It ends with the stop marker.
func TestFBRecordStop(t *testing.T) {
	s, addr := newFBServer(t, 0)
	path := filepath.Join(t.TempDir(), "fb")

	rec := NewRecorder()
	if err := rec.RecordFB("vm", addr, path, 0); err != nil {
		t.Fatal(err)
	}

	polltest.Until(t, "3 requests", func() bool {
		_, reqs := s.state()
		return len(reqs) >= 3
	})

	stopFB(t, rec, "vm")
	recv(t, s.ended, "server end")

	sent, _ := s.state()
	got, ok := bytes.CutSuffix(readFBFile(t, path), fbUpdate())
	if !ok {
		t.Error("the file does not end with the stop marker")
	}
	if len(got) == 0 || !bytes.HasPrefix(sent, got) {
		t.Errorf("recorded %d bytes that are not a prefix of the %d bytes sent", len(got), len(sent))
	}
	if info := rec.Info(); len(info) != 0 {
		t.Errorf("recordings after StopFB: %q", info)
	}
}

// pipeFB returns an fb recording of "vm" that reads the server messages from
// the returned end of a pipe. It has no request goroutine.
func pipeFB(t *testing.T, grace time.Duration) (*Recorder, *fbRecorder, net.Conn, string) {
	t.Helper()

	client, server := net.Pipe()
	server.SetDeadline(time.Now().Add(testTimeout))

	path := filepath.Join(t.TempDir(), "fb")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	fb := &fbRecorder{
		recorder:  &recorder{Conn: &Conn{Conn: client, r: bufio.NewReader(client)}, file: file, start: now, last: now},
		closeConn: sync.OnceValue(client.Close),
		stopGrace: grace,
		stopping:  make(chan struct{}),
		done:      make(chan struct{}),
		readDone:  make(chan struct{}),
	}
	rec := NewRecorder()
	rec.fb["vm"] = fb
	go fb.read()
	t.Cleanup(func() {
		rec.Clear()
		server.Close()
	})

	return rec, fb, server, path
}

// waitFBEnd waits until the reader of fb saw the end of the connection. Call
// ageLast first.
func waitFBEnd(t *testing.T, fb *fbRecorder) {
	t.Helper()

	polltest.Until(t, "the reader saw the end of the connection", func() bool {
		fb.mu.Lock()
		defer fb.mu.Unlock()

		return time.Since(fb.last) < time.Minute
	})
}

// put sends b and a Bell. It returns after the recorder handled b.
func put(t *testing.T, c net.Conn, b []byte) {
	t.Helper()

	for _, m := range [][]byte{b, {TypeBell}} {
		if _, err := c.Write(m); err != nil {
			t.Fatal(err)
		}
	}
}

// A stop of a running or a paused recording, by StopFB, a VM exit, or Clear,
// writes a marker: an update with no rectangles. Its offset is the time from
// the last update in the file to the stop, or to the pause. A full recording,
// and a recording that ends by itself while it runs, get no marker.
func TestFBRecordStopMarker(t *testing.T) {
	a := fbUpdate(rawRect(0, 0, 64, 64, 1))

	tests := []struct {
		name string
		end  func(t *testing.T, rec *Recorder, fb *fbRecorder, server net.Conn)
	}{
		{"StopFB", func(t *testing.T, rec *Recorder, _ *fbRecorder, _ net.Conn) {
			stopFB(t, rec, "vm")
		}},
		{"VM exit", func(t *testing.T, rec *Recorder, fb *fbRecorder, server net.Conn) {
			server.Close()
			waitFBEnd(t, fb)
			if err := rec.StopVM("vm"); err != nil {
				t.Errorf("StopVM: %v", err)
			}
		}},
		{"Clear", func(t *testing.T, rec *Recorder, _ *fbRecorder, _ net.Conn) {
			rec.Clear()
		}},
		{"StopFB in an update", func(t *testing.T, rec *Recorder, _ *fbRecorder, server net.Conn) {
			// the second write returns after the recorder saw the first
			for _, b := range [][]byte{a[:20], a[20:21]} {
				if _, err := server.Write(b); err != nil {
					t.Fatal(err)
				}
			}
			stopFB(t, rec, "vm")
		}},
		{"StopFB in a pause", func(t *testing.T, rec *Recorder, fb *fbRecorder, _ net.Conn) {
			if err := rec.PauseFB("vm"); err != nil {
				t.Fatal(err)
			}
			agePause(fb.recorder, time.Hour)
			stopFB(t, rec, "vm")
		}},
		{"VM exit in a pause", func(t *testing.T, rec *Recorder, fb *fbRecorder, server net.Conn) {
			if err := rec.PauseFB("vm"); err != nil {
				t.Fatal(err)
			}
			agePause(fb.recorder, time.Hour)
			server.Close()
			recv(t, fb.readDone, "fb reader end")
			if err := rec.StopVM("vm"); err != nil {
				t.Errorf("StopVM: %v", err)
			}
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec, fb, server, path := pipeFB(t, fbStopGrace)
			put(t, server, a)
			ageLast(fb.recorder, time.Hour)

			tt.end(t, rec, fb, server)

			chunks := readFBChunks(t, path)
			if len(chunks) == 0 {
				t.Fatal("the file has no chunks")
			}
			marker := chunks[len(chunks)-1]
			if !bytes.Equal(marker.data, fbUpdate()) {
				t.Fatalf("the last chunk has %d bytes, want the stop marker", len(marker.data))
			}
			checkHour(t, "the offset of the marker", marker.offset)

			var got []byte
			for _, c := range chunks[:len(chunks)-1] {
				got = append(got, c.data...)
			}
			if !bytes.Equal(got, a) {
				t.Errorf("recorded %d bytes before the marker, want the %d bytes sent", len(got), len(a))
			}
		})
	}
}

// A VM exit writes the marker also when a record command of another VM waits
// for a VNC server, and thus holds the lock that StopVM needs, for longer than
// stopGrace.
func TestFBRecordStopVMInDial(t *testing.T) {
	logs := captureLog(t)
	a := fbUpdate(rawRect(0, 0, 64, 64, 1))
	rec, fb, server, path := pipeFB(t, fbStopGrace)
	put(t, server, a)

	// a server that accepts and sends nothing
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })

	recorded, stopped := make(chan error, 1), make(chan error, 1)
	go func() { recorded <- rec.RecordFB("vm-2", ln.Addr().String(), path+"2", 0) }()
	stalled, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stalled.Close() })

	server.Close()
	go func() { stopped <- rec.StopVM("vm") }()
	recv(t, fb.readDone, "fb reader end")

	stalled.Close()
	if err := recv(t, recorded, "RecordFB"); err == nil {
		t.Error("RecordFB of a server that sends nothing gave no error")
	}
	if err := recv(t, stopped, "StopVM"); err != nil {
		t.Errorf("StopVM: %v", err)
	}

	if got, want := readFBFile(t, path), append(a, fbUpdate()...); !bytes.Equal(got, want) {
		t.Errorf("recorded %d bytes, want the %d bytes of the update and the marker", len(got), len(want))
	}
	if lines := logs.lines(" ended: "); len(lines) != 0 {
		t.Errorf("StopVM logged %q", lines)
	}
}

// A running recording whose connection ends with no Stop gets no marker, and
// its file is complete.
func TestFBRecordEndNoMarker(t *testing.T) {
	a := fbUpdate(rawRect(0, 0, 64, 64, 1))

	_, fb, server, path := pipeFB(t, time.Millisecond)
	put(t, server, a)
	server.Close()
	recv(t, fb.readDone, "fb reader end")

	if got := readFBFile(t, path); !bytes.Equal(got, a) {
		t.Errorf("recorded %d bytes, want the %d bytes sent", len(got), len(a))
	}
}

// The first chunk of an update has the time since the last update, and the
// other chunks have no delay.
func TestFBRecordDelay(t *testing.T) {
	_, fb, server, path := pipeFB(t, time.Millisecond)
	ageLast(fb.recorder, time.Hour)

	put(t, server, fbUpdate(rawRect(0, 0, 64, 64, 1))) // 5 chunks
	server.Close()
	recv(t, fb.readDone, "fb reader end")

	chunks := readFBChunks(t, path)
	if len(chunks) != 5 {
		t.Fatalf("got %d chunks, want 5", len(chunks))
	}
	checkHour(t, "the delay of the first chunk", chunks[0].offset)
	for i, c := range chunks[1:] {
		if c.offset != 0 {
			t.Errorf("chunk %d has delay %v, want 0", i+1, c.offset)
		}
	}
}

// A failed write ends the recording at once. The log has each error one time,
// and StopFB returns them.
func TestFBRecordWriteError(t *testing.T) {
	logs := captureLog(t)
	rec, fb, server, path := pipeFB(t, time.Hour) // a grace wait would time out waitEnded
	fb.file.Close()

	// not put: the recorder closes the connection before it can read the Bell
	if _, err := server.Write(fbUpdate(rawRect(0, 0, 16, 16, 1))); err != nil {
		t.Fatal(err)
	}
	waitEnded(t, rec)

	for _, want := range []string{"write " + path, "close " + path} {
		if lines := logs.lines("ERROR", "fb recording: "+want); len(lines) != 1 {
			t.Errorf("got %d error log lines for %q, want 1: %q", len(lines), want, lines)
		}
	}
	err := rec.StopFB("vm")
	for _, want := range []string{"write " + path, "close " + path} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("StopFB = %v, want an error with %q", err, want)
		}
	}
}

// When only the end of the gzip stream cannot be written, the log has the error
// one time, and StopFB returns it.
func TestFBRecordCloseError(t *testing.T) {
	logs := captureLog(t)
	rec, fb, server, path := pipeFB(t, time.Millisecond)
	put(t, server, fbUpdate(rawRect(0, 0, 16, 16, 1)))

	// with no Stop there is no marker, so the gzip Close is the next write
	fb.file.Close()
	server.Close()
	waitEnded(t, rec)

	want := "write " + path
	if lines := logs.lines("ERROR", "fb recording: "+want); len(lines) != 1 {
		t.Errorf("got %d error log lines for %q, want 1: %q", len(lines), want, lines)
	}
	if err := rec.StopFB("vm"); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("StopFB = %v, want an error with %q", err, want)
	}
}

// waitFull waits until the list shows the fb recording of "vm" as full.
func waitFull(t *testing.T, rec *Recorder) {
	t.Helper()

	polltest.Until(t, "the fb recording is FULL", func() bool {
		info := rec.Info()
		return len(info) == 1 && info[0][0] == "vm" && info[0][1] == "record fb" && info[0][2] == "FULL"
	})
}

// A recording that reaches its size limit ends with a complete file that
// holds whole updates and no stop marker. It closes its connection, and it
// stays in the list as FULL until StopFB.
func TestFBRecordMaxSize(t *testing.T) {
	const limit = 40000

	// random pixels do not compress, so 3 updates reach the limit
	rng := rand.New(rand.NewSource(1))
	var mu sync.Mutex // guards rng and sent
	var sent [][]byte
	f := &fakeRFB{width: 64, height: 64, pf: clientFormat}
	f.handle = func(c net.Conn, m ClientMessage) error {
		if _, ok := m.(*FramebufferUpdateRequest); !ok {
			return nil
		}

		mu.Lock()
		defer mu.Unlock()

		pixels := make([]byte, 64*64*4)
		rng.Read(pixels)
		b := fbUpdate(append(rect(0, 0, 64, 64, RawEncoding), pixels...))
		sent = append(sent, b)
		_, err := c.Write(b)
		return err
	}
	addr := f.listen(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "fb")

	rec := NewRecorder()
	rec.stopGrace = time.Hour // a full recording does not wait for Stop
	if err := rec.RecordFB("vm", addr, path, limit); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rec.Clear)

	waitFull(t, rec)
	polltest.Until(t, "no open connection", func() bool { return f.active.Load() == 0 })
	if info := rec.Info(); len(info) != 1 || info[0][3] != path {
		t.Errorf("recordings after the limit: %q, want the full recording", info)
	}

	mu.Lock()
	want := bytes.Join(sent[:min(len(sent), 3)], nil)
	mu.Unlock()
	if got := readFBFile(t, path); !bytes.Equal(got, want) {
		t.Errorf("recorded %d bytes, want the %d bytes of the first 3 updates", len(got), len(want))
	}
	if fi, err := os.Stat(path); err != nil {
		t.Error(err)
	} else if fi.Size() < limit || fi.Size() > limit+17000 {
		t.Errorf("the file has %d bytes, want %d to %d", fi.Size(), limit, limit+17000)
	}

	newPath := filepath.Join(dir, "new.fb")
	if err := rec.RecordFB("vm", addr, newPath, 0); err == nil || err.Error() != "fb recording for vm already running" {
		t.Errorf("record while the entry is FULL: %v, want an already running error", err)
	}

	stopFB(t, rec, "vm")
	if info := rec.Info(); len(info) != 0 {
		t.Errorf("recordings after StopFB: %q", info)
	}

	if err := rec.RecordFB("vm", addr, newPath, 0); err != nil {
		t.Fatalf("record after StopFB: %v", err)
	}
	if info := rec.Info(); len(info) != 1 || info[0][2] == "FULL" {
		t.Errorf("recordings after a new RecordFB: %q, want one that runs", info)
	}
	stopFB(t, rec, "vm")
}

// A VM exit (StopVM) and clear vnc (Clear) remove a full recording and do not
// change its file.
func TestFBRecordFullStopVM(t *testing.T) {
	tests := []struct {
		name string
		stop func(rec *Recorder) error
	}{
		{"StopVM", func(rec *Recorder) error { return rec.StopVM("vm") }},
		{"Clear", func(rec *Recorder) error { rec.Clear(); return nil }},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logs := captureLog(t)
			_, addr := newFBServer(t, 0)
			path := filepath.Join(t.TempDir(), "fb")

			rec := NewRecorder()
			rec.stopGrace = time.Hour // a full recording does not wait for Stop
			if err := rec.RecordFB("vm", addr, path, 1); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(rec.Clear)
			waitFull(t, rec)

			// the first update of the server
			if got, want := readFBFile(t, path), fbUpdate(rawRect(0, 0, 4, 3, 1)); !bytes.Equal(got, want) {
				t.Errorf("recorded %d bytes, want the %d bytes of one update", len(got), len(want))
			}
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}

			if err := within(t, tt.name, func() error { return tt.stop(rec) }); err != nil {
				t.Errorf("%v: %v", tt.name, err)
			}
			if info := rec.Info(); len(info) != 0 {
				t.Errorf("recordings after %v: %q", tt.name, info)
			}
			if lines := logs.lines("close vnc connection"); len(lines) != 0 {
				t.Errorf("%v logged %q", tt.name, lines)
			}

			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(before, after) {
				t.Errorf("%v changed the file from %d to %d bytes", tt.name, len(before), len(after))
			}
		})
	}
}

// The recorder asks for the full screen at the start and every
// fbKeyFrameInterval, and for the changes between them.
func TestFBNextRequest(t *testing.T) {
	fb := &fbRecorder{recorder: &recorder{}}
	start := time.Now()

	for _, tt := range []struct {
		after       time.Duration
		incremental uint8
	}{
		{0, 0},
		{100 * time.Millisecond, 1},
		{9900 * time.Millisecond, 1},
		{10 * time.Second, 0},
		{10100 * time.Millisecond, 1},
	} {
		if req := fb.nextRequest(start.Add(tt.after)); req.Incremental != tt.incremental {
			t.Errorf("request after %v has Incremental %d, want %d", tt.after, req.Incremental, tt.incremental)
		}
	}
}

// ageLast makes the recorded time since the last event or update of r longer
// by d.
func ageLast(r *recorder, d time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.start, r.last = r.start.Add(-d), r.last.Add(-d)
}

// checkHour checks that got is one hour, and less than one minute more.
func checkHour(t *testing.T, what string, got time.Duration) {
	t.Helper()

	if got < time.Hour || got > time.Hour+time.Minute {
		t.Errorf("%v is %v, want 1h", what, got)
	}
}

// checkStatusHour checks that the time of the only recording in the list is
// one hour.
func checkStatusHour(t *testing.T, rec *Recorder) {
	t.Helper()

	d, err := time.ParseDuration(rec.Info()[0][2])
	if err != nil {
		t.Error(err)
	}
	checkHour(t, "the time in the list", d)
}

// agePause makes the current pause of r longer by d.
func agePause(r *recorder, d time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.start, r.last, r.pausedAt = r.start.Add(-d), r.last.Add(-d), r.pausedAt.Add(-d)
}

// checkStatus checks the time of the only recording in the list. An empty want
// means a duration of less than one minute.
func checkStatus(t *testing.T, rec *Recorder, want string) {
	t.Helper()

	info := rec.Info()
	if len(info) != 1 {
		t.Fatalf("recordings = %q, want 1", info)
	}

	got := info[0][2]
	if want != "" {
		if got != want {
			t.Errorf("time = %q, want %q", got, want)
		}
		return
	}
	if d, err := time.ParseDuration(got); err != nil || d < 0 || d >= time.Minute {
		t.Errorf("time = %q, want a duration of less than one minute", got)
	}
}

// An fb recording that pauses in an update keeps the whole update, and it
// leaves out the updates that start in the pause and the paused time. The first
// update after the pause gets the last screen size of the pause.
func TestFBPause(t *testing.T) {
	a := fbUpdate(rawRect(0, 0, 16, 16, 1))
	b := fbUpdate(rawRect(0, 0, 16, 16, 2))
	oldSize := fbUpdate(rect(0, 0, 32, 24, DesktopSizePseudoEncoding))
	size := rect(0, 0, 8, 8, DesktopSizePseudoEncoding)
	lost := fbUpdate(rawRect(0, 0, 8, 8, 3))
	d := rawRect(0, 0, 8, 8, 4)
	e := fbUpdate(rawRect(0, 0, 8, 8, 5))

	rec, fb, server, path := pipeFB(t, time.Millisecond)
	put(t, server, a)

	// the second write returns after the recorder saw the first
	for _, part := range [][]byte{b[:20], b[20:21]} {
		if _, err := server.Write(part); err != nil {
			t.Fatal(err)
		}
	}
	if err := rec.PauseFB("vm"); err != nil {
		t.Fatal(err)
	}
	put(t, server, b[21:])
	put(t, server, oldSize)
	put(t, server, fbUpdate(size))
	put(t, server, lost)
	checkStatus(t, rec, "PAUSED")

	agePause(fb.recorder, time.Hour)
	if err := rec.ContinueFB("vm"); err != nil {
		t.Fatal(err)
	}
	checkStatus(t, rec, "")
	put(t, server, fbUpdate(d))
	put(t, server, e)
	server.Close()
	recv(t, fb.readDone, "fb reader end")

	var got []byte
	var total time.Duration
	for _, c := range readFBChunks(t, path) {
		got = append(got, c.data...)
		total += c.offset
	}
	if want := bytes.Join([][]byte{a, b, fbUpdate(size, d), e}, nil); !bytes.Equal(got, want) {
		t.Errorf("recorded %d bytes, want the %d bytes of A, B, one update with the last size and D, and E", len(got), len(want))
		for name, u := range map[string][]byte{
			"A": a, "B": b, "the first size": oldSize[4:], "the last size": size,
			"the last size as its own update": fbUpdate(size), "L": lost, "D": d, "E": e,
		} {
			t.Logf("%v is in the file %d times", name, bytes.Count(got, u))
		}
	}
	if total >= time.Minute {
		t.Errorf("the offsets give %v, want less than one minute", total)
	}
}

// A pause removes only the paused time: the first update after it and the list
// keep the recorded time before it.
func TestFBPauseCutsTime(t *testing.T) {
	rec, fb, server, path := pipeFB(t, time.Millisecond)
	put(t, server, fbUpdate(rawRect(0, 0, 4, 4, 1)))
	ageLast(fb.recorder, time.Hour)

	if err := rec.PauseFB("vm"); err != nil {
		t.Fatal(err)
	}
	agePause(fb.recorder, time.Hour)
	if err := rec.ContinueFB("vm"); err != nil {
		t.Fatal(err)
	}
	checkStatusHour(t, rec)

	put(t, server, fbUpdate(rawRect(0, 0, 4, 4, 2)))
	server.Close()
	recv(t, fb.readDone, "fb reader end")

	chunks := readFBChunks(t, path)
	if len(chunks) != 2 {
		t.Fatalf("got %d chunks, want 2", len(chunks))
	}
	checkHour(t, "the delay of the update after the pause", chunks[1].offset)
}

// A paused fb recording sends no request, and the first request after the
// pause asks for the full screen.
func TestFBPauseRequests(t *testing.T) {
	fb := &fbRecorder{recorder: &recorder{}}
	rec := NewRecorder()
	rec.fb["vm"] = fb

	now := time.Now()
	check := func(what string, want uint8) {
		t.Helper()

		now = now.Add(fbRequestInterval)
		if req := fb.nextRequest(now); req == nil {
			t.Errorf("%v: no request", what)
		} else if req.Incremental != want {
			t.Errorf("%v has Incremental %d, want %d", what, req.Incremental, want)
		}
	}

	check("request 1", 0)
	check("request 2", 1)

	if err := rec.PauseFB("vm"); err != nil {
		t.Fatal(err)
	}
	if req := fb.nextRequest(now.Add(fbKeyFrameInterval)); req != nil {
		t.Errorf("request in the pause: %+v, want none", req)
	}

	if err := rec.ContinueFB("vm"); err != nil {
		t.Fatal(err)
	}
	check("request 1 after the pause", 0)
	check("request 2 after the pause", 1)
}

// The server gets no request while the recording is paused, and then a request
// for the full screen.
func TestFBPauseServer(t *testing.T) {
	s, addr := newFBServer(t, 0)
	path := filepath.Join(t.TempDir(), "fb")

	rec := NewRecorder()
	if err := rec.RecordFB("vm", addr, path, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rec.Clear)

	requests := func() []FramebufferUpdateRequest {
		_, reqs := s.state()
		return reqs
	}
	polltest.Until(t, "2 requests", func() bool { return len(requests()) >= 2 })

	if err := rec.PauseFB("vm"); err != nil {
		t.Fatal(err)
	}
	before := len(requests())
	time.Sleep(3*fbRequestInterval + fbRequestInterval/2)
	paused := len(requests())
	if paused > before+1 {
		t.Errorf("server got %d requests in the pause, want at most the one in flight", paused-before)
	}

	if err := rec.ContinueFB("vm"); err != nil {
		t.Fatal(err)
	}
	polltest.Until(t, "2 requests after the pause", func() bool { return len(requests()) >= paused+2 })
	for i, want := range []uint8{0, 1} {
		if got := requests()[paused+i].Incremental; got != want {
			t.Errorf("request %d after the pause has Incremental %d, want %d", i+1, got, want)
		}
	}

	stopFB(t, rec, "vm")
	if got := readFBFile(t, path); !bytes.HasSuffix(got, fbUpdate()) {
		t.Error("the file does not end with the stop marker")
	}
}

// A pause releases the mouse buttons and then the keys that are down, the
// newest press first. The events in the pause do not go into the file, but a
// continue presses each key that is down again, and a stop releases it.
func TestKBPauseReleasesKeys(t *testing.T) {
	for _, tt := range []struct {
		name string
		msgs []ClientMessage
		want string
	}{
		{
			"Control_L and Alt_L",
			[]ClientMessage{
				&KeyEvent{DownFlag: 1, Key: 0xffe3},
				&QEMUExtendedKeyEvent{DownFlag: 1, Keysym: 0xffe9, Keycode: 0x38},
			},
			"+Control_L +Alt_L -Alt_L -Control_L +Control_L +Alt_L +c +d -d -c -Alt_L -Control_L",
		},
		{
			"Super_L extended",
			[]ClientMessage{&QEMUExtendedKeyEvent{DownFlag: 1, Keysym: 0xffeb, Keycode: 0xdb}},
			"+Super_L -Super_L +Super_L +c +d -d -c -Super_L",
		},
		{
			"Super_L",
			[]ClientMessage{&KeyEvent{DownFlag: 1, Key: 0xffeb}},
			"+Super_L -Super_L +Super_L +c +d -d -c -Super_L",
		},
		{
			"Shift_L with a repeated key",
			[]ClientMessage{
				&KeyEvent{DownFlag: 1, Key: 0xffe1},
				&KeyEvent{DownFlag: 1, Key: 'a'},
				&KeyEvent{DownFlag: 1, Key: 'a'},
				&KeyEvent{DownFlag: 0, Key: 'a'},
			},
			"+Shift_L +a +a -a -Shift_L +Shift_L +c +d -d -c -Shift_L",
		},
		{
			"left button",
			[]ClientMessage{
				&PointerEvent{ButtonMask: 1, XPosition: 10, YPosition: 20},
				&PointerEvent{ButtonMask: 1, XPosition: 30, YPosition: 40},
			},
			"PointerEvent,1,10,20 PointerEvent,1,30,40 PointerEvent,0,30,40 +c +d -d -c",
		},
		{
			"Control_L and the Back button",
			[]ClientMessage{
				&ExtendedPointerEvent{ButtonMask: 0x80, XPosition: 5, YPosition: 6, HighButtons: 0x01},
				&KeyEvent{DownFlag: 1, Key: 0xffe3},
			},
			"PointerEvent,128,5,6 +Control_L PointerEvent,0,5,6 -Control_L +Control_L +c +d -d -c -Control_L",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rec, path := newTestKBRecorder(t, "vm")
			for _, m := range tt.msgs {
				rec.Route("vm", m)
			}

			if err := rec.PauseKB("vm"); err != nil {
				t.Fatal(err)
			}
			rec.Route("vm", &KeyEvent{DownFlag: 1, Key: 'c'})
			rec.Route("vm", &PointerEvent{ButtonMask: 1, XPosition: 7, YPosition: 8})
			if err := rec.ContinueKB("vm"); err != nil {
				t.Fatal(err)
			}
			rec.Route("vm", &KeyEvent{DownFlag: 1, Key: 'd'})
			rec.Route("vm", &KeyEvent{DownFlag: 0, Key: 'd'})
			if err := rec.StopKB("vm"); err != nil {
				t.Fatal(err)
			}

			if got, want := kbLines(t, path), kbEvents(tt.want); !reflect.DeepEqual(got, want) {
				t.Errorf("kb lines = %q, want %q", got, want)
			}
		})
	}
}

// A continue presses the keys that are down at that time, the oldest press
// first. No line has the paused time.
func TestKBPauseHeldKeys(t *testing.T) {
	for _, tt := range []struct{ name, steps, want string }{
		{
			"held across the pause",
			"+Control_L pause continue +c -c",
			"+Control_L -Control_L +Control_L +c -c -Control_L",
		},
		{
			"pressed in the pause",
			"pause +Shift_L continue +a -a",
			"+Shift_L +a -a -Shift_L",
		},
		{
			"released in the pause",
			"+Control_L pause -Control_L continue +c -c",
			"+Control_L -Control_L +c -c",
		},
		{
			"client disconnects",
			"+Control_L +Alt_L disconnect pause continue +c -c",
			"+Control_L +Alt_L -Alt_L -Control_L +c -c",
		},
		{
			"client disconnects in the pause",
			"+Control_L pause +Alt_L disconnect continue +c -c",
			"+Control_L -Control_L +c -c",
		},
		{
			"second pause",
			"+a -a pause continue +b pause",
			"+a -a +b -b",
		},
		{
			"order of the presses",
			"+Control_L +Alt_L +Delete pause continue",
			"+Control_L +Alt_L +Delete -Delete -Alt_L -Control_L " +
				"+Control_L +Alt_L +Delete -Delete -Alt_L -Control_L",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rec, path := newTestKBRecorder(t, "vm")
			kb := rec.kb["vm"].recorder

			for _, step := range kbEvents(tt.steps) {
				switch step {
				case "pause":
					if err := rec.PauseKB("vm"); err != nil {
						t.Fatal(err)
					}
					agePause(kb, time.Hour)
				case "continue":
					if err := rec.ContinueKB("vm"); err != nil {
						t.Fatal(err)
					}
				case "disconnect":
					rec.Disconnect("vm")
				default:
					e, err := parseEvent(step)
					if err != nil {
						t.Fatal(err)
					}
					rec.Route("vm", e.(*KeyEvent))
				}
			}
			if err := rec.StopKB("vm"); err != nil {
				t.Fatal(err)
			}

			if got, want := kbLines(t, path), kbEvents(tt.want); !reflect.DeepEqual(got, want) {
				t.Errorf("kb lines = %q, want %q", got, want)
			}
			for _, l := range readKB(t, path) {
				if l.delay < 0 || l.delay >= time.Minute {
					t.Errorf("%v has delay %v, want less than one minute", l.event, l.delay)
				}
			}
		})
	}
}

// A stop of a running recording releases the mouse buttons and then the keys
// that are down, the newest press first. The releases have no delay.
func TestKBStopReleasesKeys(t *testing.T) {
	for _, tt := range []struct {
		name string
		stop func(rec *Recorder) error
	}{
		{"StopKB", func(rec *Recorder) error { return rec.StopKB("vm") }},
		{"StopVM", func(rec *Recorder) error { return rec.StopVM("vm") }},
		{"Clear", func(rec *Recorder) error { rec.Clear(); return nil }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rec, path := newTestKBRecorder(t, "vm")
			rec.Route("vm", &PointerEvent{ButtonMask: 4, XPosition: 5, YPosition: 6})
			rec.Route("vm", &KeyEvent{DownFlag: 1, Key: 0xffe3})
			rec.Route("vm", &KeyEvent{DownFlag: 1, Key: 0xffe9})
			ageLast(rec.kb["vm"].recorder, time.Hour)

			if err := tt.stop(rec); err != nil {
				t.Fatal(err)
			}

			want := kbEvents("PointerEvent,4,5,6 +Control_L +Alt_L PointerEvent,0,5,6 -Alt_L -Control_L")
			if got := kbLines(t, path); !reflect.DeepEqual(got, want) {
				t.Fatalf("kb lines = %q, want %q", got, want)
			}
			for _, l := range readKB(t, path)[3:] {
				if l.delay != 0 {
					t.Errorf("%v has delay %v, want 0", l.event, l.delay)
				}
			}
		})
	}
}

// A pause, a continue, and a stop return the error of a failed write, and they
// still change the state of the recording.
func TestKBPauseWriteError(t *testing.T) {
	rec, _ := newTestKBRecorder(t, "vm")
	rec.Route("vm", &KeyEvent{DownFlag: 1, Key: 'a'})
	path := rec.kb["vm"].file.Name()
	rec.kb["vm"].file.Close()

	check := func(what string, err error) {
		t.Helper()

		if err == nil || !strings.Contains(err.Error(), "write "+path) {
			t.Errorf("%v with a closed file = %v, want a write error", what, err)
		}
	}

	check("PauseKB", rec.PauseKB("vm"))
	checkStatus(t, rec, "PAUSED")
	check("ContinueKB", rec.ContinueKB("vm"))
	checkStatus(t, rec, "")
	err := rec.StopKB("vm")
	check("StopKB", err)
	if err == nil || !strings.Contains(err.Error(), "close "+path) {
		t.Errorf("StopKB with a closed file = %v, want a close error", err)
	}
	if info := rec.Info(); len(info) != 0 {
		t.Errorf("recordings after StopKB: %q", info)
	}
}

// The log has the error of a failed write of the releases after a disconnect.
func TestKBDisconnectWriteError(t *testing.T) {
	logs := captureLog(t)
	rec, path := newTestKBRecorder(t, "vm")
	rec.Route("vm", &KeyEvent{DownFlag: 1, Key: 'a'})
	rec.kb["vm"].file.Close()

	rec.Disconnect("vm")

	if lines := logs.lines("ERROR", "kb recording: write "+path); len(lines) != 1 {
		t.Errorf("got %d error log lines, want 1: %q", len(lines), lines)
	}
}

// A pause removes only the paused time: the first event after it and the list
// keep the recorded time before it.
func TestKBPauseCutsTime(t *testing.T) {
	rec, path := newTestKBRecorder(t, "vm")
	kb := rec.kb["vm"].recorder

	// a is up, so that the pause and the continue write no line
	rec.Route("vm", &KeyEvent{DownFlag: 1, Key: 'a'})
	rec.Route("vm", &KeyEvent{DownFlag: 0, Key: 'a'})
	ageLast(kb, time.Hour)

	if err := rec.PauseKB("vm"); err != nil {
		t.Fatal(err)
	}
	checkStatus(t, rec, "PAUSED")
	agePause(kb, time.Hour)
	if err := rec.ContinueKB("vm"); err != nil {
		t.Fatal(err)
	}
	checkStatusHour(t, rec)
	rec.Route("vm", &KeyEvent{DownFlag: 1, Key: 'b'})
	if err := rec.StopKB("vm"); err != nil {
		t.Fatal(err)
	}

	lines := readKB(t, path)
	if got, want := kbLines(t, path), kbEvents("+a -a +b -b"); !reflect.DeepEqual(got, want) {
		t.Fatalf("kb lines = %q, want %q", got, want)
	}
	checkHour(t, "the delay of the press of b", lines[2].delay)
}

// The key sequences that Windows uses replay as they were typed. A recording
// that stops leaves no key down, also when it is paused.
func TestKBReplayWindowsKeys(t *testing.T) {
	const down, up = 1, 0
	key := func(downFlag uint16, keysym, keycode uint32) ClientMessage {
		return &QEMUExtendedKeyEvent{DownFlag: downFlag, Keysym: keysym, Keycode: keycode}
	}

	for _, tt := range []struct {
		name  string
		keys  []ClientMessage
		pause bool
		want  string
	}{
		{
			name: "login and Run",
			keys: []ClientMessage{
				key(down, 0xffe3, 0x1d), key(down, 0xffe9, 0x38), key(down, 0xffff, 0xd3),
				key(up, 0xffff, 0xd3), key(up, 0xffe9, 0x38), key(up, 0xffe3, 0x1d),
				key(down, 0xffeb, 0xdb), key(down, 'r', 0x13), key(up, 'r', 0x13), key(up, 0xffeb, 0xdb),
			},
			want: "+Control_L +Alt_L +Delete -Delete -Alt_L -Control_L +Super_L +r -r -Super_L",
		},
		{
			name:  "pause with keys down",
			keys:  []ClientMessage{key(down, 0xffe3, 0x1d), key(down, 0xffe9, 0x38)},
			pause: true,
			want:  "+Control_L +Alt_L -Alt_L -Control_L",
		},
		{
			name: "stop with keys down",
			keys: []ClientMessage{key(down, 0xffe3, 0x1d), key(down, 0xffe9, 0x38)},
			want: "+Control_L +Alt_L -Alt_L -Control_L",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rec, path := newTestKBRecorder(t, "vm")
			for _, m := range tt.keys {
				rec.Route("vm", m)
			}
			if tt.pause {
				if err := rec.PauseKB("vm"); err != nil {
					t.Fatal(err)
				}
			}
			if err := rec.StopKB("vm"); err != nil {
				t.Fatal(err)
			}

			if got, want := kbLines(t, path), kbEvents(tt.want); !reflect.DeepEqual(got, want) {
				t.Errorf("kb lines = %q, want %q", got, want)
			}

			f := &fakeRFB{width: 640, height: 480, pf: clientFormat}
			addr := f.listen(t)
			if err := newTestPlayer(t, "").Playback("vm", addr, path); err != nil {
				t.Fatal(err)
			}
			for i, want := range strings.Fields(tt.want) {
				if got := keyName(nextKey(t, f)); got != want {
					t.Errorf("key event %d = %v, want %v", i+1, got, want)
				}
			}
		})
	}
}

// A pause and a continue that the state of the recording does not allow give
// an error.
func TestRecorderPauseErrors(t *testing.T) {
	check := func(t *testing.T, what string, err error, want string) {
		t.Helper()

		if err == nil || err.Error() != want {
			t.Errorf("%v error = %v, want %q", what, err, want)
		}
	}

	rec, _ := newTestKBRecorder(t, "vm")
	check(t, "ContinueKB of a running recording", rec.ContinueKB("vm"), "kb recording for vm is not paused")
	if err := rec.PauseKB("vm"); err != nil {
		t.Fatal(err)
	}
	check(t, "PauseKB of a paused recording", rec.PauseKB("vm"), "kb recording for vm already paused")
	if err := rec.StopKB("vm"); err != nil {
		t.Fatal(err)
	}

	fb := &fbRecorder{recorder: &recorder{}}
	rec.fb["vm"] = fb
	check(t, "ContinueFB of a running recording", rec.ContinueFB("vm"), "fb recording for vm is not paused")
	if err := rec.PauseFB("vm"); err != nil {
		t.Fatal(err)
	}
	check(t, "PauseFB of a paused recording", rec.PauseFB("vm"), "fb recording for vm already paused")
	for state, want := range map[recState]string{
		recFull:      "fb recording for vm is full",
		recConnEnded: "fb recording for vm has ended",
	} {
		fb.state = state
		check(t, "PauseFB", rec.PauseFB("vm"), want)
		check(t, "ContinueFB", rec.ContinueFB("vm"), want)
	}

	rec = NewRecorder()
	check(t, "PauseKB", rec.PauseKB("vm"), "kb recording vm not found")
	check(t, "ContinueKB", rec.ContinueKB("vm"), "kb recording vm not found")
	check(t, "PauseFB", rec.PauseFB("vm"), "fb recording vm not found")
	check(t, "ContinueFB", rec.ContinueFB("vm"), "fb recording vm not found")
}

// A VM exit (StopVM) and clear vnc (Clear) end a paused recording at the
// pause: its file is complete and ends with the marker. No log line says that
// the recording ended by itself.
func TestRecorderStopPaused(t *testing.T) {
	for _, tt := range []struct {
		name string
		stop func(rec *Recorder) error
	}{
		{"StopVM", func(rec *Recorder) error { return rec.StopVM("vm") }},
		{"Clear", func(rec *Recorder) error { rec.Clear(); return nil }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			logs := captureLog(t)
			s, addr := newFBServer(t, 0)
			dir := t.TempDir()
			kbPath, fbPath := filepath.Join(dir, "kb"), filepath.Join(dir, "fb")

			rec := NewRecorder()
			t.Cleanup(rec.Clear)
			if err := rec.RecordKB("vm", addr, kbPath); err != nil {
				t.Fatal(err)
			}
			if err := rec.RecordFB("vm", addr, fbPath, 0); err != nil {
				t.Fatal(err)
			}
			rec.Route("vm", &KeyEvent{DownFlag: 1, Key: 'a'})
			polltest.Until(t, "the fb file has an update", func() bool {
				fi, err := os.Stat(fbPath)
				return err == nil && fi.Size() > 0
			})
			if err := rec.PauseKB("vm"); err != nil {
				t.Fatal(err)
			}
			if err := rec.PauseFB("vm"); err != nil {
				t.Fatal(err)
			}

			if err := within(t, tt.name, func() error { return tt.stop(rec) }); err != nil {
				t.Errorf("%v: %v", tt.name, err)
			}
			if info := rec.Info(); len(info) != 0 {
				t.Errorf("recordings after %v: %q", tt.name, info)
			}
			for _, s := range []string{"ERROR", " ended: "} {
				if lines := logs.lines(s); len(lines) != 0 {
					t.Errorf("%v logged %q", tt.name, lines)
				}
			}
			polltest.Until(t, "no open connection", func() bool { return s.active.Load() == 0 })

			if got, want := kbLines(t, kbPath), []string{"KeyEvent,true,a", "KeyEvent,false,a"}; !reflect.DeepEqual(got, want) {
				t.Errorf("kb lines = %q, want %q", got, want)
			}
			if got, ok := bytes.CutSuffix(readFBFile(t, fbPath), fbUpdate()); !ok || len(got) == 0 {
				t.Errorf("the fb file has %d bytes before the marker (found: %v), want updates and the marker", len(got), ok)
			}
		})

		t.Run(tt.name+" after an update", func(t *testing.T) {
			logs := captureLog(t)
			a := fbUpdate(rawRect(0, 0, 16, 16, 1))
			rec, _, server, path := pipeFB(t, fbStopGrace)
			put(t, server, a)
			if err := rec.PauseFB("vm"); err != nil {
				t.Fatal(err)
			}

			if err := within(t, tt.name, func() error { return tt.stop(rec) }); err != nil {
				t.Errorf("%v: %v", tt.name, err)
			}
			if info := rec.Info(); len(info) != 0 {
				t.Errorf("recordings after %v: %q", tt.name, info)
			}
			if lines := logs.lines(" ended: "); len(lines) != 0 {
				t.Errorf("%v logged %q", tt.name, lines)
			}
			if got, want := readFBFile(t, path), append(a, fbUpdate()...); !bytes.Equal(got, want) {
				t.Errorf("recorded %d bytes, want the %d bytes of the update and the marker", len(got), len(want))
			}
		})
	}
}

// waitEnded waits until the list shows the fb recording of "vm" as ended.
func waitEnded(t *testing.T, rec *Recorder) {
	t.Helper()

	polltest.Until(t, "the fb recording is ENDED", func() bool {
		info := rec.Info()
		return len(info) == 1 && info[0][0] == "vm" && info[0][1] == "record fb" && info[0][2] == "ENDED"
	})
}

// An fb recording whose connection ends with no Stop has a complete file, and
// it stays in the list as ENDED until StopFB.
func TestFBRecordEnded(t *testing.T) {
	s, addr := newFBServer(t, 2)
	dir := t.TempDir()
	path := filepath.Join(dir, "fb")

	rec := NewRecorder()
	rec.stopGrace = time.Millisecond
	if err := rec.RecordFB("vm", addr, path, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rec.Clear)

	waitEnded(t, rec)
	if sent, _ := s.state(); !bytes.Equal(readFBFile(t, path), sent) {
		t.Errorf("the file does not hold the %d bytes sent, with no stop marker", len(sent))
	}

	err := rec.RecordFB("vm", addr, filepath.Join(dir, "new.fb"), 0)
	if err == nil || err.Error() != "fb recording for vm already running" {
		t.Errorf("record while the entry is ENDED: %v, want an already running error", err)
	}

	stopFB(t, rec, "vm")
	if info := rec.Info(); len(info) != 0 {
		t.Errorf("recordings after StopFB: %q", info)
	}
}

// When the connection of an fb recording ends, a pause and a continue give an
// error at once, also while the reader waits for a stop.
func TestFBPauseEndedConnection(t *testing.T) {
	a := fbUpdate(rawRect(0, 0, 16, 16, 1))
	rec, fb, server, path := pipeFB(t, time.Hour)
	put(t, server, a)
	ageLast(fb.recorder, time.Hour)
	server.Close()
	waitFBEnd(t, fb)

	const want = "fb recording for vm has ended"
	if err := rec.PauseFB("vm"); err == nil || err.Error() != want {
		t.Errorf("PauseFB error = %v, want %q", err, want)
	}
	if err := rec.ContinueFB("vm"); err == nil || err.Error() != want {
		t.Errorf("ContinueFB error = %v, want %q", err, want)
	}
	checkStatusHour(t, rec)

	stopFB(t, rec, "vm")
	if got, want := readFBFile(t, path), append(a, fbUpdate()...); !bytes.Equal(got, want) {
		t.Errorf("recorded %d bytes, want the %d bytes of the update and the marker", len(got), len(want))
	}
}

// A paused fb recording whose connection ends does not wait for Stop. Its file
// ends with the marker.
func TestFBRecordEndedPaused(t *testing.T) {
	logs := captureLog(t)
	a := fbUpdate(rawRect(0, 0, 16, 16, 1))
	rec, _, server, path := pipeFB(t, time.Hour)
	put(t, server, a)
	if err := rec.PauseFB("vm"); err != nil {
		t.Fatal(err)
	}
	server.Close()

	waitEnded(t, rec)
	if lines := logs.lines("INFO", " ended: "); len(lines) != 1 {
		t.Errorf("got %d log lines for the end, want 1: %q", len(lines), lines)
	}
	if got, want := readFBFile(t, path), append(a, fbUpdate()...); !bytes.Equal(got, want) {
		t.Errorf("recorded %d bytes, want the %d bytes of the update and the marker", len(got), len(want))
	}
	stopFB(t, rec, "vm")
}
