package miniplumber

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/internal/meshage"
	"github.com/sandia-minimega/minimega/v2/internal/meshtest"
	"github.com/sandia-minimega/minimega/v2/internal/polltest"
)

const orderCount = 2000

func TestPlumbFileTerminal(t *testing.T) {
	path := filepath.Join(t.TempDir(), "output")
	plumber := New(nil)

	if err := plumber.Plumb("printf hello", "file://"+path); err != nil {
		t.Fatalf("Plumb returned error: %v", err)
	}

	waitForPipeline(t, plumber)

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile returned error: %v", err)
	}
	if string(data) != "hello\n" {
		t.Fatalf("file contents = %q, want %q", data, "hello\n")
	}

	if err := plumber.Plumb("printf world", "file://"+path); err != nil {
		t.Fatalf("Plumb returned error: %v", err)
	}

	waitForPipeline(t, plumber)

	data, err = os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile returned error: %v", err)
	}
	if string(data) != "hello\nworld\n" {
		t.Fatalf("file contents = %q, want %q", data, "hello\nworld\n")
	}
}

func TestPlumbFileTerminalPathWithQuote(t *testing.T) {
	path := filepath.Join(t.TempDir(), `a"b`)
	plumber := New(nil)

	if err := plumber.Plumb("printf hello", "file://"+path); err != nil {
		t.Fatalf("Plumb returned error: %v", err)
	}

	waitForPipeline(t, plumber)

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile returned error: %v", err)
	}
	if string(data) != "hello\n" {
		t.Fatalf("file contents = %q, want %q", data, "hello\n")
	}
}

func TestPipelinesDuringRemoval(t *testing.T) {
	path := filepath.Join(t.TempDir(), "output")
	plumber := New(nil)

	stop := make(chan struct{})
	polled := make(chan struct{})
	go func() {
		defer close(polled)
		for {
			select {
			case <-stop:
				return
			default:
				plumber.Pipelines()
			}
		}
	}()
	defer func() {
		close(stop)
		<-polled
	}()

	for i := 0; i < 20; i++ {
		if err := plumber.Plumb(fmt.Sprintf("printf %d", i), "file://"+path); err != nil {
			t.Fatalf("Plumb returned error: %v", err)
		}
	}

	waitForPipeline(t, plumber)
}

func TestPlumbRejectsInvalidFileTerminalPosition(t *testing.T) {
	tests := []struct {
		name       string
		production []string
	}{
		{
			name:       "source",
			production: []string{"file:///tmp/output"},
		},
		{
			name:       "non-final",
			production: []string{"printf hello", "file:///tmp/output", "cat"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := New(nil).Plumb(tt.production...); err == nil {
				t.Fatal("Plumb returned nil error")
			}
		})
	}
}

func waitForPipeline(t *testing.T, plumber *Plumber) {
	t.Helper()
	polltest.UntilWithin(t, "no pipelines", TIMEOUT, func() bool { return len(plumber.Pipelines()) == 0 })
}

// A late QUERY_RESPONSE for an already-unregistered TID must not kill the
// message loop: later messages still have to be delivered to readers.
func TestHandleMessagesSurvivesUnknownTID(t *testing.T) {
	p := New(nil)
	go p.handleMessages()

	r := p.NewReader("pipe")
	t.Cleanup(r.Close)

	p.Messages <- &meshage.Message{Body: Message{Type: MESSAGE_QUERY_RESPONSE, TID: 12345}}
	p.Messages <- &meshage.Message{Body: Message{
		Type: MESSAGE_FORWARD,
		Pipe: "pipe",
		Data: map[int64]string{SCHEDULE_ALL: "hello"},
	}}

	select {
	case v := <-r.C:
		if v != "hello\n" {
			t.Fatalf("got %q", v)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("message loop died after QUERY_RESPONSE for unknown TID")
	}
}

// TestHandleMessagesSurvivesClosedTID checks that an answer to a query that just
// ended, but still has its TID, does not block the message loop.
func TestHandleMessagesSurvivesClosedTID(t *testing.T) {
	p := New(nil)
	go p.handleMessages()
	d := drain(t, p, "pipe")

	tid := p.newTID()
	tid.Close()

	p.Messages <- &meshage.Message{Body: Message{Type: MESSAGE_QUERY_RESPONSE, TID: tid.TID}}
	p.Messages <- &meshage.Message{Body: Message{
		Type: MESSAGE_FORWARD,
		Pipe: "pipe",
		Data: map[int64]string{SCHEDULE_ALL: "hello"},
	}}
	expect(t, []string{"hello\n"}, d)
}

// newTID/unregisterTID and Pipes/NewReader are used from many goroutines;
// run under -race.
func TestConcurrentTIDsAndPipes(t *testing.T) {
	p := New(nil)

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				p.unregisterTID(p.newTID())
			}
		}()
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				p.NewReader("pipe" + strconv.Itoa(i*1000+j)).Close()
				_ = p.Pipes()
			}
		}(i)
	}
	wg.Wait()
}

// readOrdered reads count values from r and reports an error unless they are
// 0..count-1. It keeps reading after a mismatch so writers are not blocked.
func readOrdered(t *testing.T, r *Reader, count int) {
	t.Helper()

	var wrong int
	for want := 0; want < count; want++ {
		select {
		case v := <-r.C:
			if v != strconv.Itoa(want)+"\n" {
				wrong++
			}
		case <-time.After(TIMEOUT):
			t.Errorf("reader %v timed out waiting for value %d", r.ID, want)
			return
		}
	}
	if wrong > 0 {
		t.Errorf("reader %v got %d of %d values out of order", r.ID, wrong, count)
	}
}

// TestWriteOrder checks that successive Writes reach readers in order.
func TestWriteOrder(t *testing.T) {
	plumber := New(nil)
	readers := []*Reader{plumber.NewReader("foo"), plumber.NewReader("foo")}

	go func() {
		for i := 0; i < orderCount; i++ {
			plumber.Write("foo", strconv.Itoa(i))
		}
	}()

	var wg sync.WaitGroup
	for _, r := range readers {
		wg.Add(1)
		go func(r *Reader) {
			defer wg.Done()
			readOrdered(t, r, orderCount)
		}(r)
	}
	wg.Wait()
	if t.Failed() {
		return
	}

	if err := plumber.PipeDelete("foo"); err != nil {
		t.Fatalf("PipeDelete returned error: %v", err)
	}
}

// TestWriteOrderManyPipes checks ordering per pipe when several pipes are
// written concurrently.
func TestWriteOrderManyPipes(t *testing.T) {
	plumber := New(nil)

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		pipe := fmt.Sprintf("pipe%d", i)
		r := plumber.NewReader(pipe)
		t.Cleanup(r.Close)

		go func() {
			for j := 0; j < orderCount/4; j++ {
				plumber.Write(pipe, strconv.Itoa(j))
			}
		}()

		wg.Add(1)
		go func() {
			defer wg.Done()
			readOrdered(t, r, orderCount/4)
		}()
	}
	wg.Wait()
}

// TestWriteReleasesBacklog checks that a pipe does not keep the array of a
// drained Write backlog.
func TestWriteReleasesBacklog(t *testing.T) {
	plumber := New(nil)
	r := plumber.NewReader("foo")
	t.Cleanup(r.Close)

	// nothing reads r yet, so the first value blocks and the rest queue up
	for i := 0; i < 101; i++ {
		plumber.Write("foo", strconv.Itoa(i))
	}
	readOrdered(t, r, 101)
	if t.Failed() {
		return
	}

	plumber.lock.Lock()
	pp := plumber.pipes["foo"]
	plumber.lock.Unlock()

	deadline := time.After(TIMEOUT)
	for {
		pp.lock.Lock()
		writing, held := pp.writing, cap(pp.writes)
		pp.lock.Unlock()
		if !writing {
			if held != 0 {
				t.Fatalf("idle pipe keeps an array for %d values", held)
			}
			return
		}
		select {
		case <-deadline:
			t.Fatal("write goroutine did not stop when empty")
		case <-time.After(time.Millisecond):
		}
	}
}

// TestWriteOrderThroughPipeline checks that Writes keep their order through
// a pipeline into a file terminal.
func TestWriteOrderThroughPipeline(t *testing.T) {
	path := filepath.Join(t.TempDir(), "output")
	plumber := New(nil)

	if err := plumber.Plumb("foo", "file://"+path); err != nil {
		t.Fatalf("Plumb returned error: %v", err)
	}

	// wait for the pipeline to register its reader
	deadline := time.After(TIMEOUT)
	for registered := false; !registered; {
		for _, pp := range plumber.Pipes() {
			if pp.Name() == "foo" && pp.NumReaders() == 1 {
				registered = true
			}
		}
		select {
		case <-deadline:
			t.Fatal("timed out waiting for pipeline reader")
		case <-time.After(time.Millisecond):
		}
	}

	var want strings.Builder
	for i := 0; i < orderCount; i++ {
		plumber.Write("foo", strconv.Itoa(i))
		fmt.Fprintf(&want, "%d\n", i)
	}

	deadline = time.After(TIMEOUT)
	for {
		data, _ := os.ReadFile(path)
		if len(data) >= want.Len() {
			if string(data) != want.String() {
				t.Errorf("file terminal received values out of order")
			}
			break
		}
		select {
		case <-deadline:
			t.Fatalf("file terminal has %d of %d bytes", len(data), want.Len())
		case <-time.After(time.Millisecond):
		}
	}

	if err := plumber.PipelineDeleteAll(); err != nil {
		t.Fatalf("PipelineDeleteAll returned error: %v", err)
	}
	waitForPipeline(t, plumber)
}

// TestWriteDuringNewReader runs Write alongside readers joining and leaving the
// same pipe for the race detector.
func TestWriteDuringNewReader(t *testing.T) {
	plumber := New(nil)
	r := plumber.NewReader("foo")

	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			case <-r.C:
			}
		}
	}()

	for i := 0; i < 100; i++ {
		plumber.Write("foo", strconv.Itoa(i))
		plumber.NewReader("foo").Close()
	}

	close(stop)
	<-done
	r.Close()
}

// readPipeline reads count values from r and fails unless they are 0..count-1,
// for tests that feed a pipeline.
func readPipeline(t *testing.T, r *Reader, count int) {
	t.Helper()

	for want := 0; want < count; want++ {
		select {
		case v := <-r.C:
			if v != strconv.Itoa(want)+"\n" {
				t.Fatalf("got %q, want %d", v, want)
			}
		case <-time.After(TIMEOUT):
			t.Fatalf("pipeline stalled after %d of %d values", want, count)
		}
	}
}

// plumbAndWait creates a pipeline from pipe src to dst, which can have more than
// one element, and waits for it to read src.
func plumbAndWait(t *testing.T, plumber *Plumber, src string, dst ...string) {
	t.Helper()

	if err := plumber.Plumb(append([]string{src}, dst...)...); err != nil {
		t.Fatalf("Plumb returned error: %v", err)
	}

	deadline := time.After(TIMEOUT)
	for {
		for _, pp := range plumber.Pipes() {
			if pp.Name() == src && pp.NumReaders() == 1 {
				return
			}
		}
		select {
		case <-deadline:
			t.Fatal("timed out waiting for pipeline reader")
		case <-time.After(time.Millisecond):
		}
	}
}

// TestPipelineFromWrites checks that a pipeline between two pipes keeps up
// with Writes to its source. Delivering to the pipeline while holding the pipe
// lock used to deadlock with the pipeline's own writer.
func TestPipelineFromWrites(t *testing.T) {
	plumber := New(nil)
	out := plumber.NewReader("bar")
	t.Cleanup(out.Close)
	plumbAndWait(t, plumber, "foo", "bar")

	go func() {
		for i := 0; i < 200; i++ {
			plumber.Write("foo", strconv.Itoa(i))
		}
	}()

	readPipeline(t, out, 200)

	if err := plumber.PipelineDeleteAll(); err != nil {
		t.Fatalf("PipelineDeleteAll returned error: %v", err)
	}
	waitForPipeline(t, plumber)
}

// TestPipelineFromMesh checks that a pipeline keeps up with values forwarded
// from another node. Delivering them while holding the plumber lock used to
// deadlock with the pipeline's own writer.
func TestPipelineFromMesh(t *testing.T) {
	plumber := New(nil)
	go plumber.handleMessages()

	out := plumber.NewReader("bar")
	t.Cleanup(out.Close)
	plumbAndWait(t, plumber, "foo", "bar")

	go func() {
		for i := 0; i < 200; i++ {
			plumber.Messages <- &meshage.Message{Body: Message{
				Type: MESSAGE_FORWARD,
				Pipe: "foo",
				Data: map[int64]string{SCHEDULE_ALL: strconv.Itoa(i)},
			}}
		}
	}()

	readPipeline(t, out, 200)

	if err := plumber.PipelineDeleteAll(); err != nil {
		t.Fatalf("PipelineDeleteAll returned error: %v", err)
	}
	waitForPipeline(t, plumber)
}

// TestPipeDeleteWithQueuedWrites checks that values queued by Write do not
// keep a pipe from being deleted, and that its readers are closed.
func TestPipeDeleteWithQueuedWrites(t *testing.T) {
	plumber := New(nil)
	r := plumber.NewReader("foo")

	// nothing reads r, so the first value blocks and the rest stay queued
	for i := 0; i < 10; i++ {
		plumber.Write("foo", strconv.Itoa(i))
	}

	if err := plumber.PipeDelete("foo"); err != nil {
		t.Fatalf("PipeDelete returned error: %v", err)
	}

	select {
	case <-r.Done:
	case <-time.After(TIMEOUT):
		t.Fatal("reader was not closed")
	}

	// the queue is dropped, so the pipe is not recreated
	deadline := time.After(TIMEOUT)
	for {
		if len(plumber.Pipes()) == 0 {
			break
		}
		select {
		case <-deadline:
			t.Fatal("pipe was recreated after PipeDelete")
		case <-time.After(time.Millisecond):
		}
	}
}

// TestPipeDeleteAfterWrites checks that the reader of a pipe gets each value
// queued by Write before PipeDeleteAfterWrites closes it.
func TestPipeDeleteAfterWrites(t *testing.T) {
	plumber := New(nil)
	r := plumber.NewReader("foo")

	// nothing reads r yet, so the first value blocks and the rest stay queued
	const count = 10
	for i := 0; i < count; i++ {
		plumber.Write("foo", strconv.Itoa(i))
	}

	if err := plumber.PipeDeleteAfterWrites("foo"); err != nil {
		t.Fatalf("PipeDeleteAfterWrites returned error: %v", err)
	}

	readOrdered(t, r, count)
	if t.Failed() {
		return
	}

	select {
	case <-r.Done:
	case <-time.After(TIMEOUT):
		t.Fatal("reader was not closed")
	}

	if pipes := plumber.Pipes(); len(pipes) != 0 {
		t.Fatalf("%d pipes after PipeDeleteAfterWrites, want 0", len(pipes))
	}
}

// TestPipeDeleteAfterWritesIdle checks that PipeDeleteAfterWrites deletes a
// pipe with no queued values at once.
func TestPipeDeleteAfterWritesIdle(t *testing.T) {
	plumber := New(nil)
	r := plumber.NewReader("foo")

	if err := plumber.PipeDeleteAfterWrites("foo"); err != nil {
		t.Fatalf("PipeDeleteAfterWrites returned error: %v", err)
	}

	select {
	case <-r.Done:
	default:
		t.Fatal("reader was not closed")
	}

	if err := plumber.PipeDeleteAfterWrites("foo"); err == nil {
		t.Fatal("PipeDeleteAfterWrites of a deleted pipe returned no error")
	}
}

// TestPipeDeleteAfterWritesOpenWriter checks that PipeDeleteAfterWrites
// returns the open writer error at once, also while values are queued.
func TestPipeDeleteAfterWritesOpenWriter(t *testing.T) {
	plumber := New(nil)
	r := plumber.NewReader("foo")

	// nothing reads r, so the drain stays busy
	plumber.Write("foo", "0")
	w := plumber.NewWriter("foo")

	if err := plumber.PipeDeleteAfterWrites("foo"); err == nil {
		t.Fatal("PipeDeleteAfterWrites with an open writer returned no error")
	}

	close(w)
	r.Close()
}

// replacePipe deletes pipe after it gets a reader, makes the pipe again with a
// new reader, and returns the deleted pipe and the new reader.
func replacePipe(t *testing.T, plumber *Plumber, pipe string) (*Pipe, *Reader) {
	t.Helper()

	plumber.NewReader(pipe)
	plumber.lock.Lock()
	stale := plumber.pipes[pipe]
	plumber.lock.Unlock()

	if err := plumber.PipeDelete(pipe); err != nil {
		t.Fatalf("PipeDelete returned error: %v", err)
	}

	r := plumber.NewReader(pipe)
	t.Cleanup(r.Close)

	return stale, r
}

// TestSendWithReplacedPipe checks that a value taken from the queue of a pipe
// that was then deleted and made again is not sent with the new pipe.
func TestSendWithReplacedPipe(t *testing.T) {
	plumber := New(nil)
	plumber.Mode("foo", MODE_RR)
	stale, _ := replacePipe(t, plumber, "foo")

	if r, err := plumber.schedule("foo", stale, 0); !errors.Is(err, errPipeReplaced) {
		t.Errorf("schedule with a replaced pipe returned %d, %v, want %v", r, err, errPipeReplaced)
	}

	plumber = join(meshtest.New(), "replaced")
	stale, r := replacePipe(t, plumber, "foo")

	m, _, err := plumber.forwardMessage("foo", stale, "a", SCHEDULE_ALL, 0, true)
	if !errors.Is(err, errPipeReplaced) || m != nil {
		t.Errorf("forwardMessage with a replaced pipe returned %+v, %v, want %v", m, err, errPipeReplaced)
	}

	plumber.send("foo", stale, "a", 0)
	select {
	case v := <-r.C:
		t.Fatalf("new pipe received %q from the replaced pipe", v)
	case <-time.After(100 * time.Millisecond):
	}
}

// TestViaWriteWithReplacedPipe checks that a value taken from the queue of a
// pipe that was then deleted is not sent to the via host of that pipe.
func TestViaWriteWithReplacedPipe(t *testing.T) {
	net := meshtest.New()
	staleVia, currentVia := net.Join("stale-via", nil), net.Join("current-via", nil)
	plumber := join(net, "sender")
	stale, _ := replacePipe(t, plumber, "foo")

	stale.lock.Lock()
	stale.viaHost = "stale-via"
	stale.lock.Unlock()

	plumber.send("foo", stale, "a", 0)
	if n := len(staleVia.Receive()); n != 0 {
		t.Fatalf("the via host of a deleted pipe got %d messages, want 0", n)
	}

	plumber.lock.Lock()
	cur := plumber.pipes["foo"]
	plumber.lock.Unlock()

	cur.lock.Lock()
	cur.viaHost = "current-via"
	cur.lock.Unlock()

	plumber.send("foo", cur, "b", 0)
	if n := len(staleVia.Receive()); n != 0 {
		t.Errorf("the via host of a deleted pipe got %d messages, want 0", n)
	}
	if n := len(currentVia.Receive()); n != 1 {
		t.Fatalf("the via host of the current pipe got %d messages, want 1", n)
	}

	want := Message{From: "sender", Type: MESSAGE_VIA_WRITE, Pipe: "foo", Value: "b"}
	if diff := cmp.Diff(want, (<-currentVia.Receive()).Body); diff != "" {
		t.Errorf("message to the via host mismatch (-want +got):\n%s", diff)
	}
}

// Bug: a delete right after Plumb closed the nil done channel and panicked.
func TestPipelineDeleteAfterPlumb(t *testing.T) {
	plumber := New(nil)

	for i := 0; i < 100; i++ {
		src := fmt.Sprintf("src%d", i)
		if err := plumber.Plumb(src, "dst"); err != nil {
			t.Fatalf("Plumb returned error: %v", err)
		}
		if err := plumber.PipelineDelete(src, "dst"); err != nil {
			t.Fatalf("PipelineDelete returned error: %v", err)
		}
	}

	waitForPipeline(t, plumber)
}

// Bug: an element with no fields panicked in the goroutine of the pipeline, and
// a quote with no end dropped the rest of its element.
func TestPlumbRejectsInvalidElement(t *testing.T) {
	for _, tt := range []struct {
		production []string
		want       string
	}{
		{nil, "a pipeline needs an element"},
		{[]string{"foo", ""}, `invalid pipeline element: ""`},
		{[]string{"", "foo"}, `invalid pipeline element: ""`},
		{[]string{"foo", " \t"}, `invalid pipeline element: " \t"`},
		{[]string{"foo", `"abc`, "bar"}, `invalid pipeline element: "\"abc": a quoted field does not end at the end of a word`},
		{[]string{"foo", `cat "abc def`}, `invalid pipeline element: "cat \"abc def": a quoted field does not end at the end of a word`},
		{[]string{`cat "a b" "c`, "foo"}, `invalid pipeline element: "cat \"a b\" \"c": a quoted field does not end at the end of a word`},
		{[]string{"foo", `cat " abc def`}, `invalid pipeline element: "cat \" abc def": a quoted field does not end at the end of a word`},
		{[]string{"foo", `sed s/"a"/b/`}, `invalid pipeline element: "sed s/\"a\"/b/": a quoted field does not end at the end of a word`},
	} {
		t.Run(strings.Join(tt.production, "|"), func(t *testing.T) {
			plumber := New(nil)

			err := plumber.Plumb(tt.production...)
			if err == nil {
				waitForPipeline(t, plumber)
				t.Fatalf("Plumb(%q) returned no error", tt.production)
			}
			if err.Error() != tt.want {
				t.Errorf("Plumb(%q) returned %q, want %q", tt.production, err, tt.want)
			}
			if got := plumber.Pipelines(); len(got) != 0 {
				t.Errorf("pipelines after the error: %q, want none", got)
			}
		})
	}
}

// Bug: PipelineDeleteAll failed, and kept the other pipelines, when a pipeline
// went away while it ran.
func TestPipelineDeleteAllDuringDelete(t *testing.T) {
	const pipelines = 50
	plumber := New(nil)

	for i := 0; i < 20; i++ {
		src := func(j int) string { return fmt.Sprintf("src%d-%d", i, j) }

		for j := 0; j < pipelines; j++ {
			if err := plumber.Plumb(src(j), "dst"); err != nil {
				t.Fatalf("Plumb returned error: %v", err)
			}
		}

		done := make(chan struct{})
		go func() {
			defer close(done)
			for j := 0; j < pipelines; j++ {
				plumber.PipelineDelete(src(j), "dst")
			}
		}()

		err := plumber.PipelineDeleteAll()
		<-done
		if err != nil {
			t.Fatalf("PipelineDeleteAll returned error: %v", err)
		}
	}

	waitForPipeline(t, plumber)
}

// Bug: PipeDeleteAll failed, and kept the other pipes, when a pipe went away
// while it ran.
func TestPipeDeleteAllDuringDelete(t *testing.T) {
	const pipes = 20
	plumber := New(nil)

	// a round misses the bug if PipeDeleteAll starts with the pipe that is free last
	for range 5 {
		for i := range pipes {
			plumber.Mode(strconv.Itoa(i), MODE_RR)
		}

		// a delete of a pipe waits for the lock of the pipe
		held := plumber.Pipes()
		for _, pp := range held {
			pp.lock.Lock()
		}

		deleted := make(chan error, 1)
		go func() { deleted <- plumber.PipeDeleteAll() }()
		polltest.Until(t, "PipeDeleteAll holds the lock of the plumber", func() bool {
			if plumber.lock.TryLock() {
				plumber.lock.Unlock()
				return false
			}
			return true
		})

		var wg sync.WaitGroup
		for i := range pipes {
			wg.Add(1)
			go func() {
				defer wg.Done()
				plumber.PipeDelete(strconv.Itoa(i))
			}()
		}

		// free the pipes slowly, so that a PipeDelete can run between two steps of PipeDeleteAll
		for _, pp := range held {
			time.Sleep(time.Millisecond)
			pp.lock.Unlock()
		}

		var err error
		polltest.Within(t, "PipeDeleteAll", func() { err = <-deleted })
		wg.Wait()
		if err != nil {
			t.Fatalf("PipeDeleteAll returned error: %v", err)
		}
		if got := len(plumber.Pipes()); got != 0 {
			t.Fatalf("%d pipes after PipeDeleteAll, want 0", got)
		}
	}
}

// Bug: Via panicked on a plumber with no mesh.
func TestViaWithoutMesh(t *testing.T) {
	plumber := New(nil)
	r := plumber.NewReader("foo")
	t.Cleanup(r.Close)

	plumber.Via("foo", []string{"tr", "a-z", "A-Z"})
	plumber.Write("foo", "x")

	var got string
	polltest.Within(t, "the read of the value", func() { got = <-r.C })
	if got != "X\n" {
		t.Errorf("read %q, want %q", got, "X\n")
	}
}

func TestPlumbDuplicate(t *testing.T) {
	plumber := New(nil)
	plumbAndWait(t, plumber, "foo", "bar")

	err := plumber.Plumb("foo", "bar")
	if want := "pipeline already exists: [foo bar]"; err == nil || err.Error() != want {
		t.Errorf("second Plumb returned %v, want %q", err, want)
	}
	if diff := cmp.Diff([]string{"foo bar"}, plumber.Pipelines()); diff != "" {
		t.Errorf("pipelines mismatch (-want +got):\n%s", diff)
	}

	if err := plumber.PipelineDelete("foo", "bar"); err != nil {
		t.Fatalf("PipelineDelete returned error: %v", err)
	}
	waitForPipeline(t, plumber)
}

// TestPipelineErrors checks that a pipeline that cannot run logs the reason and
// goes away.
func TestPipelineErrors(t *testing.T) {
	dir := t.TempDir()

	long := filepath.Join(dir, "long")
	if err := os.WriteFile(long, []byte(strings.Repeat("x", TOKEN_MAX+1)), 0644); err != nil {
		t.Fatal(err)
	}

	for _, tt := range []struct {
		name       string
		production []string
		want       string
	}{
		{"line too long", []string{"cat " + long, "bar"}, "bufio.Scanner: token too long"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			count := logged(t)
			plumber := New(nil)

			if err := plumber.Plumb(tt.production...); err != nil {
				t.Fatalf("Plumb returned error: %v", err)
			}
			waitForPipeline(t, plumber)
			untilLogged(t, count, tt.want)
		})
	}
}

func TestPipelineLogsStderr(t *testing.T) {
	count := logged(t)
	plumber := New(nil)

	if err := plumber.Plumb(`sh -c "echo oops >&2; exit 1"`, "bar"); err != nil {
		t.Fatalf("Plumb returned error: %v", err)
	}
	waitForPipeline(t, plumber)
	untilLogged(t, count, "/sh: oops")
}

func TestDeleteErrors(t *testing.T) {
	plumber := New(nil)
	w := plumber.NewWriter("foo")

	const openWriter = "cannot delete named pipe with open writers"
	for _, tt := range []struct {
		name string
		err  error
		want string
	}{
		{"pipeline", plumber.PipelineDelete("no", "such"), "no such pipeline: [no such]"},
		{"pipe", plumber.PipeDelete("bar"), "no such pipe: bar"},
		{"pipe with a writer", plumber.PipeDelete("foo"), openWriter},
		{"all pipes", plumber.PipeDeleteAll(), openWriter},
	} {
		if tt.err == nil || tt.err.Error() != tt.want {
			t.Errorf("delete of %s returned %v, want %q", tt.name, tt.err, tt.want)
		}
	}
	if named(plumber, "foo") == nil {
		t.Error("the pipe with a writer is gone")
	}

	close(w)
	polltest.Until(t, "the pipe has no writer", func() bool { return named(plumber, "foo").NumWriters() == 0 })
	if err := plumber.PipeDeleteAll(); err != nil {
		t.Errorf("PipeDeleteAll returned error: %v", err)
	}
}

// Bug: PipeDeleteAll stopped at the first pipe with an open writer, so it kept
// a random part of the other pipes.
func TestPipeDeleteAllOpenWriter(t *testing.T) {
	for i := 0; i < 20; i++ {
		plumber := New(nil)
		for _, pipe := range []string{"a", "c", "e", "f", "g"} {
			plumber.Mode(pipe, MODE_RR)
		}
		writers := []chan<- string{plumber.NewWriter("d"), plumber.NewWriter("b")}

		err := plumber.PipeDeleteAll()
		if want := "cannot delete named pipe with open writers"; err == nil || err.Error() != want {
			t.Errorf("PipeDeleteAll returned %v, want %q", err, want)
		}

		var got []string
		for _, pp := range plumber.Pipes() {
			got = append(got, pp.Name())
		}
		if diff := cmp.Diff([]string{"b", "d"}, got); diff != "" {
			t.Errorf("pipes after PipeDeleteAll mismatch (-want +got):\n%s", diff)
		}

		for _, w := range writers {
			close(w)
		}
	}
}

// TestPipeDeleteAfterWritesNewWriter opens a writer between
// PipeDeleteAfterWrites and the delivery of the last value.
func TestPipeDeleteAfterWritesNewWriter(t *testing.T) {
	count := logged(t)
	plumber := New(nil)
	r := plumber.NewReader("foo")
	t.Cleanup(r.Close)

	// nothing reads r yet, so the value blocks
	plumber.Write("foo", "0")
	if err := plumber.PipeDeleteAfterWrites("foo"); err != nil {
		t.Fatalf("PipeDeleteAfterWrites returned error: %v", err)
	}
	w := plumber.NewWriter("foo")
	defer close(w)

	readOrdered(t, r, 1)
	untilLogged(t, count, "delete pipe foo: cannot delete named pipe with open writers")
	if named(plumber, "foo") == nil {
		t.Fatal("the pipe is gone")
	}

	// the pipe still works
	w <- "0"
	readOrdered(t, r, 1)
}

func TestDeleteSourcePipe(t *testing.T) {
	for name, dst := range map[string]string{
		"to a file": "file://" + filepath.Join(t.TempDir(), "output"),
		"to a pipe": "bar",
	} {
		t.Run(name, func(t *testing.T) {
			plumber := New(nil)
			plumbAndWait(t, plumber, "foo", dst)

			if err := plumber.PipeDelete("foo"); err != nil {
				t.Fatalf("PipeDelete returned error: %v", err)
			}
			waitForPipeline(t, plumber)
		})
	}
}

func TestQuotedFields(t *testing.T) {
	for _, tt := range []struct {
		input string
		want  []string
		err   error
	}{
		{`a b "c d"`, []string{"a", "b", "c d"}, nil},
		{`"abc"`, []string{"abc"}, nil},
		{`""`, []string{""}, nil},
		{`"a b c" d`, []string{"a b c", "d"}, nil},
		{`a"b c"d`, []string{"ab cd"}, nil},
		{"a\t\tb", []string{"a", "b"}, nil},
		{"", nil, nil},
		{" \t", nil, nil},
		{`"abc`, nil, errOpenField},
		{`a "b c`, []string{"a"}, errOpenField},
		{`"a b" "c`, []string{"a b"}, errOpenField},
		{`a " b c "`, []string{"a", " b c "}, nil},
		{`a b" c"`, []string{"a", "b c"}, nil},
		{`"`, nil, errOpenField},
		{`a " b`, []string{"a"}, errOpenField},
		{`a b" c`, []string{"a"}, errOpenField},
		{`a b"c"d`, []string{"a"}, errOpenField},
		{`sed s/"a"/b/ -e "s/c/d/"`, []string{"sed"}, errOpenField},
		{`a b"c"d "e`, []string{"a"}, errOpenField},
	} {
		got, err := fieldsQuoteEscape(`"`, tt.input)
		if diff := cmp.Diff(tt.want, got); diff != "" {
			t.Errorf("fields of %q mismatch (-want +got):\n%s", tt.input, diff)
		}
		if err != tt.err {
			t.Errorf("fields of %q returned the error %v, want %v", tt.input, err, tt.err)
		}
	}
}

func FuzzFieldsQuoteEscape(f *testing.F) {
	for _, s := range []string{`a b "c d"`, `"`, `"abc`, "", " \t", `a"b c"d`, `a b"c"d "e"`, "é \"ü x\""} {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, s string) {
		got, err := fieldsQuoteEscape(`"`, s)

		if want := strings.Fields(s); !strings.Contains(s, `"`) && (err != nil || !slices.Equal(got, want)) {
			t.Errorf("fields of %q = %q, %v, want %q", s, got, err, want)
		}

		// the first word with a quote opens a field, which must not end inside it
		words := strings.Fields(s)
		if i := slices.IndexFunc(words, func(v string) bool { return strings.Contains(v, `"`) }); i >= 0 {
			v := words[i]
			if strings.Count(v, `"`)%2 == 0 && !strings.HasSuffix(v, `"`) && (err != errOpenField || !slices.Equal(got, words[:i])) {
				t.Errorf("fields of %q = %q, %v, want %q, %v", s, got, err, words[:i], errOpenField)
			}
		}

		// without an error, only quotes and spaces go away
		text := func(fields []string) string {
			return strings.ReplaceAll(strings.Join(strings.Fields(strings.Join(fields, " ")), ""), `"`, "")
		}
		if want := text([]string{s}); err == nil && utf8.ValidString(s) && text(got) != want {
			t.Errorf("fields of %q = %q, want the text %q", s, got, want)
		}
		for _, v := range got {
			if strings.Contains(v, `"`) {
				t.Errorf("fields of %q = %q, want no quote", s, got)
			}
		}
	})
}
