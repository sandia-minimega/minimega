// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package vnc

import (
	"errors"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
)

func writeKB(t *testing.T, path, lines string) {
	t.Helper()

	if err := os.WriteFile(path, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
}

// newTestPlayer returns a Player with base and a paste directory that the
// test can check. Cleanup stops all playbacks.
func newTestPlayer(t *testing.T, base string) *Player {
	t.Helper()

	p := NewPlayer(base)
	p.tmpDir = t.TempDir()
	t.Cleanup(p.Clear)

	return p
}

// pasteFiles returns the names of the paste files of p.
func pasteFiles(t testing.TB, p *Player) []string {
	t.Helper()

	entries, err := os.ReadDir(p.tmpDir)
	if err != nil {
		t.Fatal(err)
	}

	var res []string
	for _, e := range entries {
		res = append(res, e.Name())
	}
	return res
}

// pasteQueues returns the count of VMs that have a paste queue in p.
func pasteQueues(p *Player) int {
	p.mu.Lock()
	defer p.mu.Unlock()

	return len(p.pastes)
}

// closedAddr returns a loopback address that refuses connections.
func closedAddr(t *testing.T) string {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	return ln.Addr().String()
}

var errDial = errors.New("dial failed")

// dialOnePipe makes the first dial connect to f through a net.Pipe, so that a
// write waits until f reads it. Each later dial fails with errDial.
func dialOnePipe(t *testing.T, f *fakeRFB) {
	t.Helper()

	var dials atomic.Int32
	var served sync.WaitGroup
	old := dialTCP
	t.Cleanup(func() {
		served.Wait()
		dialTCP = old
	})
	dialTCP = func(string, time.Time) (net.Conn, error) {
		if dials.Add(1) > 1 {
			return nil, errDial
		}

		client, server := net.Pipe()
		served.Add(1)
		go func() {
			defer served.Done()
			defer server.Close()
			_ = f.serve(server)
		}()
		return client, nil
	}
}

// keyName returns the kb name of a key event, with "+" for a press and "-"
// for a release.
func keyName(k *KeyEvent) string {
	name, err := xKeysymToString(k.Key)
	if err != nil {
		name = err.Error()
	}
	if k.DownFlag != 0 {
		return "+" + name
	}
	return "-" + name
}

// An injected LoadFile with no playback starts a playback, and a
// relative path resolves against the base directory.
func TestPlayerInjectLoadFileNoPlayback(t *testing.T) {
	f := &fakeRFB{width: 640, height: 480, pf: clientFormat}
	addr := f.listen(t)

	base := t.TempDir()
	writeKB(t, filepath.Join(base, "steps.kb"), "0:KeyEvent,true,a\n")

	p := newTestPlayer(t, base)
	if err := within(t, "Inject", func() error { return p.Inject("vm", addr, "LoadFile,steps.kb") }); err != nil {
		t.Fatal(err)
	}
	if k := nextKey(t, f); k.Key != 'a' {
		t.Fatalf("server got %v, want a", k)
	}
}

// An injected LoadFile with a running playback plays the file. A
// relative path resolves against the base directory.
func TestPlayerInjectLoadFileRunning(t *testing.T) {
	f := &fakeRFB{width: 640, height: 480, pf: clientFormat}
	addr := f.listen(t)

	base := t.TempDir()
	writeKB(t, filepath.Join(base, "long.kb"), "3600s:KeyEvent,true,a\n")
	writeKB(t, filepath.Join(base, "nested.kb"), "0:KeyEvent,true,b\n")

	p := newTestPlayer(t, base)
	if err := p.Playback("vm", addr, filepath.Join(base, "long.kb")); err != nil {
		t.Fatal(err)
	}
	polltest.Until(t, "first step", func() bool {
		s, _ := p.GetStep("vm")
		return s != ""
	})

	if err := within(t, "Inject", func() error { return p.Inject("vm", addr, "LoadFile,nested.kb") }); err != nil {
		t.Fatal(err)
	}
	if k := nextKey(t, f); k.Key != 'b' {
		t.Fatalf("server got %v, want b", k)
	}
	if len(p.Info()) != 1 {
		t.Fatalf("info = %q, want the running playback", p.Info())
	}

	if err := within(t, "Inject", func() error { return p.Inject("vm", addr, "LoadFile,missing.kb") }); err == nil {
		t.Error("Inject of a missing file gave no error")
	}

	// The inject of a folder gave no error, and it ended the playback.
	err := within(t, "Inject", func() error { return p.Inject("vm", addr, "LoadFile,"+base) })
	if err == nil || !strings.Contains(err.Error(), "is a directory") {
		t.Errorf("Inject of a folder = %v, want an is a directory error", err)
	}
	if err := within(t, "Inject", func() error { return p.Inject("vm", addr, "LoadFile,nested.kb") }); err != nil {
		t.Fatal(err)
	}
	if k := nextKey(t, f); k.Key != 'b' {
		t.Fatalf("server got %v, want b", k)
	}
	if len(p.Info()) != 1 {
		t.Fatalf("info after the inject of a folder = %q, want the running playback", p.Info())
	}
}

// A failed Start leaves no playback and no open connection. A missing
// file gives an error. The playback of a folder gave no error.
func TestPlayerPlaybackMissingFile(t *testing.T) {
	dir := t.TempDir()

	for _, tt := range []struct {
		name, path, want string
	}{
		{"missing file", filepath.Join(dir, "missing.kb"), "no such file"},
		{"folder", dir, "is a directory"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeRFB{width: 640, height: 480, pf: clientFormat}
			addr := f.listen(t)

			p := newTestPlayer(t, "")
			err := within(t, "Playback", func() error { return p.Playback("vm", addr, tt.path) })
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Playback = %v, want an error with %q", err, tt.want)
			}
			if info := p.Info(); len(info) != 0 {
				t.Errorf("info = %q, want no playback", info)
			}
			polltest.Until(t, "no open connection", func() bool { return f.active.Load() == 0 })
		})
	}
}

// Paste types printable ASCII, Tab, and Enter, skips other characters,
// and logs one warning with the count. The pasted text is not logged.
func TestPlayerPasteKeys(t *testing.T) {
	logs := captureLog(t)

	f := &fakeRFB{width: 640, height: 480, pf: clientFormat}
	addr := f.listen(t)

	p := newTestPlayer(t, "")

	// "paté" is what the shim gives for the Latin-1 bytes "pat\xe9".
	text := "\naB~\t\r\nx\ny\r" + latin1([]byte("pat\xe9")) + "€\x01"
	if err := within(t, "Paste", func() error { return p.Paste("vm-paste", addr, text) }); err != nil {
		t.Fatal(err)
	}

	want := []string{
		"+Return", "-Return",
		"+a", "-a",
		"+Shift_L", "+B", "-B", "-Shift_L",
		"+Shift_L", "+asciitilde", "-asciitilde", "-Shift_L",
		"+Tab", "-Tab",
		"+Return", "-Return",
		"+x", "-x",
		"+Return", "-Return",
		"+y", "-y",
		"+Return", "-Return",
		"+p", "-p", "+a", "-a", "+t", "-t",
	}
	var got []string
	for range want {
		got = append(got, keyName(nextKey(t, f)))
	}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("keys = %q\nwant   %q", got, want)
	}

	recv(t, f.ended, "paste connection end")
	polltest.Until(t, "paste file removal", func() bool { return len(pasteFiles(t, p)) == 0 })

	if l := logs.lines("WARN", "vm-paste", "skipped 3 of 17 characters"); len(l) != 1 {
		t.Errorf("got %d skip warnings, want 1: %q", len(l), logs.lines("vm-paste"))
	}
	if l := logs.lines("DEBUG", "vm-paste", "paste of 17 characters"); len(l) != 1 {
		t.Errorf("paste length is not logged: %q", logs.lines("vm-paste"))
	}
	for _, s := range []string{"aB~", "paté", "KeyEvent"} {
		if l := logs.lines(s); len(l) != 0 {
			t.Errorf("log has the pasted text %q: %q", s, l)
		}
	}
}

// Pastes to one VM are typed in order, and the events are paced. A paste after
// the end of the queue is typed too.
func TestPlayerPasteQueue(t *testing.T) {
	logs := captureLog(t)

	f := &fakeRFB{width: 640, height: 480, pf: clientFormat}
	keys := make(chan time.Time, 64)
	f.handle = func(c net.Conn, m ClientMessage) error {
		if _, ok := m.(*KeyEvent); ok {
			keys <- time.Now()
		}
		return nil
	}
	addr := f.listen(t)

	p := newTestPlayer(t, "")
	for _, s := range []string{"ab", "cd", "ef"} {
		if err := within(t, "Paste", func() error { return p.Paste("vm", addr, s) }); err != nil {
			t.Fatalf("paste %q: %v", s, err)
		}
	}

	var got []string
	for i := 0; i < 12; i++ {
		got = append(got, keyName(nextKey(t, f)))
	}
	if want := "+a -a +b -b +c -c +d -d +e -e +f -f"; strings.Join(got, " ") != want {
		t.Errorf("keys = %q, want %q", got, want)
	}

	first := recv(t, keys, "key time")
	var last time.Time
	for i := 1; i < 12; i++ {
		last = recv(t, keys, "key time")
	}
	if d, min := last.Sub(first), 10*pasteKeyDelay; d < min {
		t.Errorf("12 key events took %v, want at least %v", d, min)
	}

	polltest.Until(t, "end of the paste queue", func() bool { return pasteQueues(p) == 0 })
	if files := pasteFiles(t, p); len(files) != 0 {
		t.Errorf("paste files after the queue = %q, want none", files)
	}
	if l := logs.lines("WARN"); len(l) != 0 {
		t.Errorf("warnings for pastes with no error: %q", l)
	}

	if err := within(t, "Paste", func() error { return p.Paste("vm", addr, "g") }); err != nil {
		t.Fatal(err)
	}
	if k := keyName(nextKey(t, f)); k != "+g" {
		t.Errorf("server got %v after the queue, want +g", k)
	}
}

// The paste file is removed when the playback fails, when it is
// stopped, and when the queue is cleared.
func TestPlayerPasteFileRemoved(t *testing.T) {
	t.Run("dial failure", func(t *testing.T) {
		addr := closedAddr(t)

		p := newTestPlayer(t, "")
		if err := within(t, "Paste", func() error { return p.Paste("vm", addr, "abc") }); err == nil {
			t.Error("Paste to a closed port gave no error")
		}
		polltest.Until(t, "paste file removal", func() bool { return len(pasteFiles(t, p)) == 0 })
		if info := p.Info(); len(info) != 0 {
			t.Errorf("info = %q, want no playback", info)
		}
	})

	t.Run("stop", func(t *testing.T) {
		f := &fakeRFB{width: 640, height: 480, pf: clientFormat}
		addr := f.listen(t)

		p := newTestPlayer(t, "")
		for i := 0; i < 3; i++ {
			if err := within(t, "Paste", func() error { return p.Paste("vm", addr, strings.Repeat("a", 500)) }); err != nil {
				t.Fatal(err)
			}
		}
		nextKey(t, f)

		if err := within(t, "Stop", func() error { return p.Stop("vm") }); err != nil {
			t.Fatal(err)
		}
		polltest.Until(t, "paste file removal", func() bool { return len(pasteFiles(t, p)) == 0 })
		polltest.Until(t, "no playback", func() bool { return len(p.Info()) == 0 })
		recv(t, f.ended, "paste connection end")
		if n := f.active.Load(); n != 0 {
			t.Errorf("%d open connections after Stop, want 0", n)
		}
	})

	t.Run("clear", func(t *testing.T) {
		f := &fakeRFB{width: 640, height: 480, pf: clientFormat}
		addr := f.listen(t)

		p := newTestPlayer(t, "")
		for i := 0; i < 3; i++ {
			if err := within(t, "Paste", func() error { return p.Paste("vm", addr, strings.Repeat("a", 500)) }); err != nil {
				t.Fatal(err)
			}
		}
		nextKey(t, f)

		within(t, "Clear", func() error { p.Clear(); return nil })
		polltest.Until(t, "paste file removal", func() bool { return len(pasteFiles(t, p)) == 0 })
		polltest.Until(t, "no open connection", func() bool { return f.active.Load() == 0 })
	})

	t.Run("no paste directory", func(t *testing.T) {
		f := &fakeRFB{width: 640, height: 480, pf: clientFormat}
		addr := f.listen(t)

		p := newTestPlayer(t, "")
		p.tmpDir = filepath.Join(p.tmpDir, "missing")
		if err := within(t, "Paste", func() error { return p.Paste("vm", addr, "abc") }); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("Paste with no paste directory = %v, want fs.ErrNotExist", err)
		}
		if n := f.connCount(); n != 0 {
			t.Errorf("%d connections, want 0", n)
		}
	})

	t.Run("other playback", func(t *testing.T) {
		f := &fakeRFB{width: 640, height: 480, pf: clientFormat}
		addr := f.listen(t)

		dir := t.TempDir()
		writeKB(t, filepath.Join(dir, "long.kb"), "3600s:KeyEvent,true,a\n")

		p := newTestPlayer(t, "")
		if err := p.Playback("vm", addr, filepath.Join(dir, "long.kb")); err != nil {
			t.Fatal(err)
		}
		if err := within(t, "Paste", func() error { return p.Paste("vm", addr, "abc") }); err == nil {
			t.Error("Paste during a kb playback gave no error")
		}
		if files := pasteFiles(t, p); len(files) != 0 {
			t.Errorf("paste files = %q, want none", files)
		}
	})
}

// A paste with no characters to type fails during a kb playback, as a paste
// with keys does. During another paste, it gives no error.
func TestPlayerPasteNoTypedDuringPlayback(t *testing.T) {
	f := &fakeRFB{width: 640, height: 480, pf: clientFormat}
	addr := f.listen(t)

	dir := t.TempDir()
	writeKB(t, filepath.Join(dir, "long.kb"), "3600s:KeyEvent,true,a\n")

	p := newTestPlayer(t, "")
	if err := p.Playback("vm", addr, filepath.Join(dir, "long.kb")); err != nil {
		t.Fatal(err)
	}
	err := within(t, "Paste", func() error { return p.Paste("vm", addr, "é") })
	if err == nil || !strings.Contains(err.Error(), "already playing") {
		t.Errorf("Paste of no typed characters during a kb playback = %v, want an already playing error", err)
	}

	if err := within(t, "Paste", func() error { return p.Paste("vm-2", addr, strings.Repeat("a", 500)) }); err != nil {
		t.Fatal(err)
	}
	if err := within(t, "Paste", func() error { return p.Paste("vm-2", addr, "é") }); err != nil {
		t.Errorf("Paste of no typed characters during a paste: %v", err)
	}
	if err := within(t, "Paste", func() error { return p.Paste("vm-3", addr, "é") }); err != nil {
		t.Errorf("Paste of no typed characters with no playback: %v", err)
	}
}

// A paste above maxPasteChars gives an error and writes no file. A paste at
// the limit starts.
func TestPlayerPasteCharLimit(t *testing.T) {
	f := &fakeRFB{width: 640, height: 480, pf: clientFormat}
	addr := f.listen(t)

	p := newTestPlayer(t, "")
	err := within(t, "Paste", func() error { return p.Paste("vm", addr, strings.Repeat("a", maxPasteChars+1)) })
	if err == nil || !strings.Contains(err.Error(), "limit") {
		t.Errorf("Paste of %d characters gave %v, want a limit error", maxPasteChars+1, err)
	}
	if files := pasteFiles(t, p); len(files) != 0 {
		t.Errorf("paste files = %q, want none", files)
	}
	if n := f.active.Load(); n != 0 {
		t.Errorf("%d open connections, want 0", n)
	}

	if err := within(t, "Paste", func() error { return p.Paste("vm", addr, strings.Repeat("a", maxPasteChars)) }); err != nil {
		t.Errorf("Paste of %d characters: %v", maxPasteChars, err)
	}
}

// A VM has at most maxQueuedPastes pastes that wait. A paste above the cap
// gives an error and writes no file.
func TestPlayerPasteQueueLimit(t *testing.T) {
	f := &fakeRFB{width: 640, height: 480, pf: clientFormat}
	addr := f.listen(t)

	p := newTestPlayer(t, "")
	for i := 0; i < maxQueuedPastes+1; i++ {
		if err := within(t, "Paste", func() error { return p.Paste("vm", addr, strings.Repeat("a", 500)) }); err != nil {
			t.Fatalf("paste %d: %v", i, err)
		}
	}

	// a try to write a file gives a different error
	dir := p.tmpDir
	p.tmpDir = filepath.Join(dir, "missing")
	err := within(t, "Paste", func() error { return p.Paste("vm", addr, "b") })
	p.tmpDir = dir
	if !errors.Is(err, errPasteQueueFull) {
		t.Errorf("Paste to a full queue gave %v, want a queue full error", err)
	}
	if files := pasteFiles(t, p); len(files) != maxQueuedPastes+1 {
		t.Errorf("got %d paste files, want %d", len(files), maxQueuedPastes+1)
	}

	// another VM has its own queue
	if err := within(t, "Paste", func() error { return p.Paste("vm-2", addr, "c") }); err != nil {
		t.Errorf("paste to another VM: %v", err)
	}
}

// When one more paste can wait, only one of the pastes that come at the same
// time waits. The others give an error, and their files are removed.
func TestPlayerPasteQueueLimitConcurrent(t *testing.T) {
	f := &fakeRFB{width: 640, height: 480, pf: clientFormat}
	addr := f.listen(t)

	p := newTestPlayer(t, "")
	for i := 0; i < maxQueuedPastes; i++ {
		if err := within(t, "Paste", func() error { return p.Paste("vm", addr, strings.Repeat("a", 2000)) }); err != nil {
			t.Fatalf("paste %d: %v", i, err)
		}
	}

	// the write of a long file lets each paste start before one waits
	const n = 4
	text := strings.Repeat("b", 10000)
	start := make(chan struct{})
	res := make(chan error, n)
	for range n {
		go func() {
			<-start
			res <- p.Paste("vm", addr, text)
		}()
	}
	close(start)

	var refused int
	for range n {
		if err := recv(t, res, "Paste"); errors.Is(err, errPasteQueueFull) {
			refused++
		} else if err != nil {
			t.Errorf("Paste: %v", err)
		}
	}
	if refused != n-1 {
		t.Errorf("%d of %d pastes were refused, want %d", refused, n, n-1)
	}
	if files := pasteFiles(t, p); len(files) != maxQueuedPastes+1 {
		t.Errorf("got %d paste files, want %d", len(files), maxQueuedPastes+1)
	}
}

// writePasteFile streams the kb lines. testdata/paste-sample.kb is the
// output of the earlier code, which joined a slice of lines.
func TestWritePasteFileSample(t *testing.T) {
	var ascii []byte
	for c := byte(0x20); c < 0x7f; c++ {
		ascii = append(ascii, c)
	}
	text := "aB~\t\r\nx\ny\r" + latin1([]byte("pat\xe9")) + "€\x01" + string(ascii) + "\r\n"

	want, err := os.ReadFile(filepath.Join("testdata", "paste-sample.kb"))
	if err != nil {
		t.Fatal(err)
	}

	name, typed, skipped, err := writePasteFile(t.TempDir(), text)
	if err != nil {
		t.Fatal(err)
	}
	if typed != 108 || skipped != 3 {
		t.Errorf("typed, skipped = %d, %d; want 108, 3", typed, skipped)
	}

	got, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Errorf("paste file differs from testdata/paste-sample.kb:\n%s", got)
	}

	dir := t.TempDir()
	if name, typed, _, err := writePasteFile(dir, "\x01€"); err != nil || name != "" || typed != 0 {
		t.Errorf("paste of no typed characters = %q, %d, %v; want no file", name, typed, err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("files after a paste of no typed characters: %v", entries)
	}
}

// An inject and a stop right after a playback starts must not deadlock or
// leave the playback behind.
func TestPlayerInjectRightAfterStart(t *testing.T) {
	f := &fakeRFB{width: 640, height: 480, pf: clientFormat}
	addr := f.listen(t)

	base := t.TempDir()
	writeKB(t, filepath.Join(base, "parent.kb"), "30s:KeyEvent,true,z\n")
	writeKB(t, filepath.Join(base, "child.kb"), "30s:KeyEvent,true,c\n")

	p := newTestPlayer(t, base)
	// fakeRFB buffers 64 connection ends, so stay under that.
	for i := 0; i < 50; i++ {
		if err := p.Playback("vm", addr, filepath.Join(base, "parent.kb")); err != nil {
			t.Fatal(err)
		}
		if err := within(t, "Inject", func() error { return p.Inject("vm", addr, "LoadFile,child.kb") }); err != nil {
			t.Fatal(err)
		}
		if err := within(t, "Stop", func() error { return p.Stop("vm") }); err != nil {
			t.Fatal(err)
		}
	}
}

// gatedRFB starts f on a loopback port. It accepts at most n connections,
// and the server sends its version only after open is called. Each accept
// sends a value on the returned channel.
func gatedRFB(t *testing.T, f *fakeRFB, n int) (string, <-chan struct{}, func()) {
	t.Helper()

	f.msgs = make(chan ClientMessage, 4096)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	gate := make(chan struct{})
	var once sync.Once
	open := func() { once.Do(func() { close(gate) }) }

	accepted := make(chan struct{}, n)
	var served sync.WaitGroup
	served.Add(n)
	go func() {
		for i := 0; i < n; i++ {
			c, err := ln.Accept()
			if err != nil {
				served.Add(i - n)
				return
			}
			f.mu.Lock()
			f.conns = append(f.conns, c)
			f.mu.Unlock()
			f.active.Add(1)
			accepted <- struct{}{}

			go func() {
				defer served.Done()
				defer f.active.Add(-1)
				defer c.Close()

				<-gate
				_ = f.serve(c)
			}()
		}
	}()
	t.Cleanup(func() {
		open()
		ln.Close()
		f.closeConns()
		served.Wait()
	})

	return ln.Addr().String(), accepted, open
}

// A Player dials without its lock. A slow dial does not block the other
// calls, and a second start of the same id is refused at once.
func TestPlayerSlowDial(t *testing.T) {
	f := &fakeRFB{width: 640, height: 480, pf: clientFormat}
	addr, accepted, open := gatedRFB(t, f, 1)

	path := filepath.Join(t.TempDir(), "long.kb")
	writeKB(t, path, "3600s:KeyEvent,true,a\n")

	p := newTestPlayer(t, "")
	res := make(chan error, 1)
	go func() { res <- p.Playback("vm", addr, path) }()
	recv(t, accepted, "dial")

	if err := within(t, "Stop", func() error { return p.Stop("vm-2") }); !errors.Is(err, ErrPlaybackNotFound) {
		t.Errorf("Stop during a dial = %v, want ErrPlaybackNotFound", err)
	}
	if info := within(t, "Info", func() error { p.Info(); return nil }); info != nil {
		t.Fatal(info)
	}
	err := within(t, "second Playback", func() error { return p.Playback("vm", addr, path) })
	if err == nil || !strings.Contains(err.Error(), "already playing") {
		t.Errorf("second Playback during the dial = %v, want an already playing error", err)
	}

	open()

	if err := recv(t, res, "Playback"); err != nil {
		t.Fatal(err)
	}
	if info := p.Info(); len(info) != 1 {
		t.Fatalf("info = %q, want one playback", info)
	}

	if err := p.Stop("vm"); err != nil {
		t.Fatal(err)
	}
	polltest.Until(t, "no open connection", func() bool { return f.active.Load() == 0 })
}

// A stop or a clear during the dial of a playback returns no error. The
// playback does not start after the dial, and its connection closes.
func TestPlayerStopDuringDial(t *testing.T) {
	stop := func(p *Player) error { return p.Stop("vm") }

	for _, tt := range []struct {
		name, start string
		stop        func(*Player) error
	}{
		{"Playback", "Playback", stop},
		{"Inject", "Inject", stop},
		{"Clear", "Playback", func(p *Player) error { p.Clear(); return nil }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeRFB{width: 640, height: 480, pf: clientFormat}
			addr, accepted, open := gatedRFB(t, f, 1)

			base := t.TempDir()
			writeKB(t, filepath.Join(base, "keys.kb"), "0:KeyEvent,true,a\n")

			p := newTestPlayer(t, base)
			res := make(chan error, 1)
			go func() {
				if tt.start == "Playback" {
					res <- p.Playback("vm", addr, filepath.Join(base, "keys.kb"))
				} else {
					res <- p.Inject("vm", addr, "LoadFile,keys.kb")
				}
			}()
			recv(t, accepted, "dial")

			if err := within(t, "Stop", func() error { return tt.stop(p) }); err != nil {
				t.Fatalf("stop during the dial: %v", err)
			}

			open()

			if err := recv(t, res, tt.start); err == nil {
				t.Errorf("%v stopped during the dial gave no error", tt.start)
			}
			if info := p.Info(); len(info) != 0 {
				t.Errorf("info = %q, want no playback", info)
			}
			polltest.Until(t, "no open connection", func() bool { return f.active.Load() == 0 })
			for _, m := range drainMessages(f.msgs) {
				if _, ok := m.(*KeyEvent); ok {
					t.Fatalf("server got %v after the stop", m)
				}
			}
		})
	}
}

// A stop returned ErrPlaybackNotFound after it dropped the pastes that wait,
// when the playback of the paste before them had stopped and its connection
// was still open. With no paste that waits, that error is right.
func TestPlayerStopDropsQueuedPaste(t *testing.T) {
	t.Run("one paste waits", func(t *testing.T) { testStopAfterPaste(t, []string{"a", "b"}, nil) })
	t.Run("no paste waits", func(t *testing.T) { testStopAfterPaste(t, []string{"a"}, ErrPlaybackNotFound) })
}

// testStopAfterPaste pastes each text, and stops when the playback of the
// first paste ended but its connection is open. The stop must return want.
func testStopAfterPaste(t *testing.T, pastes []string, want error) {
	release := make(chan struct{})
	f := &fakeRFB{width: 640, height: 480, pf: clientFormat}
	f.handle = func(c net.Conn, m ClientMessage) error {
		if _, ok := m.(*KeyEvent); ok {
			<-release
		}
		return nil
	}

	dialOnePipe(t, f)

	p := newTestPlayer(t, "")
	open := sync.OnceFunc(func() { close(release) })
	t.Cleanup(open)

	for _, s := range pastes {
		if err := within(t, "Paste", func() error { return p.Paste("vm", "vm", s) }); err != nil {
			t.Fatal(err)
		}
	}

	// the playback ends when its writer takes the last event, which the
	// server does not read
	polltest.Until(t, "end of the first paste", func() bool { return len(p.Info()) == 0 })

	if err := within(t, "Stop", func() error { return p.Stop("vm") }); !errors.Is(err, want) {
		t.Errorf("Stop after the first paste = %v, want %v", err, want)
	}
	if files := pasteFiles(t, p); len(files) != 1 {
		t.Errorf("paste files after Stop = %q, want the file of the first paste", files)
	}

	open()
	polltest.Until(t, "paste file removal", func() bool { return len(pasteFiles(t, p)) == 0 })

	if err := within(t, "Stop", func() error { return p.Stop("vm") }); !errors.Is(err, ErrPlaybackNotFound) {
		t.Errorf("Stop with no paste = %v, want ErrPlaybackNotFound", err)
	}
}

// The control calls act on the playback of the id, and they give
// ErrPlaybackNotFound for an id with no playback.
func TestPlayerControls(t *testing.T) {
	f := &fakeRFB{width: 640, height: 480, pf: clientFormat}
	addr := f.listen(t)

	path := filepath.Join(t.TempDir(), "steps.kb")
	writeKB(t, path, "3600s:KeyEvent,true,a\n3600s:KeyEvent,true,b\n")

	p := newTestPlayer(t, "")
	if err := p.Playback("vm", addr, path); err != nil {
		t.Fatal(err)
	}

	for name, call := range map[string]func(string) error{
		"Pause":    p.Pause,
		"Continue": p.Continue,
		"Step":     p.Step,
		"GetStep":  func(id string) error { _, err := p.GetStep(id); return err },
	} {
		if err := call("vm-2"); !errors.Is(err, ErrPlaybackNotFound) {
			t.Errorf("%v with no playback = %v, want ErrPlaybackNotFound", name, err)
		}
	}

	polltest.Until(t, "first step", func() bool {
		s, _ := p.GetStep("vm")
		return s == "3600s:KeyEvent,true,a"
	})

	if err := p.Continue("vm"); err == nil {
		t.Error("Continue of a running playback gave no error")
	}
	if err := p.Pause("vm"); err != nil {
		t.Fatal(err)
	}
	if info := p.Info(); len(info) != 1 || !slices.Contains(info[0], "PAUSED") {
		t.Errorf("info after Pause = %q, want PAUSED", info)
	}
	if err := p.Pause("vm"); err == nil {
		t.Error("second Pause gave no error")
	}
	if err := p.Step("vm"); err == nil {
		t.Error("Step of a paused playback gave no error")
	}

	if err := p.Continue("vm"); err != nil {
		t.Fatal(err)
	}
	if info := p.Info(); len(info) != 1 || slices.Contains(info[0], "PAUSED") {
		t.Errorf("info after Continue = %q, want no PAUSED", info)
	}
	if err := p.Step("vm"); err != nil {
		t.Fatal(err)
	}
	if k := nextKey(t, f); k.Key != 'a' {
		t.Errorf("server got %v after Step, want a", k)
	}
}

// An event that is injected with no playback goes through its own connection.
func TestPlayerInjectNoPlayback(t *testing.T) {
	f := &fakeRFB{width: 640, height: 480, pf: clientFormat}
	addr := f.listen(t)
	p := newTestPlayer(t, "")

	if err := within(t, "Inject", func() error { return p.Inject("vm", addr, "KeyEvent,true,a") }); err != nil {
		t.Fatal(err)
	}
	if k := nextKey(t, f); k.Key != 'a' || k.DownFlag != 1 {
		t.Errorf("server got %v, want the a press", k)
	}
	polltest.Until(t, "no open connection", func() bool { return f.active.Load() == 0 })
	if info := p.Info(); len(info) != 0 {
		t.Errorf("info = %q, want no playback", info)
	}

	conns := f.connCount()
	for _, tt := range []struct{ name, addr, event, want string }{
		{"bad event", addr, "Scroll,1", "invalid event specified"},
		{"wait", addr, "WaitForIt,1s," + b64PNG(t, noiseImage(2, 2, 1)), "non-running playback"},
		{"dial failure", closedAddr(t), "KeyEvent,true,a", "connection refused"},
	} {
		err := within(t, "Inject", func() error { return p.Inject("vm", tt.addr, tt.event) })
		if err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%v: Inject = %v, want an error with %q", tt.name, err, tt.want)
		}
	}
	if n := f.connCount(); n != conns {
		t.Errorf("the failed injects made %d connections, want 0", n-conns)
	}
}

// A queued paste that cannot dial is logged, and its file is removed.
func TestPlayerQueuedPasteFails(t *testing.T) {
	logs := captureLog(t)

	release := make(chan struct{})
	open := sync.OnceFunc(func() { close(release) })
	f := &fakeRFB{width: 640, height: 480, pf: clientFormat, msgs: make(chan ClientMessage, 64)}
	f.handle = func(c net.Conn, m ClientMessage) error {
		if _, ok := m.(*KeyEvent); ok {
			<-release
		}
		return nil
	}
	dialOnePipe(t, f)

	p := newTestPlayer(t, "")
	t.Cleanup(open)

	for _, s := range []string{"a", "b"} {
		if err := within(t, "Paste", func() error { return p.Paste("vm", "vm", s) }); err != nil {
			t.Fatal(err)
		}
	}
	open()

	if got := []string{keyName(nextKey(t, f)), keyName(nextKey(t, f))}; !slices.Equal(got, []string{"+a", "-a"}) {
		t.Errorf("keys = %q, want the first paste", got)
	}
	polltest.Until(t, "paste error", func() bool { return len(logs.lines("unable to paste")) != 0 })
	polltest.Until(t, "paste file removal", func() bool { return len(pasteFiles(t, p)) == 0 })
	if l := logs.lines("WARN", "unable to paste to vm vm", errDial.Error()); len(l) != 1 {
		t.Errorf("got %d paste error lines, want 1: %q", len(l), logs.lines("WARN"))
	}
}
