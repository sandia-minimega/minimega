// Copyright 2015-2023 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bytes"
	"encoding/gob"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/ron"
)

func TestResolveClientUUIDUsesOverride(t *testing.T) {
	discovered := false
	got := resolveClientUUID(" A5BA6920-5BCF-4022-B8CF-015425F7B05C ", func() string {
		discovered = true
		return "unexpected"
	})
	if discovered {
		t.Fatal("UUID discovery ran despite an explicit override")
	}
	if want := "a5ba6920-5bcf-4022-b8cf-015425f7b05c"; got != want {
		t.Fatalf("unexpected UUID: got %q, want %q", got, want)
	}
}

func TestResolveClientUUIDDiscoversDefault(t *testing.T) {
	const want = "3b440429-067f-5b75-a0c3-f436519f8ccb"
	got := resolveClientUUID("", func() string { return want })
	if got != want {
		t.Fatalf("unexpected UUID: got %q, want %q", got, want)
	}
}

// While the link is down (enc == nil) background senders must get an error,
// not crash the agent.
func TestSendMessageWhileDisconnected(t *testing.T) {
	setEncoder(nil)

	if err := sendMessage(&ron.Message{Type: ron.MESSAGE_PIPE}); err == nil {
		t.Fatal("sendMessage succeeded with no connection")
	}
}

// Reconnect swaps the encoder while senders are active; must not race.
func TestSendMessageDuringReconnect(t *testing.T) {
	defer setEncoder(nil)

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				sendMessage(&ron.Message{Type: ron.MESSAGE_PIPE})
			}
		}()
	}

	for j := 0; j < 200; j++ {
		setEncoder(gob.NewEncoder(io.Discard))
		setEncoder(nil)
	}
	wg.Wait()
}

// shortWriteTimeout sets writeTimeout to d for the test.
func shortWriteTimeout(t *testing.T, d time.Duration) {
	t.Helper()

	old := writeTimeout
	writeTimeout = d
	t.Cleanup(func() { writeTimeout = old })
}

// A server that does not read must not block sendMessage for ever. The
// connection is closed, so that mux connects again.
func TestSendMessageTimesOut(t *testing.T) {
	shortWriteTimeout(t, 100*time.Millisecond)

	serverConn, clientConn := net.Pipe()
	defer serverConn.Close()
	setWriter(clientConn)
	greet()
	defer setEncoder(nil)

	sent := make(chan error, 1)
	go func() { sent <- sendMessage(&ron.Message{Type: ron.MESSAGE_HEARTBEAT}) }()

	select {
	case err := <-sent:
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("sendMessage error = %v, want a deadline error", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("sendMessage did not return")
	}

	if _, err := clientConn.Read(make([]byte, 1)); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("read after the timeout = %v, want a closed connection", err)
	}
}

// Each message has its own time limit, and a message in time leaves the
// connection open.
func TestSendMessageWithinLimit(t *testing.T) {
	shortWriteTimeout(t, 300*time.Millisecond)

	serverConn, clientConn := net.Pipe()
	defer serverConn.Close()
	defer clientConn.Close()
	setWriter(clientConn)
	greet()
	defer setEncoder(nil)

	got := make(chan ron.Type, 2)
	go func() {
		dec := gob.NewDecoder(serverConn)
		for {
			var m ron.Message
			if err := dec.Decode(&m); err != nil {
				return
			}
			got <- m.Type
		}
	}()

	for i := 0; i < 2; i++ {
		if err := sendMessage(&ron.Message{Type: ron.MESSAGE_HEARTBEAT}); err != nil {
			t.Fatalf("message %v: %v", i, err)
		}
		if typ := <-got; typ != ron.MESSAGE_HEARTBEAT {
			t.Fatalf("message %v: type %v", i, typ)
		}
		// longer than the limit: the next message needs a new deadline
		time.Sleep(400 * time.Millisecond)
	}
}

// The time limit is for each piece. A large message to a slow server that
// still reads must arrive.
func TestSendMessageLargeMessageSlowServer(t *testing.T) {
	shortWriteTimeout(t, 200*time.Millisecond)

	serverConn, clientConn := net.Pipe()
	defer serverConn.Close()
	defer clientConn.Close()
	setWriter(clientConn)
	greet()
	defer setEncoder(nil)

	// the server reads 16 KiB each 10 ms, so 1 MiB takes much longer than
	// the limit, but a piece does not
	size := make(chan int, 1)
	go func() {
		var m ron.Message
		gob.NewDecoder(slowReader{serverConn}).Decode(&m)
		size <- len(m.File.Data)
	}()

	data := make([]byte, 1<<20)
	if err := sendMessage(&ron.Message{Type: ron.MESSAGE_FILE, File: &ron.File{Data: data}}); err != nil {
		t.Fatalf("sendMessage: %v", err)
	}
	if got := <-size; got != len(data) {
		t.Fatalf("server got %v bytes, want %v", got, len(data))
	}
}

// pieceConn records the size of each write and the number of deadlines.
type pieceConn struct {
	writes    []int
	deadlines int
}

func (c *pieceConn) Write(p []byte) (int, error) {
	c.writes = append(c.writes, len(p))
	return len(p), nil
}

func (c *pieceConn) SetWriteDeadline(time.Time) error {
	c.deadlines++
	return nil
}

// Each piece gets its own deadline, and the last byte is not lost.
func TestProgressWriterPieces(t *testing.T) {
	conn := &pieceConn{}

	n, err := progressWriter{conn}.Write(make([]byte, writePiece+1))
	if n != writePiece+1 || err != nil {
		t.Fatalf("Write = %v, %v", n, err)
	}
	if want := []int{writePiece, 1}; !reflect.DeepEqual(conn.writes, want) {
		t.Fatalf("writes = %v, want %v", conn.writes, want)
	}
	if conn.deadlines != 2 {
		t.Fatalf("deadlines = %v, want one for each piece", conn.deadlines)
	}
}

type slowReader struct{ r io.Reader }

func (s slowReader) Read(p []byte) (int, error) {
	time.Sleep(10 * time.Millisecond)
	return s.r.Read(p[:min(len(p), 16<<10)])
}

// An error that is not a write timeout does not close the connection.
func TestSendMessageErrorKeepsConnection(t *testing.T) {
	c := &closeRecorder{}
	setWriter(c)
	greet()
	defer setEncoder(nil)

	if err := sendMessage(&ron.Message{Type: ron.MESSAGE_HEARTBEAT}); err == nil {
		t.Fatal("sendMessage succeeded on a writer that fails")
	}
	if c.closed {
		t.Fatal("sendMessage closed the connection after an error that is not a timeout")
	}
}

// An encoder from setEncoder has no connection to close.
func TestSendMessageTimeoutWithoutConnection(t *testing.T) {
	setEncoder(gob.NewEncoder(deadlineWriter{}))
	defer setEncoder(nil)

	if err := sendMessage(&ron.Message{Type: ron.MESSAGE_HEARTBEAT}); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("sendMessage = %v, want the error of the writer", err)
	}
}

type deadlineWriter struct{}

func (deadlineWriter) Write([]byte) (int, error) { return 0, os.ErrDeadlineExceeded }

// closeRecorder is a connection with deadlines whose writes fail.
type closeRecorder struct{ closed bool }

func (c *closeRecorder) Read([]byte) (int, error)         { return 0, io.EOF }
func (c *closeRecorder) Write([]byte) (int, error)        { return 0, errors.New("write failed") }
func (c *closeRecorder) Close() error                     { c.closed = true; return nil }
func (c *closeRecorder) SetWriteDeadline(time.Time) error { return nil }

func TestConnLost(t *testing.T) {
	for _, tt := range []struct {
		err  error
		want bool
	}{
		{errTimeout, true},
		{io.EOF, true},
		{io.ErrUnexpectedEOF, true},
		{net.ErrClosed, true},
		{os.ErrClosed, true},
		{errors.New("gob: bad data"), false},
	} {
		// mux wraps the error of Decode
		if got := connLost(fmt.Errorf("decoding cc message: %w", tt.err)); got != tt.want {
			t.Errorf("connLost(%v) = %v, want %v", tt.err, got, tt.want)
		}
	}
}

// If the server closes the connection inside a message, the decoder returns
// io.ErrUnexpectedEOF. mux must count it as a lost connection and connect
// again, not stop.
func TestConnLostInsideMessage(t *testing.T) {
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(&ron.Message{Type: ron.MESSAGE_COMMAND, Commands: map[int]*ron.Command{1: {ID: 1, Command: []string{"true"}}}}); err != nil {
		t.Fatal(err)
	}

	var m ron.Message
	err := gob.NewDecoder(bytes.NewReader(buf.Bytes()[:buf.Len()/2])).Decode(&m)
	if err == nil {
		t.Fatal("decoded half a message")
	}
	if !connLost(fmt.Errorf("decoding cc message: %w", err)) {
		t.Fatalf("connLost(%v) = false", err)
	}
}

// A handler of a lost connection must not write to the next connection. The
// writer is already the new one when the old handler sends.
func TestSessionSendFailsAfterSessionEnds(t *testing.T) {
	var buf bytes.Buffer
	setEncoder(gob.NewEncoder(&buf))
	t.Cleanup(func() { setEncoder(nil) })

	old, cur := newSession(nil), newSession(nil)
	old.close()

	if err := old.send(&ron.Message{Type: ron.MESSAGE_HEARTBEAT}); !errors.Is(err, errNotConnected) {
		t.Fatalf("send on an ended session = %v, want %v", err, errNotConnected)
	}
	if buf.Len() != 0 {
		t.Fatal("the old session wrote to the new connection")
	}

	if err := cur.send(&ron.Message{Type: ron.MESSAGE_HEARTBEAT}); err != nil || buf.Len() == 0 {
		t.Fatalf("send on a live session = %v, wrote %v bytes", err, buf.Len())
	}
}

func TestSessionCloseTwice(t *testing.T) {
	s := newSession(nil)
	s.close()
	s.close() // must not panic
}

// greet lets a test send messages without the handshake first.
func greet() {
	client.writeMu.Lock()
	defer client.writeMu.Unlock()

	client.greeted = true
}
