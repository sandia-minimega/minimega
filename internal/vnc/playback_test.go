// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package vnc

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"image"
	"image/png"
	"io"
	"math/rand/v2"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
)

// startTestPlayback starts a playback of the kb lines against addr.
func startTestPlayback(t *testing.T, addr string, lines string) *playback {
	t.Helper()

	path := filepath.Join(t.TempDir(), "steps.kb")
	if err := os.WriteFile(path, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}

	p, err := newPlayback("vm", addr)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Start(path); err != nil {
		p.Conn.Close()
		t.Fatal(err)
	}
	t.Cleanup(p.Stop)

	return p
}

// inject parses cmd and injects the event into p.
func inject(p *playback, cmd string) error {
	e, err := parseEvent(cmd)
	if err != nil {
		return err
	}

	return p.InjectEvent(e)
}

// instantClock is a clock whose timers are ready at once.
type instantClock struct{}

func (instantClock) Now() time.Time { return time.Now() }

func (instantClock) After(time.Duration) <-chan time.Time {
	ch := make(chan time.Time, 1)
	ch <- time.Now()
	return ch
}

// playKB plays the kb file path with no delays. It returns the bytes that the
// server gets, the remaining duration, and the error of playFile.
func playKB(t testing.TB, path string) ([]byte, time.Duration, error) {
	t.Helper()

	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}

	sc := &scriptConn{}
	p := newPlaybackConn("vm", &Conn{Conn: sc})
	p.clock = instantClock{}
	go p.writeEvents()

	err = within(t, "playFile", func() error { return p.playFile(f) })
	p.Stop()
	recv(t, p.ended, "playback end")

	return bytes.Join(sc.writes, nil), remaining(p), err
}

// setEncodings returns the encoding lists in msgs.
func setEncodings(msgs []ClientMessage) [][]int32 {
	var res [][]int32
	for _, m := range msgs {
		if se, ok := m.(*SetEncodings); ok {
			res = append(res, se.Encodings)
		}
	}
	return res
}

// drainMessages returns the messages in ch that are queued now.
func drainMessages(ch chan ClientMessage) []ClientMessage {
	var res []ClientMessage
	for {
		select {
		case m := <-ch:
			res = append(res, m)
		default:
			return res
		}
	}
}

// Playback asks for Raw and DesktopSize and no cursor, and the screenshot
// reader keeps the Raw rectangles.
func TestPlaybackEncodingsAndScreenshots(t *testing.T) {
	update := fbUpdate(
		rect(0, 0, 640, 480, DesktopSizePseudoEncoding),
		rawRect(0, 0, 4, 3, 0x0000ff00),
	)

	f := &fakeRFB{width: 640, height: 480, pf: clientFormat}
	started := make(chan net.Conn, 1)
	f.handle = func(c net.Conn, m ClientMessage) error {
		if _, ok := m.(*SetEncodings); ok {
			select {
			case started <- c:
			default:
			}
		}
		return nil
	}
	addr := f.listen(t)

	p := startTestPlayback(t, addr, "3600000000000:KeyEvent,true,a\n")

	c := recv(t, started, "SetEncodings")
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for {
			if _, err := c.Write(update); err != nil {
				return
			}
			select {
			case <-stop:
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
	}()

	for i := 0; i < 3; i++ {
		img := recv(t, p.screenshots, "screenshot")
		if img.Rect != image.Rect(0, 0, 4, 3) {
			t.Fatalf("screenshot %d bounds = %v, want the raw rectangle", i, img.Rect)
		}
	}

	p.Stop()
	recv(t, f.ended, "playback connection end")

	encs := setEncodings(drainMessages(f.msgs))
	if len(encs) == 0 {
		t.Fatal("server got no SetEncodings")
	}
	for _, e := range encs {
		if !slices.Contains(e, RawEncoding) || !slices.Contains(e, DesktopSizePseudoEncoding) || slices.Contains(e, CursorPseudoEncoding) {
			t.Errorf("SetEncodings %v, want Raw and DesktopSize and no Cursor", e)
		}
	}
}

// Playback sends mask & 0x7f and logs one time when it drops bits.
func TestPlaybackPointerMask(t *testing.T) {
	logs := captureLog(t)

	f := &fakeRFB{width: 640, height: 480, pf: clientFormat}
	addr := f.listen(t)

	startTestPlayback(t, addr, "0:PointerEvent,385,1,2\n0:PointerEvent,384,3,4\n0:PointerEvent,5,5,6\n")
	recv(t, f.ended, "playback connection end")

	var got []PointerEvent
	for _, m := range drainMessages(f.msgs) {
		if pe, ok := m.(*PointerEvent); ok {
			got = append(got, *pe)
		}
	}

	want := []PointerEvent{
		{ButtonMask: 0x01, XPosition: 1, YPosition: 2},
		{ButtonMask: 0x00, XPosition: 3, YPosition: 4},
		{ButtonMask: 0x05, XPosition: 5, YPosition: 6},
	}
	if !slices.Equal(got, want) {
		t.Errorf("server got %+v, want %+v", got, want)
	}
	if l := logs.lines("mask bits"); len(l) != 1 || !strings.Contains(l[0], "mask bits 0x180:") {
		t.Errorf("mask bits log lines = %q, want one with 0x180", l)
	}
}

// within runs fn and fails the test if fn does not return in testTimeout.
func within(t testing.TB, what string, fn func() error) error {
	t.Helper()

	res := make(chan error, 1)
	go func() { res <- fn() }()

	return recv(t, res, what)
}

// nextKey returns the next KeyEvent that the server gets.
func nextKey(t testing.TB, f *fakeRFB) *KeyEvent {
	t.Helper()

	deadline := time.After(testTimeout)
	for {
		select {
		case m := <-f.msgs:
			if k, ok := m.(*KeyEvent); ok {
				return k
			}
		case <-deadline:
			t.Fatal("timeout waiting for a KeyEvent")
			return nil
		}
	}
}

// remaining returns the remaining duration of p.
func remaining(p *playback) time.Duration {
	p.Lock()
	defer p.Unlock()

	return p.duration
}

// fakeClock is a clock that moves only when the test calls Advance.
type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []fakeTimer

	armed chan time.Duration // gets the duration of each After call
}

type fakeTimer struct {
	at time.Time
	ch chan time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Unix(0, 0), armed: make(chan time.Duration, 64)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.now
}

func (c *fakeClock) After(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	ch := make(chan time.Time, 1)
	c.timers = append(c.timers, fakeTimer{at: c.now.Add(d), ch: ch})
	c.mu.Unlock()

	c.fire()
	select {
	case c.armed <- d:
	default:
	}

	return ch
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()

	c.fire()
}

func (c *fakeClock) fire() {
	c.mu.Lock()
	defer c.mu.Unlock()

	var rest []fakeTimer
	for _, tm := range c.timers {
		if tm.at.After(c.now) {
			rest = append(rest, tm)
			continue
		}
		tm.ch <- c.now
	}
	c.timers = rest
}

// Control calls race with the end of the file. No call panics or
// blocks.
func TestPlaybackControlAtEnd(t *testing.T) {
	f := &fakeRFB{width: 640, height: 480, pf: clientFormat}
	addr := f.listen(t)

	for i := 0; i < 50; i++ {
		p := startTestPlayback(t, addr, "0:KeyEvent,true,a\n0:KeyEvent,false,a\n")

		err := within(t, "control calls at the end of the file", func() error {
			for !p.Closed() {
				_ = p.Pause()
				_ = p.Step()
				_ = p.Continue()
				_ = inject(p, "KeyEvent,true,b")
				_ = inject(p, "LoadFile,missing.kb")
				_ = p.Info()
				_, _ = p.GetStep()
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}

		recv(t, p.ended, "playback end")
		if err := p.Pause(); err == nil {
			t.Error("Pause after the end gave no error")
		}
		if err := inject(p, "KeyEvent,true,b"); err == nil {
			t.Error("Inject after the end gave no error")
		}
	}
}

// Pause and Info do not block while a WaitForIt waits for a screenshot.
func TestPlaybackPauseDuringWaitForIt(t *testing.T) {
	f := &fakeRFB{width: 64, height: 48, pf: clientFormat}
	addr := f.listen(t)

	tmpl := b64PNG(t, noiseImage(4, 4, 1))
	p := startTestPlayback(t, addr, "0:WaitForIt,30s,"+tmpl+"\n")

	polltest.Until(t, "WaitForIt step", func() bool {
		s, _ := p.GetStep()
		return s != ""
	})

	if err := within(t, "Pause", p.Pause); err != nil {
		t.Fatal(err)
	}
	info := within(t, "Info", func() error {
		if info := p.Info(); !slices.Contains(info, "PAUSED") {
			return fmt.Errorf("info = %q, want PAUSED", info)
		}
		return nil
	})
	if info != nil {
		t.Fatal(info)
	}
	within(t, "Stop", func() error { p.Stop(); return nil })
	recv(t, p.ended, "playback end")
}

// Inject while paused keeps the pause and the injected event. The event
// runs after Continue.
func TestPlaybackInjectWhilePaused(t *testing.T) {
	f := &fakeRFB{width: 640, height: 480, pf: clientFormat}
	addr := f.listen(t)

	nested := filepath.Join(t.TempDir(), "nested.kb")
	if err := os.WriteFile(nested, []byte("0:KeyEvent,true,b\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	p := startTestPlayback(t, addr, "3600s:KeyEvent,true,a\n")
	polltest.Until(t, "first step", func() bool {
		s, _ := p.GetStep()
		return s != ""
	})

	if err := within(t, "Pause", p.Pause); err != nil {
		t.Fatal(err)
	}
	if err := within(t, "Inject", func() error { return inject(p, "LoadFile,"+nested) }); err != nil {
		t.Fatal(err)
	}

	// An injected key goes at once. The queued LoadFile waits.
	if err := within(t, "Inject", func() error { return inject(p, "KeyEvent,true,x") }); err != nil {
		t.Fatal(err)
	}
	if k := nextKey(t, f); k.Key != 'x' {
		t.Fatalf("server got %v, want the injected x press", k)
	}
	p.Lock()
	pending := len(p.pending)
	p.Unlock()
	if pending != 1 {
		t.Fatalf("%d injected events wait, want the LoadFile", pending)
	}
	if info := p.Info(); !slices.Contains(info, "PAUSED") {
		t.Fatalf("info after Inject = %q, want PAUSED", info)
	}

	if err := within(t, "Continue", p.Continue); err != nil {
		t.Fatal(err)
	}
	if k := nextKey(t, f); k.Key != 'b' || k.DownFlag != 1 {
		t.Fatalf("server got %v, want the injected b press", k)
	}
	if p.Closed() {
		t.Fatal("playback ended, want it to wait for the next event")
	}
}

// An injected LoadFile path is used as given, not relative to the
// directory of the running file.
func TestPlaybackInjectRelativeLoadFile(t *testing.T) {
	f := &fakeRFB{width: 640, height: 480, pf: clientFormat}
	addr := f.listen(t)

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "nested.kb"), []byte("0:KeyEvent,true,b\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)

	p := startTestPlayback(t, addr, "3600s:KeyEvent,true,a\n")
	polltest.Until(t, "first step", func() bool {
		s, _ := p.GetStep()
		return s != ""
	})

	inject := func() error { return p.InjectEvent(&LoadFileEvent{File: "nested.kb"}) }
	if err := within(t, "Inject", inject); err != nil {
		t.Fatal(err)
	}
	if k := nextKey(t, f); k.Key != 'b' {
		t.Fatalf("server got %v, want b", k)
	}
}

// Step sends the next event at once. The time that it skips does not remain.
func TestPlaybackStep(t *testing.T) {
	f := &fakeRFB{width: 640, height: 480, pf: clientFormat}
	addr := f.listen(t)

	p := startTestPlayback(t, addr, "3600s:KeyEvent,true,a\n3600s:KeyEvent,true,b\n")

	for _, want := range []uint32{'a', 'b'} {
		polltest.Until(t, "step", func() bool {
			s, _ := p.GetStep()
			return strings.HasSuffix(s, string(rune(want)))
		})
		if err := within(t, "Step", p.Step); err != nil {
			t.Fatal(err)
		}
		if k := nextKey(t, f); k.Key != want {
			t.Fatalf("server got %v, want %c", k, want)
		}
	}

	recv(t, p.ended, "playback end")
	if d := remaining(p); d != 0 {
		t.Errorf("remaining at the end = %v, want 0", d)
	}
}

// The server closes the connection during playback, as QEMU does when
// the VM is killed (minimega#1090). The playback stops with no panic.
func TestPlaybackServerClose(t *testing.T) {
	f := &fakeRFB{width: 640, height: 480, pf: clientFormat}
	addr := f.listen(t)

	p := startTestPlayback(t, addr, "3600s:KeyEvent,true,a\n")
	polltest.Until(t, "first step", func() bool {
		s, _ := p.GetStep()
		return s != ""
	})

	f.closeConns()

	polltest.Until(t, "playback stop", p.Closed)
	recv(t, p.ended, "playback end")

	if err := within(t, "Pause", p.Pause); err == nil {
		t.Error("Pause after the close gave no error")
	}
	if err := within(t, "Inject", func() error { return inject(p, "KeyEvent,true,b") }); err == nil {
		t.Error("Inject after the close gave no error")
	}

	path := filepath.Join(t.TempDir(), "nested.kb")
	writeKB(t, path, "0:KeyEvent,true,b\n")
	err := within(t, "Inject", func() error { return inject(p, "LoadFile,"+path) })
	if err == nil || !strings.Contains(err.Error(), "already stopped") {
		t.Errorf("Inject of a file after the close = %v, want an already stopped error", err)
	}
}

// The server stops reading while the writer writes the last event. Stop
// ends the write at its deadline, and the connection closes.
func TestPlaybackStopStalledServer(t *testing.T) {
	stall := make(chan struct{})
	served := make(chan struct{})

	f := &fakeRFB{width: 640, height: 480, pf: clientFormat}
	f.handle = func(c net.Conn, m ClientMessage) error {
		if _, ok := m.(*KeyEvent); ok {
			<-stall
		}
		return nil
	}

	client, server := net.Pipe()
	go func() {
		defer close(served)
		defer server.Close()
		_ = f.serve(server)
	}()
	t.Cleanup(func() {
		close(stall)
		client.Close()
		<-served
	})

	conn, err := newConn(client, time.Now().Add(testTimeout))
	if err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(t.TempDir(), "steps.kb")
	if err := os.WriteFile(path, []byte("0:KeyEvent,true,a\n0:KeyEvent,true,b\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	p := newPlaybackConn("vm", conn)
	p.stopTimeout = 10 * time.Millisecond
	if err := p.Start(path); err != nil {
		t.Fatal(err)
	}

	// The playback stops after the writer takes the last event, and the
	// server does not read that event.
	polltest.Until(t, "playback stop", p.Closed)
	recv(t, p.ended, "playback end")
}

// The time that passes before a pause counts one time, and the time of
// the pause does not count.
func TestPlaybackWaitAfterPause(t *testing.T) {
	f := &fakeRFB{width: 640, height: 480, pf: clientFormat}
	addr := f.listen(t)

	path := filepath.Join(t.TempDir(), "steps.kb")
	if err := os.WriteFile(path, []byte("10s:KeyEvent,true,a\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	p, err := newPlayback("vm", addr)
	if err != nil {
		t.Fatal(err)
	}
	clk := newFakeClock()
	p.clock = clk
	if err := p.Start(path); err != nil {
		p.Conn.Close()
		t.Fatal(err)
	}
	t.Cleanup(p.Stop)

	if d := recv(t, clk.armed, "timer"); d != 10*time.Second {
		t.Fatalf("timer = %v, want 10s", d)
	}

	clk.Advance(3 * time.Second)
	if err := within(t, "Pause", p.Pause); err != nil {
		t.Fatal(err)
	}
	polltest.Until(t, "7s remaining", func() bool { return remaining(p) == 7*time.Second })

	clk.Advance(100 * time.Second)
	if err := within(t, "Continue", p.Continue); err != nil {
		t.Fatal(err)
	}
	if d := recv(t, clk.armed, "timer after Continue"); d != 7*time.Second {
		t.Fatalf("timer after Continue = %v, want 7s", d)
	}
	if d := remaining(p); d != 7*time.Second {
		t.Fatalf("remaining after Continue = %v, want 7s", d)
	}

	clk.Advance(7 * time.Second)
	if k := nextKey(t, f); k.Key != 'a' {
		t.Fatalf("server got %v, want a", k)
	}
	recv(t, p.ended, "playback end")
	if d := remaining(p); d != 0 {
		t.Errorf("remaining at the end = %v, want 0", d)
	}
}

// A line with an invalid event does not count in the remaining duration.
func TestPlaybackRemainingInvalidEvent(t *testing.T) {
	f := &fakeRFB{width: 640, height: 480, pf: clientFormat}
	addr := f.listen(t)

	p := startTestPlayback(t, addr, "1h:NoSuchEvent,1\n0:KeyEvent,true,a\n")
	if k := nextKey(t, f); k.Key != 'a' {
		t.Fatalf("server got %v, want a", k)
	}
	recv(t, p.ended, "playback end")

	if d := remaining(p); d != 0 {
		t.Errorf("remaining at the end = %v, want 0", d)
	}
}

// noiseImage returns a w x h opaque image of random pixels.
func noiseImage(w, h int, seed uint64) *image.RGBA {
	r := rand.New(rand.NewPCG(seed, seed))
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for i := 0; i < len(img.Pix); i += 4 {
		img.Pix[i] = uint8(r.Uint32())
		img.Pix[i+1] = uint8(r.Uint32())
		img.Pix[i+2] = uint8(r.Uint32())
		img.Pix[i+3] = 0xff
	}
	return img
}

// b64PNG returns img as a base64 PNG.
func b64PNG(t testing.TB, img image.Image) string {
	t.Helper()

	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(b.Bytes())
}

// imageRect returns a Raw rectangle at 0,0 with the pixels of img, in
// clientFormat.
func imageRect(img *image.RGBA) []byte {
	w, h := img.Bounds().Dx(), img.Bounds().Dy()
	b := rect(0, 0, uint16(w), uint16(h), RawEncoding)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			c := img.RGBAAt(x, y)
			b = binary.LittleEndian.AppendUint32(b, uint32(c.R)<<16|uint32(c.G)<<8|uint32(c.B))
		}
	}
	return b
}

// A ClickIt line with a base64 template longer than 64 KB is read.
// The template is found, and the click sends a press and then a release.
func TestPlaybackClickItLongLine(t *testing.T) {
	screen := noiseImage(170, 165, 7)
	tmpl := b64PNG(t, screen.SubImage(image.Rect(7, 3, 167, 163)))
	if len(tmpl) <= 64*1024 {
		t.Fatalf("template line has %d bytes, want more than 64 KB", len(tmpl))
	}
	update := fbUpdate(imageRect(screen))

	f := &fakeRFB{width: 170, height: 165, pf: clientFormat}
	f.handle = func(c net.Conn, m ClientMessage) error {
		if _, ok := m.(*FramebufferUpdateRequest); ok {
			_, err := c.Write(update)
			return err
		}
		return nil
	}
	addr := f.listen(t)

	startTestPlayback(t, addr, "0:ClickIt,10s,"+tmpl+"\n")
	recv(t, f.ended, "playback connection end")

	var got []PointerEvent
	for _, m := range drainMessages(f.msgs) {
		if pe, ok := m.(*PointerEvent); ok {
			got = append(got, *pe)
		}
	}
	want := []PointerEvent{
		{ButtonMask: 1, XPosition: 87, YPosition: 83},
		{ButtonMask: 0, XPosition: 87, YPosition: 83},
	}
	if !slices.Equal(got, want) {
		t.Errorf("server got %+v, want %+v", got, want)
	}
}

// A stop during a long template match ends the playback goroutine soon.
func TestPlaybackStopDuringMatch(t *testing.T) {
	logs := captureLog(t)

	// a white template on a black screen: the match checks each position
	// and takes minutes, but it checks the stop on each row
	const w, h = 576, 4800
	update := fbUpdate(append(rect(0, 0, w, h, RawEncoding), make([]byte, w*h*4)...))
	tmpl := image.NewRGBA(image.Rect(0, 0, 512, 1024))
	for i := range tmpl.Pix {
		tmpl.Pix[i] = 0xff
	}

	f := &fakeRFB{width: w, height: h, pf: clientFormat}
	f.handle = func(c net.Conn, m ClientMessage) error {
		if _, ok := m.(*FramebufferUpdateRequest); ok {
			_, err := c.Write(update)
			return err
		}
		return nil
	}
	addr := f.listen(t)

	p := startTestPlayback(t, addr, "0:WaitForIt,1h,"+b64PNG(t, tmpl)+"\n")
	polltest.Until(t, "template match", func() bool { return len(logs.lines("playback vm got screenshot")) != 0 })

	p.Stop()
	polltest.Until(t, "playback goroutine end", func() bool {
		p.Lock()
		defer p.Unlock()
		return p.file == nil
	})
}

// Playback skips the lines that are not events, and the remaining duration
// does not count them.
func TestPlayFileSkipsLines(t *testing.T) {
	path := filepath.Join(t.TempDir(), "steps.kb")
	writeKB(t, path, "#1s:KeyEvent,true,c\n"+
		"5s:KeyEvent,true,a\n"+
		"no colon\n"+
		"\n"+
		"later:KeyEvent,true,d\n"+
		"1s:KeyEvent,false,a\n")

	got, left, err := playKB(t, path)
	if err != nil {
		t.Fatal(err)
	}
	if want := encode(t, &KeyEvent{DownFlag: 1, Key: 'a'}, &KeyEvent{Key: 'a'}); !bytes.Equal(got, want) {
		t.Errorf("server got % x, want % x", got, want)
	}
	if left != 0 {
		t.Errorf("remaining at the end = %v, want 0", left)
	}
}

// A LoadFile is relative to the folder of its file. An error in a nested file
// ends the playback, and the events after it are not sent. Each file that is
// more than 10 levels deep gives a warning.
func TestPlayFileNested(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, lines := range map[string]string{
		"relative.kb":  "0:LoadFile,sub/child.kb\n0:KeyEvent,true,b\n",
		"sub/child.kb": "0:LoadFile,grand.kb\n",
		"sub/grand.kb": "0:KeyEvent,true,a\n",
		"missing.kb":   "0:KeyEvent,true,a\n0:LoadFile,none.kb\n0:KeyEvent,true,b\n",
		"folder.kb":    "0:KeyEvent,true,a\n0:LoadFile,sub\n0:KeyEvent,true,b\n",
		"self.kb":      "0:KeyEvent,true,a\n0:LoadFile,self.kb\n0:KeyEvent,true,b\n",
	} {
		writeKB(t, filepath.Join(dir, name), lines)
	}

	a, b := encode(t, &KeyEvent{DownFlag: 1, Key: 'a'}), encode(t, &KeyEvent{DownFlag: 1, Key: 'b'})

	tests := []struct {
		file  string
		want  []byte
		err   string // empty means no error
		warns int
	}{
		{"relative.kb", slices.Concat(a, b), "", 0},
		{"missing.kb", a, "none.kb: no such file", 0},
		{"folder.kb", a, "is a directory", 0},
		{"self.kb", bytes.Repeat(a, 100), "too many recursive LoadFiles", 90},
	}

	for _, tt := range tests {
		t.Run(tt.file, func(t *testing.T) {
			logs := captureLog(t)
			got, _, err := playKB(t, filepath.Join(dir, tt.file))
			if tt.err == "" && err != nil {
				t.Errorf("playFile: %v", err)
			}
			if tt.err != "" && (err == nil || !strings.Contains(err.Error(), tt.err)) {
				t.Errorf("playFile = %v, want an error with %q", err, tt.err)
			}
			if !bytes.Equal(got, tt.want) {
				t.Errorf("server got % x, want % x", got, tt.want)
			}
			if n := len(logs.lines("WARN", "recursive LoadFiles")); n != tt.warns {
				t.Errorf("got %d recursion warnings, want %d", n, tt.warns)
			}
		})
	}
}

// The error of a playback goes to the log.
func TestPlaybackLogsError(t *testing.T) {
	logs := captureLog(t)
	f := &fakeRFB{width: 640, height: 480, pf: clientFormat}

	p := startTestPlayback(t, f.listen(t), "0:LoadFile,missing.kb\n")
	recv(t, p.ended, "playback end")

	if l := logs.lines("ERROR", "playback vm failed", "missing.kb"); len(l) != 1 {
		t.Errorf("got %d error lines, want 1: %q", len(l), logs.lines("ERROR"))
	}
}

// An error in an injected file ends the playback, as an error in the file of
// the playback does.
func TestPlaybackInjectError(t *testing.T) {
	logs := captureLog(t)
	f := &fakeRFB{width: 640, height: 480, pf: clientFormat}

	path := filepath.Join(t.TempDir(), "bad.kb")
	writeKB(t, path, "0:LoadFile,missing.kb\n")

	p := startTestPlayback(t, f.listen(t), "3600s:KeyEvent,true,a\n")
	if err := within(t, "Inject", func() error { return inject(p, "LoadFile,"+path) }); err != nil {
		t.Fatal(err)
	}
	recv(t, p.ended, "playback end")

	if l := logs.lines("ERROR", "playback vm failed", "missing.kb"); len(l) != 1 {
		t.Errorf("got %d error lines, want 1: %q", len(l), logs.lines("ERROR"))
	}
}

// setWaitForItRetry changes waitForItRetry for the test.
func setWaitForItRetry(t *testing.T, d time.Duration) {
	t.Helper()

	old := waitForItRetry
	waitForItRetry = d
	t.Cleanup(func() { waitForItRetry = old })
}

// A ClickIt asks for screenshots until one has the template.
func TestPlaybackWaitForItRetry(t *testing.T) {
	setWaitForItRetry(t, time.Millisecond)

	right := noiseImage(20, 16, 1)
	screens := [][]byte{fbUpdate(imageRect(noiseImage(20, 16, 2))), fbUpdate(imageRect(right))}

	f := &fakeRFB{width: 20, height: 16, pf: clientFormat}
	f.handle = func(c net.Conn, m ClientMessage) error {
		if _, ok := m.(*FramebufferUpdateRequest); !ok || len(screens) == 0 {
			return nil
		}
		_, err := c.Write(screens[0])
		screens = screens[1:]
		return err
	}

	startTestPlayback(t, f.listen(t), "0:ClickIt,30s,"+b64PNG(t, right.SubImage(image.Rect(5, 7, 11, 11)))+"\n")
	recv(t, f.ended, "playback connection end")

	msgs := drainMessages(f.msgs)
	want := []ClientMessage{
		&FramebufferUpdateRequest{Width: 20, Height: 16},
		&FramebufferUpdateRequest{Width: 20, Height: 16},
		&PointerEvent{ButtonMask: 1, XPosition: 8, YPosition: 9},
		&PointerEvent{XPosition: 8, YPosition: 9},
	}
	// SetPixelFormat and SetEncodings of the handshake come first
	if diff := cmp.Diff(want, msgs[min(2, len(msgs)):]); diff != "" {
		t.Errorf("client messages (-want +got):\n%s", diff)
	}
}

// A WaitForIt ends at its timeout while it waits for a screenshot, and while
// it waits for the next try.
func TestPlaybackWaitForItTimeout(t *testing.T) {
	setWaitForItRetry(t, time.Hour)

	wrong := fbUpdate(imageRect(noiseImage(20, 16, 2)))
	line := "0:WaitForIt,50ms," + b64PNG(t, noiseImage(4, 4, 1)) + "\n0:KeyEvent,true,a\n"

	for _, tt := range []struct {
		name  string
		reply []byte
	}{
		{"no screenshot", nil},
		{"wrong screenshot", wrong},
	} {
		t.Run(tt.name, func(t *testing.T) {
			logs := captureLog(t)

			f := &fakeRFB{width: 20, height: 16, pf: clientFormat}
			f.handle = func(c net.Conn, m ClientMessage) error {
				if _, ok := m.(*FramebufferUpdateRequest); ok && tt.reply != nil {
					_, err := c.Write(tt.reply)
					return err
				}
				return nil
			}

			p := startTestPlayback(t, f.listen(t), line)
			recv(t, p.ended, "playback end")

			if l := logs.lines("ERROR", "timeout waiting for"); len(l) != 1 {
				t.Errorf("got %d timeout lines, want 1: %q", len(l), logs.lines("ERROR"))
			}
			recv(t, f.ended, "playback connection end")
			for _, m := range drainMessages(f.msgs) {
				if _, ok := m.(*KeyEvent); ok {
					t.Errorf("server got %v after the timeout", m)
				}
			}
		})
	}
}

// An injected ClickIt runs while the playback waits for its next event.
func TestPlaybackInjectClickIt(t *testing.T) {
	screen := noiseImage(20, 16, 1)
	update := fbUpdate(imageRect(screen))

	f := &fakeRFB{width: 20, height: 16, pf: clientFormat}
	f.handle = func(c net.Conn, m ClientMessage) error {
		if _, ok := m.(*FramebufferUpdateRequest); ok {
			_, err := c.Write(update)
			return err
		}
		return nil
	}

	p := startTestPlayback(t, f.listen(t), "3600s:KeyEvent,true,a\n")
	cmd := "ClickIt,30s," + b64PNG(t, screen.SubImage(image.Rect(2, 3, 8, 7)))
	if err := within(t, "Inject", func() error { return inject(p, cmd) }); err != nil {
		t.Fatal(err)
	}

	var got []PointerEvent
	for len(got) < 2 {
		if pe, ok := recv(t, f.msgs, "click").(*PointerEvent); ok {
			got = append(got, *pe)
		}
	}
	want := []PointerEvent{{ButtonMask: 1, XPosition: 5, YPosition: 5}, {XPosition: 5, YPosition: 5}}
	if !slices.Equal(got, want) {
		t.Errorf("server got %+v, want %+v", got, want)
	}
	if p.Closed() {
		t.Error("playback ended after the injected ClickIt, want it to wait for the next event")
	}
}

// selectsIn reports whether a goroutine waits in a select of the function fn.
func selectsIn(fn string) bool {
	buf := make([]byte, 1<<20)
	for _, g := range strings.Split(string(buf[:runtime.Stack(buf, true)]), "\n\n") {
		lines := strings.SplitN(g, "\n", 3)
		if len(lines) > 1 && strings.Contains(lines[0], "[select") && strings.Contains(lines[1], fn) {
			return true
		}
	}
	return false
}

// A stop ends a playback that is paused.
func TestPlaybackStopWhilePaused(t *testing.T) {
	f := &fakeRFB{width: 640, height: 480, pf: clientFormat}
	p := startTestPlayback(t, f.listen(t), "3600s:KeyEvent,true,a\n")
	polltest.Until(t, "first step", func() bool {
		s, _ := p.GetStep()
		return s != ""
	})

	if err := within(t, "Pause", p.Pause); err != nil {
		t.Fatal(err)
	}
	// a stop before the goroutine holds takes a different path
	polltest.Until(t, "hold of the playback goroutine", func() bool { return selectsIn("(*playback).control(") })

	p.Stop()
	recv(t, p.ended, "playback end")
	polltest.Until(t, "playback goroutine end", func() bool {
		p.Lock()
		defer p.Unlock()
		return p.file == nil
	})
}

// A failed write of an event ends the playback, and it is logged one time.
func TestPlaybackWriteError(t *testing.T) {
	logs := captureLog(t)

	path := filepath.Join(t.TempDir(), "steps.kb")
	writeKB(t, path, "0:KeyEvent,true,a\n3600s:KeyEvent,true,b\n")

	pr, _ := io.Pipe()
	sc := &scriptConn{r: pr, failAt: 1}
	p := newPlaybackConn("vm", &Conn{Conn: sc, r: bufio.NewReader(sc)})
	if err := p.Start(path); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Stop)

	recv(t, p.ended, "playback end")
	if !p.Closed() {
		t.Error("playback still runs after the write error")
	}
	if l := logs.lines("ERROR", "unable to write vnc event", errWriteLimit.Error()); len(l) != 1 {
		t.Errorf("got %d write error lines, want 1: %q", len(l), logs.lines("ERROR"))
	}
	if sc.closed != 1 || len(sc.writes) != 1 {
		t.Errorf("connection has %d writes and %d closes, want 1 and 1", len(sc.writes), sc.closed)
	}
}

// Playback sends the events of the good lines, in order, and skips all other
// lines.
func FuzzPlayFile(f *testing.F) {
	session, err := os.ReadFile(filepath.Join("testdata", "novnc-1.7.0-session.kb"))
	if err != nil {
		f.Fatal(err)
	}
	var timed strings.Builder
	for line := range strings.Lines(string(session)) {
		timed.WriteString("0:" + line)
	}
	f.Add(timed.String())

	paste, err := os.ReadFile(filepath.Join("testdata", "paste-sample.kb"))
	if err != nil {
		f.Fatal(err)
	}
	f.Add(string(paste))

	f.Add("# comment\n#1s:KeyEvent,true,a\n\n1s:KeyEvent,true,b\n")
	f.Add("later:KeyEvent,true,a\n1s:KeyEvent,maybe,a\n1h:Bogus\n5:KeyEvent,true,b")
	f.Add("1ms:KeyEvent,true,a\r\n1ms:KeyEvent,false,a\r\n")
	f.Add("0:PointerEvent,511,1,2\n")

	path := filepath.Join(f.TempDir(), "steps.kb")

	f.Fuzz(func(t *testing.T, in string) {
		// these events open files and wait
		for _, s := range []string{"LoadFile", "WaitForIt", "ClickIt"} {
			if strings.Contains(in, s) {
				return
			}
		}

		var want []byte
		for _, line := range strings.Split(in, "\n") {
			if strings.HasPrefix(line, "-") {
				return // no recording has a negative duration
			}

			delay, cmd, ok := strings.Cut(strings.TrimSuffix(line, "\r"), ":")
			if !ok || strings.HasPrefix(delay, "#") {
				continue
			}
			if _, err := parseDuration(delay); err != nil {
				continue
			}
			if e, err := parseEvent(cmd); err == nil {
				want = append(want, encode(t, e.(Event))...)
			}
		}

		if err := os.WriteFile(path, []byte(in), 0o600); err != nil {
			t.Fatal(err)
		}
		got, left, err := playKB(t, path)
		if err != nil {
			t.Fatalf("playFile: %v", err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("server got % x, want % x", got, want)
		}
		if left != 0 {
			t.Fatalf("remaining at the end = %v, want 0", left)
		}
	})
}
