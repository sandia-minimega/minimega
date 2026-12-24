package main

import (
	"bytes"
	"encoding/gob"
	"io"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/internal/ron"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// A new server connection knows no pipes. The agent must announce the pipes it
// still reads and writes, or readers starve without an error.
func TestReplayPipes(t *testing.T) {
	var buf bytes.Buffer
	setEncoder(gob.NewEncoder(&buf))
	defer setEncoder(nil)

	plumberLock.Lock()
	readerCount["r"], writerCount["w"] = 2, 1
	plumberLock.Unlock()
	defer func() {
		plumberLock.Lock()
		delete(readerCount, "r")
		delete(writerCount, "w")
		plumberLock.Unlock()
	}()

	replayPipes(nil)

	dec := gob.NewDecoder(&buf)
	got := map[string]int{}
	for i := 0; i < 2; i++ {
		var m ron.Message
		if err := dec.Decode(&m); err != nil {
			t.Fatal(err)
		}
		got[m.Pipe] = m.PipeMode
	}

	if got["r"] != ron.PIPE_NEW_READER || got["w"] != ron.PIPE_NEW_WRITER || len(got) != 2 {
		t.Fatalf("unexpected messages: %v", got)
	}
}

func TestReplayPipesNotConnected(t *testing.T) {
	setEncoder(nil)

	plumberLock.Lock()
	readerCount["r"] = 1
	plumberLock.Unlock()
	defer func() {
		plumberLock.Lock()
		delete(readerCount, "r")
		plumberLock.Unlock()
	}()

	replayPipes(nil) // must return on the send error
}

// blockWriter blocks every write until release closes.
type blockWriter struct {
	started chan struct{}
	release chan struct{}
}

func (w blockWriter) Write(p []byte) (int, error) {
	select {
	case w.started <- struct{}{}:
	default:
	}
	<-w.release
	return len(p), nil
}

// A replay that waits on the server must not hold the lock that incoming pipe
// data needs. Else mux blocks, and the server and the client wait for each
// other.
func TestReplayPipesDoesNotHoldPlumberLock(t *testing.T) {
	plumberLock.Lock()
	readerCount["r"] = 1
	plumberLock.Unlock()
	defer func() {
		plumberLock.Lock()
		delete(readerCount, "r")
		plumberLock.Unlock()
	}()

	w := blockWriter{make(chan struct{}, 1), make(chan struct{})}
	setEncoder(gob.NewEncoder(w))
	defer setEncoder(nil)

	finished := make(chan struct{})
	go func() { replayPipes(nil); close(finished) }()
	defer func() { close(w.release); <-finished }()

	select {
	case <-w.started:
	case <-time.After(3 * time.Second):
		t.Fatal("replay did not send")
	}

	if !plumberLock.TryLock() {
		t.Fatal("replay holds the pipe lock while it waits on the server")
	}
	plumberLock.Unlock()
}

// The replay of a lost connection must not announce pipes on the next one.
func TestReplayPipesStopsWhenConnectionLost(t *testing.T) {
	plumberLock.Lock()
	readerCount["r"] = 1
	plumberLock.Unlock()
	defer func() {
		plumberLock.Lock()
		delete(readerCount, "r")
		plumberLock.Unlock()
	}()

	var buf bytes.Buffer
	setEncoder(gob.NewEncoder(&buf))
	defer setEncoder(nil)

	done := make(chan struct{})
	close(done)
	replayPipes(done)

	if buf.Len() != 0 {
		t.Fatal("replay wrote after the connection was lost")
	}
}

// closeOnWrite drops the reader count at its first write. This is a local
// reader that closes while the replay sends.
type closeOnWrite struct {
	buf  *bytes.Buffer
	once sync.Once
}

func (w *closeOnWrite) Write(p []byte) (int, error) {
	w.once.Do(func() {
		plumberLock.Lock()
		delete(readerCount, "r")
		plumberLock.Unlock()
	})
	return w.buf.Write(p)
}

// A reader can close after the replay copied the names and before it sent
// them. The server must not keep a reader that the client no longer has.
func TestReplayPipesReaderClosesDuringReplay(t *testing.T) {
	plumberLock.Lock()
	readerCount["r"] = 1
	plumberLock.Unlock()
	defer func() {
		plumberLock.Lock()
		delete(readerCount, "r")
		plumberLock.Unlock()
	}()

	var buf bytes.Buffer
	setEncoder(gob.NewEncoder(&closeOnWrite{buf: &buf}))
	defer setEncoder(nil)

	replayPipes(nil)

	dec := gob.NewDecoder(&buf)
	var modes []int
	for {
		var m ron.Message
		if err := dec.Decode(&m); err != nil {
			break
		}
		modes = append(modes, m.PipeMode)
	}

	want := []int{ron.PIPE_NEW_READER, ron.PIPE_CLOSE_READER}
	if !reflect.DeepEqual(modes, want) {
		t.Fatalf("got modes %v, want %v", modes, want)
	}
}

// closeWriterOnWrite is closeOnWrite for a writer.
type closeWriterOnWrite struct {
	buf  *bytes.Buffer
	once sync.Once
}

func (w *closeWriterOnWrite) Write(p []byte) (int, error) {
	w.once.Do(func() {
		plumberLock.Lock()
		delete(writerCount, "w")
		plumberLock.Unlock()
	})
	return w.buf.Write(p)
}

func TestReplayPipesWriterClosesDuringReplay(t *testing.T) {
	plumberLock.Lock()
	writerCount["w"] = 1
	plumberLock.Unlock()
	defer func() {
		plumberLock.Lock()
		delete(writerCount, "w")
		plumberLock.Unlock()
	}()

	var buf bytes.Buffer
	setEncoder(gob.NewEncoder(&closeWriterOnWrite{buf: &buf}))
	defer setEncoder(nil)

	replayPipes(nil)

	dec := gob.NewDecoder(&buf)
	var modes []int
	for {
		var m ron.Message
		if err := dec.Decode(&m); err != nil {
			break
		}
		modes = append(modes, m.PipeMode)
	}

	want := []int{ron.PIPE_NEW_WRITER, ron.PIPE_CLOSE_WRITER}
	if !reflect.DeepEqual(modes, want) {
		t.Fatalf("got modes %v, want %v", modes, want)
	}
}

// Bug: the data of a pipe waited for the send of a new reader or writer. mux
// then read nothing until the server took the message.
func TestPipeMessageDuringSlowSend(t *testing.T) {
	w := blockWriter{make(chan struct{}, 1), make(chan struct{})}
	setEncoder(gob.NewEncoder(w))
	defer setEncoder(nil)

	opened := make(chan struct{})
	go func() {
		defer close(opened)
		if r, err := NewPlumberReader("slow"); err == nil {
			r.Close()
		}
	}()
	<-w.started
	defer func() {
		close(w.release)
		<-opened
		polltest.Until(t, "the reader is closed", func() bool {
			plumberLock.Lock()
			defer plumberLock.Unlock()
			return len(readerCount) == 0
		})
	}()

	polltest.Within(t, "the message of the server", func() {
		pipeMessage(&ron.Message{Pipe: "slow", PipeMode: ron.PIPE_DATA, PipeData: "x\n"})
	})
}

// The server closes the readers of a pipe, and the client tells the server that
// it has no more.
func TestPipeMessageClosesReader(t *testing.T) {
	msgs := fakeServer(t)

	r, err := NewPlumberReader("closing")
	if err != nil {
		t.Fatal(err)
	}
	pipeMessage(&ron.Message{Pipe: "closing", PipeMode: ron.PIPE_DATA, PipeData: "last\n"})
	pipeMessage(&ron.Message{Pipe: "closing", PipeMode: ron.PIPE_CLOSE_READER})
	pipeMessage(&ron.Message{Pipe: "nosuch", PipeMode: ron.PIPE_CLOSE_READER}) // only logs

	polltest.Within(t, "the end of the reader", func() {
		if got := <-r.C; got != "last\n" {
			t.Errorf("reader got %q, want the value before the close", got)
		}
		<-r.Done
	})
	for _, want := range []int{ron.PIPE_NEW_READER, ron.PIPE_CLOSE_READER} {
		select {
		case m := <-msgs:
			if m.Pipe != "closing" || m.PipeMode != want {
				t.Errorf("message = %+v, want mode %v", m, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("no message with the mode %v", want)
		}
	}
}

// A writer goes on while the client is not connected. Its lines are lost, and
// each loss is in the log.
func TestPlumberWriterWhileDisconnected(t *testing.T) {
	var logs safeBuffer
	log.AddLogger("test-writer", &logs, log.ERROR, false)
	defer log.DelLogger("test-writer")

	setEncoder(gob.NewEncoder(io.Discard))
	w, err := NewPlumberWriter("lost")
	if err != nil {
		t.Fatal(err)
	}
	setEncoder(nil)
	polltest.Within(t, "the writes", func() {
		w <- "one\n"
		w <- "two\n"
		close(w)
	})
	// two lines and the close of the writer
	polltest.Until(t, "the log has three errors", func() bool { return strings.Count(logs.String(), errNotConnected.Error()) == 3 })
}
