package minilog

import (
	"io"
	golog "log"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// The mesh floor holds in GetLevel and for records with no override.
func TestMeshFloorWithoutOverride(t *testing.T) {
	mesh, other := new(lockedBuffer), new(lockedBuffer)
	addTestSink(t, "meshage", newTextSink("", &plainPrinter{w: mesh}, DEBUG, false), DEBUG)
	addTestSink(t, "co2", newTextSink("", &plainPrinter{w: other}, DEBUG, false), DEBUG)

	Debug("base")
	if strings.Contains(mesh.String(), "base") || !strings.Contains(other.String(), "base") {
		t.Errorf("base level: mesh %q other %q", mesh.String(), other.String())
	}

	SetLevelAll(DEBUG)
	if l, _ := GetLevel("meshage"); l != INFO {
		t.Errorf("SetLevelAll: mesh level %v", l)
	}
	if l, _ := GetLevel("co2"); l != DEBUG {
		t.Errorf("SetLevelAll: other level %v", l)
	}
	if err := SetLevel("meshage", DEBUG); err != nil {
		t.Fatal(err)
	}
	if l, _ := GetLevel("meshage"); l != INFO {
		t.Errorf("SetLevel: mesh level %v", l)
	}
}

// A sink that joins inside a window gets the first line, then repeats are
// counted for all.
func TestDedupNewSinkGetsFirstLine(t *testing.T) {
	_, a := dedupRig(t)
	b := new(lockedBuffer)

	say := func() { Error("boom") }
	say()
	addTestSink(t, "dd2", newTextSink("", &plainPrinter{w: b}, DEBUG, false), DEBUG)
	say()
	say()

	if got := lines(a); len(got) != 1 {
		t.Errorf("old sink: %q", got)
	}
	if got := lines(b); len(got) != 1 || strings.Contains(got[0], "repeated") {
		t.Errorf("new sink must get the first line once: %q", got)
	}
}

// retire waits for a write in flight, and later writes skip.
func TestRetireWaitsForWrite(t *testing.T) {
	w := &blockingPrinter{in: make(chan struct{}), release: make(chan struct{})}
	AddLogger("blk", nopWriter{}, DEBUG, false)
	s := getSink("blk")
	s.out = w
	t.Cleanup(func() { removeSink("blk") })

	go s.write(&rec{level: INFO, msg: "x"})
	<-w.in

	done := make(chan struct{})
	go func() { DelLogger("blk"); close(done) }()
	waitRetirePending(t, s)
	select {
	case <-done:
		t.Fatal("DelLogger returned during a write")
	default:
	}
	close(w.release)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("DelLogger stalled after the write ended")
	}

	s.write(&rec{level: INFO, msg: "late"})
	if w.n != 1 {
		t.Errorf("write after retire: %d", w.n)
	}
}

type nopWriter struct{}

func (nopWriter) Write(p []byte) (int, error) { return len(p), nil }

type blockingPrinter struct {
	in, release chan struct{}
	n           int
}

func (b *blockingPrinter) Println(...interface{}) {
	b.n++
	if b.n == 1 {
		close(b.in)
		<-b.release
	}
}

// waitRetirePending waits until a retire is blocked on writes in flight.
func waitRetirePending(t *testing.T, s *sink) {
	t.Helper()
	for end := time.Now().Add(2 * time.Second); time.Now().Before(end); time.Sleep(time.Millisecond) {
		s.mu.Lock()
		p := s.retired
		s.mu.Unlock()
		if p {
			return
		}
	}
	t.Fatal("retire never became pending")
}

// A write inside a write of a retiring sink must return, not deadlock.
func TestRetireNestedWrite(t *testing.T) {
	AddLogger("nest", nopWriter{}, DEBUG, false)
	s := getSink("nest")
	t.Cleanup(func() { removeSink("nest") })

	inner := make(chan struct{})
	s.out = printerFunc(func() {
		go DelLogger("nest")
		waitRetirePending(t, s)
		go func() { s.write(&rec{level: INFO, msg: "inner"}); close(inner) }()
		select {
		case <-inner:
		case <-time.After(2 * time.Second):
			t.Error("nested write deadlocked")
		}
	})
	s.write(&rec{level: INFO, msg: "outer"})
}

type printerFunc func()

func (f printerFunc) Println(...interface{}) { f() }

// A reopen must not lose a SetLevel made at the same time.
func TestSetLevelDuringReopen(t *testing.T) {
	path := t.TempDir() + "/j.log"
	t.Cleanup(func() { DelLogger("json") })
	if err := addFileSink("json", path, newJSONSink); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 200; i++ {
		var wg sync.WaitGroup
		lvl := []Level{DEBUG, ERROR}[i%2]
		wg.Add(2)
		go func() {
			defer wg.Done()
			if err := addFileSink("json", path, newJSONSink); err != nil {
				t.Error(err)
			}
		}()
		go func() { defer wg.Done(); SetLevel("json", lvl) }()
		wg.Wait()
		if got, _ := GetLevel("json"); got != lvl {
			t.Fatalf("round %d: level %v, want %v", i, got, lvl)
		}
	}
}

// A file cannot be the file of two sinks of different kinds.
func TestSharedFileRejected(t *testing.T) {
	path := t.TempDir() + "/x.log"
	if err := addFileSink("file", path, func(w io.Writer) *sink {
		return newTextSink("", golog.New(w, "", 0), ERROR, false)
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { delFileSink("file"); DelJSON(); DelOTLP() })

	if err := AddOTLP(path); err == nil {
		t.Error("OTLP on the text file: no error")
	}
	if err := AddJSON(filepath.Join(filepath.Dir(path), "../"+filepath.Base(filepath.Dir(path))+"/x.log")); err == nil {
		t.Error("JSON on the same file by another spelling: no error")
	}
	if JSONPath() != "" || OTLPPath() != "" {
		t.Error("a rejected sink was installed")
	}
	// the same sink may reopen its own file
	if err := addFileSink("file", path, func(w io.Writer) *sink {
		return newTextSink("", golog.New(w, "", 0), ERROR, false)
	}); err != nil {
		t.Errorf("reopen: %v", err)
	}
}

// SetLevelAll during a reopen must not lose the level.
func TestSetLevelAllDuringReopen(t *testing.T) {
	path := t.TempDir() + "/j.log"
	t.Cleanup(func() { DelLogger("json") })
	if err := addFileSink("json", path, newJSONSink); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 200; i++ {
		var wg sync.WaitGroup
		lvl := []Level{DEBUG, ERROR}[i%2]
		wg.Add(2)
		go func() {
			defer wg.Done()
			if err := addFileSink("json", path, newJSONSink); err != nil {
				t.Error(err)
			}
		}()
		go func() { defer wg.Done(); SetLevelAll(lvl) }()
		wg.Wait()
		if got, _ := GetLevel("json"); got != lvl {
			t.Fatalf("round %d: level %v, want %v", i, got, lvl)
		}
	}
}

// A record whose sink list was read before a replace goes to the new sink of
// that name, once, and to no other sink. After a removal it ends.
func TestWriteAfterReplaceGoesToNewSink(t *testing.T) {
	oldB, newB, otherB := new(lockedBuffer), new(lockedBuffer), new(lockedBuffer)
	old := newTextSink("", &plainPrinter{w: oldB}, INFO, false)
	addTestSink(t, "x", old, INFO)
	addTestSink(t, "y", newTextSink("", &plainPrinter{w: otherB}, INFO, false), INFO)

	r := &rec{level: INFO, msg: "line", time: clock.now()}
	retire(putSink(newTextSink("x", &plainPrinter{w: newB}, INFO, false)))
	old.write(r)
	if got := strings.Count(newB.String(), "line"); got != 1 {
		t.Errorf("new sink got the line %d times, want 1", got)
	}
	if s := oldB.String() + otherB.String(); s != "" {
		t.Errorf("old or other sink got %q", s)
	}

	// the new sink does not want DEBUG
	old.write(&rec{level: DEBUG, msg: "low", time: clock.now()})
	if strings.Contains(newB.String(), "low") {
		t.Error("new sink got a line below its level")
	}

	retire(removeSink("x"))
	old.write(&rec{level: INFO, msg: "late", time: clock.now()})
	if s := oldB.String() + otherB.String() + newB.String(); strings.Contains(s, "late") {
		t.Errorf("line after removal was written: %q", s)
	}
}
