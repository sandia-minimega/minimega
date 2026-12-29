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

	if got, want := kbLines(t, oldKB), []string{"KeyEvent,true,a"}; !reflect.DeepEqual(got, want) {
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
		if got, want := kbLines(t, filepath.Join(dir, vm+".kb")), []string{"KeyEvent,true,a"}; !reflect.DeepEqual(got, want) {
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

// put sends b and a Bell. It returns after the recorder handled b.
func put(t *testing.T, c net.Conn, b []byte) {
	t.Helper()

	for _, m := range [][]byte{b, {TypeBell}} {
		if _, err := c.Write(m); err != nil {
			t.Fatal(err)
		}
	}
}

// Each orderly end of a recording writes a marker, an update with no
// rectangles, with the time since the last update in the file.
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
			polltest.Until(t, "the reader saw the end of the connection", func() bool {
				fb.mu.Lock()
				defer fb.mu.Unlock()

				return time.Since(fb.last) < time.Minute
			})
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
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec, fb, server, path := pipeFB(t, fbStopGrace)
			put(t, server, a)

			fb.mu.Lock()
			fb.last = fb.last.Add(-time.Hour)
			fb.mu.Unlock()

			tt.end(t, rec, fb, server)

			chunks := readFBChunks(t, path)
			if len(chunks) == 0 {
				t.Fatal("the file has no chunks")
			}
			marker := chunks[len(chunks)-1]
			if !bytes.Equal(marker.data, fbUpdate()) {
				t.Fatalf("the last chunk has %d bytes, want the stop marker", len(marker.data))
			}
			if marker.offset < time.Hour || marker.offset > time.Hour+time.Minute {
				t.Errorf("the marker has offset %v, want 1h", marker.offset)
			}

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

// A recording whose connection ends with no Stop gets no marker, and its
// file is complete.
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
// leaves out the updates that start in the pause and the paused time. It keeps
// a change of the screen size.
func TestFBPause(t *testing.T) {
	a := fbUpdate(rawRect(0, 0, 16, 16, 1))
	b := fbUpdate(rawRect(0, 0, 16, 16, 2))
	size := fbUpdate(rect(0, 0, 8, 8, DesktopSizePseudoEncoding))
	lost := fbUpdate(rawRect(0, 0, 8, 8, 3))
	d := fbUpdate(rawRect(0, 0, 8, 8, 4))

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
	put(t, server, size)
	put(t, server, lost)
	checkStatus(t, rec, "PAUSED")

	agePause(fb.recorder, time.Hour)
	if err := rec.ContinueFB("vm"); err != nil {
		t.Fatal(err)
	}
	checkStatus(t, rec, "")
	put(t, server, d)
	server.Close()
	recv(t, fb.readDone, "fb reader end")

	var got []byte
	var total time.Duration
	for _, c := range readFBChunks(t, path) {
		got = append(got, c.data...)
		total += c.offset
	}
	if want := bytes.Join([][]byte{a, b, size, d}, nil); !bytes.Equal(got, want) {
		t.Errorf("recorded %d bytes, want the %d bytes of A, B, the size change, and D", len(got), len(want))
		for name, u := range map[string][]byte{"A": a, "B": b, "the size change": size, "L": lost, "D": d} {
			t.Logf("%v is in the file: %v", name, bytes.Contains(got, u))
		}
	}
	if total >= time.Minute {
		t.Errorf("the offsets give %v, want less than one minute", total)
	}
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

// A pause writes a release for each key that is down in the file, the newest
// press first. The events in the pause do not go into the file.
func TestKBPauseReleasesKeys(t *testing.T) {
	for _, tt := range []struct {
		name string
		keys []ClientMessage
		want []string
	}{
		{
			"Control_L and Alt_L",
			[]ClientMessage{
				&KeyEvent{DownFlag: 1, Key: 0xffe3},
				&QEMUExtendedKeyEvent{DownFlag: 1, Keysym: 0xffe9, Keycode: 0x38},
			},
			[]string{
				"KeyEvent,true,Control_L", "KeyEvent,true,Alt_L",
				"KeyEvent,false,Alt_L", "KeyEvent,false,Control_L",
			},
		},
		{
			"Super_L extended",
			[]ClientMessage{&QEMUExtendedKeyEvent{DownFlag: 1, Keysym: 0xffeb, Keycode: 0xdb}},
			[]string{"KeyEvent,true,Super_L", "KeyEvent,false,Super_L"},
		},
		{
			"Super_L",
			[]ClientMessage{&KeyEvent{DownFlag: 1, Key: 0xffeb}},
			[]string{"KeyEvent,true,Super_L", "KeyEvent,false,Super_L"},
		},
		{
			"Shift_L with a repeated key",
			[]ClientMessage{
				&KeyEvent{DownFlag: 1, Key: 0xffe1},
				&KeyEvent{DownFlag: 1, Key: 'a'},
				&KeyEvent{DownFlag: 1, Key: 'a'},
				&KeyEvent{DownFlag: 0, Key: 'a'},
			},
			[]string{
				"KeyEvent,true,Shift_L", "KeyEvent,true,a", "KeyEvent,true,a", "KeyEvent,false,a",
				"KeyEvent,false,Shift_L",
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rec, path := newTestKBRecorder(t, "vm")
			for _, m := range tt.keys {
				rec.Route("vm", m)
			}

			if err := rec.PauseKB("vm"); err != nil {
				t.Fatal(err)
			}
			rec.Route("vm", &KeyEvent{DownFlag: 1, Key: 'c'})
			if err := rec.ContinueKB("vm"); err != nil {
				t.Fatal(err)
			}
			rec.Route("vm", &KeyEvent{DownFlag: 1, Key: 'd'})
			rec.Route("vm", &KeyEvent{DownFlag: 0, Key: 'd'})
			if err := rec.StopKB("vm"); err != nil {
				t.Fatal(err)
			}

			want := append(tt.want, "KeyEvent,true,d", "KeyEvent,false,d")
			if got := kbLines(t, path); !reflect.DeepEqual(got, want) {
				t.Errorf("kb lines = %q, want %q", got, want)
			}
		})
	}
}

// The delay of the first event after a pause and the time in the list leave
// the paused time out.
func TestKBPauseCutsTime(t *testing.T) {
	rec, path := newTestKBRecorder(t, "vm")

	rec.Route("vm", &KeyEvent{DownFlag: 1, Key: 'a'})
	if err := rec.PauseKB("vm"); err != nil {
		t.Fatal(err)
	}
	checkStatus(t, rec, "PAUSED")
	agePause(rec.kb["vm"].recorder, time.Hour)
	if err := rec.ContinueKB("vm"); err != nil {
		t.Fatal(err)
	}
	rec.Route("vm", &KeyEvent{DownFlag: 1, Key: 'b'})
	checkStatus(t, rec, "")
	if err := rec.StopKB("vm"); err != nil {
		t.Fatal(err)
	}

	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	last := lines[len(lines)-1]
	delay, ok := strings.CutSuffix(last, ":KeyEvent,true,b")
	if !ok {
		t.Fatalf("last line = %q, want the press of b", last)
	}
	if ns, err := strconv.ParseInt(delay, 10, 64); err != nil || time.Duration(ns) >= time.Minute {
		t.Errorf("the press of b has delay %v (%v), want less than one minute", time.Duration(ns), err)
	}
}

// The key sequences that Windows uses replay as they were typed. A recording
// that stops in a pause leaves no key down.
func TestKBReplayWindowsKeys(t *testing.T) {
	const down, up = 1, 0
	key := func(downFlag uint16, keysym, keycode uint32) ClientMessage {
		return &QEMUExtendedKeyEvent{DownFlag: downFlag, Keysym: keysym, Keycode: keycode}
	}

	for _, tt := range []struct {
		name  string
		keys  []ClientMessage
		pause bool
		want  []string
	}{
		{
			name: "login and Run",
			keys: []ClientMessage{
				key(down, 0xffe3, 0x1d), key(down, 0xffe9, 0x38), key(down, 0xffff, 0xd3),
				key(up, 0xffff, 0xd3), key(up, 0xffe9, 0x38), key(up, 0xffe3, 0x1d),
				key(down, 0xffeb, 0xdb), key(down, 'r', 0x13), key(up, 'r', 0x13), key(up, 0xffeb, 0xdb),
			},
			want: []string{
				"+Control_L", "+Alt_L", "+Delete", "-Delete", "-Alt_L", "-Control_L",
				"+Super_L", "+r", "-r", "-Super_L",
			},
		},
		{
			name:  "pause with keys down",
			keys:  []ClientMessage{key(down, 0xffe3, 0x1d), key(down, 0xffe9, 0x38)},
			pause: true,
			want:  []string{"+Control_L", "+Alt_L", "-Alt_L", "-Control_L"},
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

			var lines []string
			for _, k := range tt.want {
				lines = append(lines, fmt.Sprintf(keyEventFmt, k[0] == '+', k[1:]))
			}
			if got := kbLines(t, path); !reflect.DeepEqual(got, lines) {
				t.Errorf("kb lines = %q, want %q", got, lines)
			}

			f := &fakeRFB{width: 640, height: 480, pf: clientFormat}
			addr := f.listen(t)
			if err := newTestPlayer(t, "").Playback("vm", addr, path); err != nil {
				t.Fatal(err)
			}
			for i, want := range tt.want {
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
// pause: its file is complete and has no stop marker.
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
			if lines := logs.lines("ERROR"); len(lines) != 0 {
				t.Errorf("%v logged %q", tt.name, lines)
			}
			polltest.Until(t, "no open connection", func() bool { return s.active.Load() == 0 })

			if got, want := kbLines(t, kbPath), []string{"KeyEvent,true,a", "KeyEvent,false,a"}; !reflect.DeepEqual(got, want) {
				t.Errorf("kb lines = %q, want %q", got, want)
			}
			if got := readFBFile(t, fbPath); len(got) == 0 || bytes.HasSuffix(got, fbUpdate()) {
				t.Errorf("the fb file has %d bytes, want updates with no stop marker", len(got))
			}
		})

		t.Run(tt.name+" after an update", func(t *testing.T) {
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
			if got := readFBFile(t, path); !bytes.Equal(got, a) {
				t.Errorf("recorded %d bytes, want the %d bytes of the update", len(got), len(a))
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

// A paused fb recording whose connection ends does not wait for Stop.
func TestFBRecordEndedPaused(t *testing.T) {
	a := fbUpdate(rawRect(0, 0, 16, 16, 1))
	rec, _, server, path := pipeFB(t, time.Hour)
	put(t, server, a)
	if err := rec.PauseFB("vm"); err != nil {
		t.Fatal(err)
	}
	server.Close()

	waitEnded(t, rec)
	if got := readFBFile(t, path); !bytes.Equal(got, a) {
		t.Errorf("recorded %d bytes, want the %d bytes of the update", len(got), len(a))
	}
	stopFB(t, rec, "vm")
}
