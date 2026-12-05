package minilog

import (
	"strings"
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
	select {
	case <-done:
		t.Fatal("DelLogger returned during a write")
	case <-time.After(50 * time.Millisecond):
	}
	close(w.release)
	<-done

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
