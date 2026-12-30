// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package meshage

import (
	"bytes"
	"encoding/gob"
	"errors"
	"io"
	"math/rand/v2"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// pipeLink returns a link on one side of a pipe, and the encoder and decoder
// of the peer on the other side. A goroutine reads the ACKs of the link.
func pipeLink(t *testing.T, timeout time.Duration) (*link, *gob.Encoder, *gob.Decoder, net.Conn) {
	return pipeLinkKeepalive(t, timeout, time.Hour)
}

func pipeLinkKeepalive(t *testing.T, timeout, keepalive time.Duration) (*link, *gob.Encoder, *gob.Decoder, net.Conn) {
	t.Helper()

	return pipeLinkFunc(t, timeout, func() time.Duration { return keepalive })
}

func pipeLinkFunc(t *testing.T, timeout time.Duration, keepalive func() time.Duration) (*link, *gob.Encoder, *gob.Decoder, net.Conn) {
	t.Helper()

	a, b := net.Pipe()
	enc := gob.NewEncoder(&deadlineWriter{conn: a, timeout: timeout})
	in := &progressReader{conn: a, timeout: func() time.Duration { return time.Hour }}
	l := newLink(Control, a, enc, gob.NewDecoder(in), in, func() time.Duration { return timeout }, keepalive)
	go l.writer()
	t.Cleanup(func() {
		l.close(errLinkClosed)
		b.Close()
	})

	go func() {
		for {
			var m Message
			if err := l.dec.Decode(&m); err != nil {
				l.close(err)
				return
			}
			if m.Command == ACK && m.Seq != 0 {
				l.acked(m.Seq)
			}
		}
	}()

	return l, gob.NewEncoder(b), gob.NewDecoder(b), b
}

// TestLinkWindow sends more than one message before the peer sends an ACK.
// With one message at a time, the peer would never get the second message.
func TestLinkWindow(t *testing.T) {
	const sends = 10

	l, enc, dec, conn := pipeLink(t, 5*time.Second)

	errs := make(chan error, sends)
	for i := 0; i < sends; i++ {
		go func(i int) {
			errs <- l.send(&Message{Command: MESSAGE, Body: strconv.Itoa(i)})
		}(i)
	}

	var seqs []uint64
	conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	for len(seqs) < sends {
		var m Message
		if err := dec.Decode(&m); err != nil {
			t.Fatalf("got %d messages before an ACK, want %d: %v", len(seqs), sends, err)
		}
		seqs = append(seqs, m.Seq)
	}

	for _, seq := range seqs {
		if err := enc.Encode(&Message{Command: ACK, Seq: seq}); err != nil {
			t.Fatal(err)
		}
	}

	for i := 0; i < sends; i++ {
		if err := <-errs; err != nil {
			t.Errorf("send: %v", err)
		}
	}
}

// TestLinkWindowLimit checks that at most WINDOW messages wait for an ACK.
func TestLinkWindowLimit(t *testing.T) {
	l, enc, dec, conn := pipeLink(t, 10*time.Second)

	errs := make(chan error, WINDOW+1)
	for i := 0; i < WINDOW+1; i++ {
		go func() {
			errs <- l.send(&Message{Command: MESSAGE})
		}()
	}

	var first uint64
	for i := 0; i < WINDOW; i++ {
		var m Message
		conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		if err := dec.Decode(&m); err != nil {
			t.Fatalf("message %d: %v", i, err)
		}
		if i == 0 {
			first = m.Seq
		}
	}

	// The last message must wait for a free place in the window.
	var m Message
	conn.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	if err := dec.Decode(&m); err == nil {
		t.Fatalf("got message %d with %d messages waiting for an ACK", m.Seq, WINDOW)
	}

	// After a read timeout, net.Pipe can still be read.
	if err := enc.Encode(&Message{Command: ACK, Seq: first}); err != nil {
		t.Fatal(err)
	}
	if err := <-errs; err != nil {
		t.Fatalf("send: %v", err)
	}

	conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if err := dec.Decode(&m); err != nil {
		t.Fatalf("no message after an ACK freed a place: %v", err)
	}
}

// TestLinkTimeout checks that a message with no ACK fails with a timeout and
// closes the link.
func TestLinkTimeout(t *testing.T) {
	l, _, dec, _ := pipeLink(t, 200*time.Millisecond)

	go func() {
		for {
			var m Message
			if dec.Decode(&m) != nil {
				return
			}
		}
	}()

	start := time.Now()
	err := l.send(&Message{Command: MESSAGE})
	if !errors.Is(err, errTimeout) {
		t.Fatalf("send = %v, want a timeout", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("timeout after %v, want about 200ms", d)
	}
	if !l.closed() {
		t.Error("link is open after a timeout")
	}
	if err := l.send(&Message{Command: MESSAGE}); err == nil {
		t.Error("send on a closed link succeeded")
	}
}

// slowWrite encodes the values with a new encoder and writes the result to
// conn in chunks, with a pause before each chunk.
func slowWrite(conn net.Conn, chunk int, pause time.Duration, values ...interface{}) error {
	var buf bytes.Buffer
	enc := gob.NewEncoder(&buf)
	for _, v := range values {
		if err := enc.Encode(v); err != nil {
			return err
		}
	}

	for data := buf.Bytes(); len(data) > 0; {
		time.Sleep(pause)

		end := min(chunk, len(data))
		if _, err := conn.Write(data[:end]); err != nil {
			return err
		}
		data = data[end:]
	}

	return nil
}

// TestLinkACKBehindLargeMessage checks that the link stays open while the
// peer writes a large message, which takes longer than the timeout, before
// the ACK.
func TestLinkACKBehindLargeMessage(t *testing.T) {
	const timeout = 200 * time.Millisecond

	l, _, dec, conn := pipeLink(t, timeout)

	errs := make(chan error, 1)
	go func() {
		errs <- l.send(&Message{Command: MESSAGE})
	}()

	var m Message
	conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if err := dec.Decode(&m); err != nil {
		t.Fatal(err)
	}

	// 64 KiB in 8 chunks, 100ms each: 800ms in total
	large := &Message{Command: MESSAGE, Body: strings.Repeat("x", 64<<10)}
	ack := &Message{Command: ACK, Seq: m.Seq}
	start := time.Now()
	if err := slowWrite(conn, 8<<10, timeout/2, large, ack); err != nil {
		t.Fatalf("write from the peer: %v", err)
	}
	if d := time.Since(start); d <= timeout {
		t.Fatalf("the write took %v; the test needs more than the timeout %v", d, timeout)
	}

	select {
	case err := <-errs:
		if err != nil {
			t.Fatalf("send = %v, want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no result from send after the ACK")
	}
	if l.closed() {
		t.Errorf("link closed: %v", l.closeErr())
	}
}

// TestProgressReader decodes a message that arrives in chunks over more time
// than the read deadline. A peer that stops writing makes the read fail.
func TestProgressReader(t *testing.T) {
	const timeout = 100 * time.Millisecond

	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()

	in := &progressReader{conn: a, timeout: func() time.Duration { return timeout }}
	dec := gob.NewDecoder(in)

	want := strings.Repeat("y", 32<<10)
	go slowWrite(b, 4<<10, timeout/2, &Message{Command: MESSAGE, Body: want})

	start := time.Now()
	var m Message
	if err := dec.Decode(&m); err != nil {
		t.Fatalf("Decode = %v, want nil", err)
	}
	if d := time.Since(start); d <= timeout {
		t.Errorf("the message took %v; the test needs more than the timeout %v", d, timeout)
	}
	if m.Body != want {
		t.Errorf("got a body of %d bytes, want %d", len(m.Body.(string)), len(want))
	}
	if last := in.lastRead(); time.Since(last) > time.Second {
		t.Errorf("last read at %v, want after the start %v", last, start)
	}

	if err := dec.Decode(&m); err == nil {
		t.Error("Decode from a peer that does not write succeeded")
	}
}

// TestProgressReaderMonotonic checks that the time of the last read has a
// monotonic clock reading, so that a change of the wall clock does not change
// the time since the last read.
func TestProgressReaderMonotonic(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()

	in := &progressReader{conn: a, timeout: func() time.Duration { return time.Second }}

	go b.Write([]byte{1})
	if _, err := in.Read(make([]byte, 1)); err != nil {
		t.Fatal(err)
	}

	// Time.String adds "m=" for a monotonic clock reading.
	if last := in.lastRead(); !strings.Contains(last.String(), " m=") {
		t.Errorf("last read %v has no monotonic clock reading", last)
	}
}

// TestLinkACKFirst checks that the writer sends a queued ACK before the next
// message.
func TestLinkACKFirst(t *testing.T) {
	l, _, dec, conn := pipeLink(t, 5*time.Second)

	if err := l.ack(7); err != nil {
		t.Fatal(err)
	}
	go l.send(&Message{Command: MESSAGE})

	var m Message
	conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if err := dec.Decode(&m); err != nil {
		t.Fatal(err)
	}
	if m.Command != ACK || m.Seq != 7 {
		t.Errorf("first message = %v %d, want ACK 7", m.Command, m.Seq)
	}
}

// TestLinkACKBeforeEncode queues an ACK after the writer takes a message from
// the queue, but before it encodes the message. The ACK must go first.
func TestLinkACKBeforeEncode(t *testing.T) {
	var l *link
	started := make(chan struct{})
	arm := make(chan struct{}, 1)

	// The writer calls keepalive when it starts, and after it takes a value
	// from a queue.
	var once sync.Once
	keepalive := func() time.Duration {
		once.Do(func() { close(started) })
		select {
		case <-arm:
			l.acks <- 7
		default:
		}
		return time.Hour
	}

	l, _, dec, conn := pipeLinkFunc(t, 5*time.Second, keepalive)

	<-started
	arm <- struct{}{}
	go l.send(&Message{Command: MESSAGE})

	var m Message
	conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if err := dec.Decode(&m); err != nil {
		t.Fatal(err)
	}
	if m.Command != ACK || m.Seq != 7 {
		t.Errorf("first message = %v %d, want ACK 7", m.Command, m.Seq)
	}
}

// TestLinkACKBurst keeps the ACK queue full while a message waits. The
// message must still go, so that a stream of messages from the peer does not
// stop the messages of this side.
func TestLinkACKBurst(t *testing.T) {
	l, _, dec, conn := pipeLink(t, 5*time.Second)

	seq := uint64(1000)
	for i := 0; i < cap(l.acks); i++ {
		seq++
		if err := l.ack(seq); err != nil {
			t.Fatal(err)
		}
	}
	go l.send(&Message{Command: MESSAGE})

	for i := 0; i < 4*WINDOW; i++ {
		var m Message
		conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		if err := dec.Decode(&m); err != nil {
			t.Fatal(err)
		}
		if m.Command == MESSAGE {
			return
		}

		seq++
		if err := l.ack(seq); err != nil {
			t.Fatal(err)
		}
	}

	t.Fatalf("no message after %d ACKs", 4*WINDOW)
}

// TestLinkACKThenClose closes the link right after the ACK of a message
// arrives. The send must succeed, because the peer got the message.
func TestLinkACKThenClose(t *testing.T) {
	l, enc, dec, conn := pipeLink(t, 5*time.Second)

	errs := make(chan error, 1)
	got := make(chan error, 1)
	l.ackedHook = func() {
		l.close(errors.New("test"))
		select {
		case err := <-errs:
			got <- err
		case <-time.After(2 * time.Second):
			got <- errors.New("no result from send")
		}
	}

	go func() {
		errs <- l.send(&Message{Command: MESSAGE})
	}()

	var m Message
	conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if err := dec.Decode(&m); err != nil {
		t.Fatal(err)
	}
	if err := enc.Encode(&Message{Command: ACK, Seq: m.Seq}); err != nil {
		t.Fatal(err)
	}

	select {
	case err := <-got:
		if err != nil {
			t.Errorf("send = %v after the ACK, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no ACK")
	}
}

// TestLinkCloseBeforeSeq closes the link after the writer takes a message and
// before it gives the message a sequence number. The writer must complete the
// message with the close error, and not wait for its ACK.
func TestLinkCloseBeforeSeq(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()

	hour := func() time.Duration { return time.Hour }
	in := &progressReader{conn: a, timeout: hour}
	l := newLink(Control, a, gob.NewEncoder(&deadlineWriter{conn: a, timeout: time.Second}), gob.NewDecoder(in), in, hour, hour)

	closeErr := errors.New("test")
	l.writerHook = func() { l.close(closeErr) }

	errs := make(chan error, 1)
	go func() {
		errs <- l.send(&Message{Command: MESSAGE})
	}()

	// the writer returns after the close
	l.writer()

	l.mu.Lock()
	waiting := len(l.waiting)
	l.mu.Unlock()
	if waiting != 0 {
		t.Errorf("%d messages wait for an ACK after the close, want 0", waiting)
	}

	select {
	case err := <-errs:
		if !errors.Is(err, closeErr) {
			t.Errorf("send = %v, want %v", err, closeErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no result from send")
	}
}

// TestLinkACKDuringTimeout sends the ACK of a message after the ACK timeout
// of the message decides to close the link. The send must fail, because the
// link closes.
func TestLinkACKDuringTimeout(t *testing.T) {
	l, conn := pipeLinkNoReader(t)

	errs := make(chan error, 1)
	go func() {
		errs <- l.send(&Message{Command: MESSAGE})
	}()

	var m Message
	conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if err := gob.NewDecoder(conn).Decode(&m); err != nil {
		t.Fatal(err)
	}

	// wait for the writer to start the ACK timer of m
	deadline := time.Now().Add(2 * time.Second)
	for {
		l.mu.Lock()
		p := l.waiting[m.Seq]
		started := p != nil && p.timer != nil
		l.mu.Unlock()
		if started {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no ACK timer")
		}
		time.Sleep(time.Millisecond)
	}

	// the link read nothing, so the timeout closes it
	l.timeoutHook = func() { l.acked(m.Seq) }
	l.ackTimeout(m.Seq)

	select {
	case err := <-errs:
		if err == nil {
			t.Errorf("send = nil, want an error, because the link closed: %v", l.closed())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no result from send")
	}
	if !l.closed() {
		t.Error("link is up after the ACK timeout")
	}
}

// TestHandshakeDeadline sends the hello one byte at a time, each byte before
// the read deadline. The node must close the connection when the handshake
// takes longer than its timeout.
func TestHandshakeDeadline(t *testing.T) {
	const timeout = 300 * time.Millisecond

	n := &Node{name: "a", version: "test", timeout: timeout, clients: map[string]*client{}}

	a, b := net.Pipe()
	t.Cleanup(func() { b.Close() })
	go n.newConnection(a)

	var h hello
	b.SetReadDeadline(time.Now().Add(2 * time.Second))
	if err := gob.NewDecoder(b).Decode(&h); err != nil {
		t.Fatal(err)
	}

	// at least 100 bytes, which take more than 5s
	slow := hello{Protocol: PROTOCOL, Name: strings.Repeat("x", 100), Version: "test"}
	errs := make(chan error, 1)
	go func() {
		errs <- slowWrite(b, 1, timeout/6, slow)
	}()

	select {
	case err := <-errs:
		if err == nil {
			t.Fatal("the node read all of a hello that took longer than the timeout")
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("the handshake is open after 2s, with a timeout of %v", timeout)
	}
}

// TestReadHelloProtocol checks that a hello with another protocol version
// fails.
func TestReadHelloProtocol(t *testing.T) {
	for _, protocol := range []int{PROTOCOL - 1, PROTOCOL, PROTOCOL + 1} {
		var buf bytes.Buffer
		if err := gob.NewEncoder(&buf).Encode(hello{Protocol: protocol, Name: "a"}); err != nil {
			t.Fatal(err)
		}

		if _, err := readHello(gob.NewDecoder(&buf)); (err == nil) != (protocol == PROTOCOL) {
			t.Errorf("readHello with protocol %d = %v, want protocol %d only", protocol, err, PROTOCOL)
		}
	}
}

// TestReadLinkACKedMessage closes a link after the peer got the ACK of a
// message. The message must still reach the message pump.
func TestReadLinkACKedMessage(t *testing.T) {
	l, conn := pipeLinkNoReader(t)

	n := &Node{}
	for class := range n.messagePump {
		n.messagePump[class] = make(chan *Message)
	}
	c := &client{name: "peer", done: make(chan struct{})}

	errs := make(chan error, 1)
	go func() {
		errs <- n.readLink(c, l)
	}()

	enc, dec := gob.NewEncoder(conn), gob.NewDecoder(conn)
	if err := enc.Encode(&Message{Command: MESSAGE, Seq: 1, Body: "x"}); err != nil {
		t.Fatal(err)
	}

	var ack Message
	conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if err := dec.Decode(&ack); err != nil {
		t.Fatal(err)
	}
	if ack.Command != ACK || ack.Seq != 1 {
		t.Fatalf("got %v %d, want ACK 1", ack.Command, ack.Seq)
	}

	l.close(errors.New("test"))

	select {
	case m := <-n.messagePump[Control]:
		if m.Body != "x" {
			t.Errorf("got %v, want x", m.Body)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the message pump did not get a message that the peer got an ACK for")
	}

	select {
	case <-errs:
	case <-time.After(2 * time.Second):
		t.Fatal("readLink did not return after the link closed")
	}
}

// pipeLinkNoReader returns a link on one side of a pipe, with no goroutine
// that reads the link, and the other side of the pipe.
func pipeLinkNoReader(t *testing.T) (*link, net.Conn) {
	t.Helper()

	a, b := net.Pipe()
	hour := func() time.Duration { return time.Hour }
	in := &progressReader{conn: a, timeout: hour}
	l := newLink(Control, a, gob.NewEncoder(&deadlineWriter{conn: a, timeout: time.Second}), gob.NewDecoder(in), in, hour, hour)
	go l.writer()
	t.Cleanup(func() {
		l.close(errLinkClosed)
		b.Close()
	})

	return l, b
}

// TestLinkKeepalive checks that an idle link sends a keepalive.
func TestLinkKeepalive(t *testing.T) {
	_, _, dec, conn := pipeLinkKeepalive(t, 5*time.Second, 50*time.Millisecond)

	for i := 0; i < 2; i++ {
		var m Message
		conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		if err := dec.Decode(&m); err != nil {
			t.Fatalf("keepalive %d: %v", i, err)
		}
		if m.Command != ACK || m.Seq != 0 {
			t.Errorf("keepalive %d = %v %d, want ACK 0", i, m.Command, m.Seq)
		}
	}
}

// TestDeadlineWriter writes more than one chunk to a peer that reads slowly.
// Each chunk gets a new deadline, so the write succeeds although it takes
// longer than the timeout.
func TestDeadlineWriter(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()

	const timeout = 100 * time.Millisecond
	data := make([]byte, 4*writeChunk)

	go func() {
		buf := make([]byte, writeChunk)
		for {
			time.Sleep(timeout / 2)
			if _, err := b.Read(buf); err != nil {
				return
			}
		}
	}()

	w := &deadlineWriter{conn: a, timeout: timeout}
	start := time.Now()
	if n, err := w.Write(data); err != nil || n != len(data) {
		t.Fatalf("Write = %d, %v, want %d, nil", n, err, len(data))
	}
	if d := time.Since(start); d <= timeout {
		t.Errorf("the write took %v; the test needs more than the timeout %v", d, timeout)
	}

	// a peer that stops reading makes the write fail
	b.Close()
	a2, b2 := net.Pipe()
	defer a2.Close()
	defer b2.Close()

	w = &deadlineWriter{conn: a2, timeout: timeout}
	if _, err := w.Write(data); err == nil {
		t.Error("Write to a peer that does not read succeeded")
	}
}

// TestDeadlineWriterSlowChunk writes one chunk to a peer that reads it in
// small parts. The chunk takes longer than the timeout, but each part arrives
// before it, so the write must not fail.
func TestDeadlineWriterSlowChunk(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()

	const timeout = 100 * time.Millisecond

	go func() {
		buf := make([]byte, writeChunk/16)
		for {
			time.Sleep(timeout / 4)
			if _, err := b.Read(buf); err != nil {
				return
			}
		}
	}()

	w := &deadlineWriter{conn: a, timeout: timeout}
	data := make([]byte, writeChunk)
	if n, err := w.Write(data); err != nil || n != len(data) {
		t.Fatalf("Write = %d, %v, want %d, nil", n, err, len(data))
	}
}

// TestRegister checks that two nodes that dial each other at the same time
// keep the same control link: the one that the node with the lower name
// dialed. A client from a new instance of the peer always replaces the old
// client. A peer in the list needs no free client slot: the degree here is 0.
func TestRegister(t *testing.T) {
	for _, tt := range []struct {
		node, peer string
		oldDialed  bool // this node dialed the existing link
		newDialer  string
		restarted  bool // the new client has a new instance
		want       bool
	}{
		{"a", "b", true, "b", false, false},
		{"a", "b", false, "a", false, true},
		{"b", "a", true, "a", false, true},
		{"b", "a", false, "b", false, false},
		{"a", "b", false, "b", false, true},
		{"a", "b", true, "a", false, true},
		{"a", "b", true, "b", true, true},
		{"b", "a", false, "b", true, true},
	} {
		n := &Node{name: tt.node, clients: map[string]*client{}}

		old := &client{name: tt.peer, instance: 1, done: make(chan struct{})}
		if tt.oldDialed {
			old.addr = "x"
		}
		n.clients[tt.peer] = old

		c := &client{name: tt.peer, instance: 1, done: make(chan struct{})}
		if tt.restarted {
			c.instance = 2
		}
		if err := n.register(c, tt.newDialer, true); (err == nil) != tt.want {
			t.Errorf("%+v: register = %v", tt, err)
		}

		want := old
		if tt.want {
			want = c
		}
		if n.clients[tt.peer] != want {
			t.Errorf("%+v: wrong client in the list", tt)
		}
	}
}

// freePort returns a port that is free for TCP and UDP, because a node
// listens on both.
func freePort(t *testing.T) int {
	t.Helper()

	for i := 0; i < 100; i++ {
		// Stay below the ephemeral ports: another process could take one of
		// those before the node listens on it, and the node then exits.
		port := 10000 + rand.IntN(20000)

		l, err := net.Listen("tcp", net.JoinHostPort("", strconv.Itoa(port)))
		if err != nil {
			continue
		}

		u, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: port})
		l.Close()
		if err == nil {
			u.Close()
			return port
		}
	}

	t.Fatal("no port that is free for TCP and UDP")
	return 0
}

// TestNewNodeMSA checks that a new node sends its MSA period in its first
// hello. A peer uses the period for the read deadline of the link.
func TestNewNodeMSA(t *testing.T) {
	port := freePort(t)
	NewNode("a", "test-"+t.Name(), 0, 30, net.IPv4(127, 255, 255, 255), port, "test")

	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	var conn net.Conn
	deadline := time.Now().Add(5 * time.Second)
	for {
		var err error
		if conn, err = net.Dial("tcp", addr); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	defer conn.Close()

	conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	h, err := readHello(gob.NewDecoder(conn))
	if err != nil {
		t.Fatal(err)
	}
	if h.MSA != 30*time.Second {
		t.Errorf("hello MSA = %v, want 30s", h.MSA)
	}
}

// testNodes starts one node for each name. The nodes dial each other on the
// loopback address.
func testNodes(t *testing.T, names ...string) map[string]*Node {
	t.Helper()

	addrs := map[string]string{}
	for _, name := range names {
		addrs[name] = net.JoinHostPort("127.0.0.1", strconv.Itoa(freePort(t)))
	}

	var mu sync.Mutex
	nodes := map[string]*Node{}
	for _, name := range names {
		_, port, _ := net.SplitHostPort(addrs[name])
		p, _ := strconv.Atoi(port)

		n := NewNode(name, "test-"+t.Name(), 0, DEFAULT_MSA_TIMEOUT, net.IPv4(127, 255, 255, 255), p, "test")
		n.resolve = func(host string) string {
			mu.Lock()
			defer mu.Unlock()

			if addr, ok := addrs[host]; ok {
				return addr
			}
			return host
		}
		nodes[name] = n
	}

	return nodes
}

// waitLinks waits until n has all the links to peer.
func waitLinks(t *testing.T, n *Node, peer string) {
	t.Helper()

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if len(n.Links()[peer]) == int(numClasses) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}

	t.Fatalf("%v links to %v = %v, want all %d", n.name, peer, n.Links()[peer], numClasses)
}

func dialTest(t *testing.T, a, b *Node) {
	t.Helper()

	var err error
	for i := 0; i < 50; i++ {
		// the listener can start after the node
		if err = a.Dial(b.name); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}

	waitLinks(t, a, b.name)
	waitLinks(t, b, a.name)
	waitRoute(t, a, b.name, b.name)
	waitRoute(t, b, a.name, a.name)
}

// waitRoute waits until n routes the messages for dst through via. A node
// handles an MSA in a goroutine, so a route can come after the links.
func waitRoute(t *testing.T, n *Node, dst, via string) {
	t.Helper()

	// The MSA rate limit can delay a route to the next MSA period.
	deadline := time.Now().Add(15 * time.Second)
	for {
		n.checkUpdateNetwork()
		n.meshLock.Lock()
		route := n.routes[dst]
		n.meshLock.Unlock()
		if route == via {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%v route to %v = %q, want %q", n.name, dst, route, via)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// set sends body from n to dst and checks that dst is a recipient.
func set(t *testing.T, n *Node, dst string, body interface{}) {
	t.Helper()

	got, err := n.Set([]string{dst}, body)
	if err != nil {
		t.Fatalf("Set %v: %v", body, err)
	}
	if len(got) != 1 || got[0] != dst {
		t.Fatalf("Set %v recipients = %v, want [%v]", body, got, dst)
	}
}

// classifyPrefix uses the text before ":" in a string body as the class.
func classifyPrefix(body interface{}) Class {
	s, _ := body.(string)
	switch {
	case strings.HasPrefix(s, "bulk:"):
		return Bulk
	case strings.HasPrefix(s, "log:"):
		return Log
	}

	return Control
}

func receive(t *testing.T, n *Node, class Class) *Message {
	t.Helper()

	select {
	case m := <-n.Messages(class):
		return m
	case <-time.After(5 * time.Second):
		t.Fatalf("%v: no %v message", n.name, class)
	}

	return nil
}

func TestNodeLinks(t *testing.T) {
	nodes := testNodes(t, "a", "b")
	a, b := nodes["a"], nodes["b"]
	a.Classify = classifyPrefix

	dialTest(t, a, b)

	for _, body := range []string{"control:1", "bulk:2", "log:3"} {
		class := classifyPrefix(body)

		set(t, a, "b", body)

		m := receive(t, b, class)
		if m.Body != body || m.Class != class {
			t.Errorf("got %v on %v, want %v on %v", m.Body, m.Class, body, class)
		}
	}

	if err := a.Dial("b"); err == nil || !strings.Contains(err.Error(), "already connected") {
		t.Errorf("second dial = %v, want already connected", err)
	}
}

// TestNodeACKTimeout checks that the ACK timeout of a link is two MSA
// periods, and that it follows a change of the MSA period.
func TestNodeACKTimeout(t *testing.T) {
	nodes := testNodes(t, "a", "b")
	a, b := nodes["a"], nodes["b"]

	dialTest(t, a, b)

	c, err := a.getClient("b")
	if err != nil {
		t.Fatal(err)
	}
	l := c.link(Control)

	if got, want := l.timeout(), 2*DEFAULT_MSA_TIMEOUT*time.Second; got != want {
		t.Errorf("ACK timeout = %v, want %v", got, want)
	}

	a.SetMSATimeout(30)
	if got, want := l.timeout(), time.Minute; got != want {
		t.Errorf("ACK timeout after the MSA change = %v, want %v", got, want)
	}
}

// TestDialSolicitedConnected checks that a solicited dial to a peer that is
// already connected does not log an error. A node with fewer peers than its
// degree solicits all the time, and each peer then dials it again.
func TestDialSolicitedConnected(t *testing.T) {
	nodes := testNodes(t, "a", "b")
	a, b := nodes["a"], nodes["b"]

	dialTest(t, a, b)

	var buf safeBuffer
	log.AddLogger("solicited", &buf, log.ERROR, false)
	defer log.DelLogger("solicited")

	if err := a.dial("b", true); !errors.Is(err, errAlreadyConnected) {
		t.Errorf("solicited dial = %v, want already connected", err)
	}
	if out := buf.String(); out != "" {
		t.Errorf("solicited dial logged: %q", out)
	}
}

// safeBuffer is a bytes.Buffer that goroutines can write at the same time.
type safeBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *safeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

func (b *safeBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

// TestNodeLinkFallback closes the bulk link. Bulk messages then use the
// control link until the node dials the bulk link again.
func TestNodeLinkFallback(t *testing.T) {
	nodes := testNodes(t, "a", "b")
	a, b := nodes["a"], nodes["b"]
	a.Classify = classifyPrefix

	dialTest(t, a, b)

	c, err := a.getClient("b")
	if err != nil {
		t.Fatal(err)
	}
	c.lock.Lock()
	bulk, control := c.links[Bulk], c.links[Control]
	c.lock.Unlock()

	bulk.close(errors.New("test"))
	if l := c.link(Bulk); l != control {
		t.Fatal("bulk message does not use the control link after the bulk link closed")
	}

	set(t, a, "b", "bulk:x")
	if m := receive(t, b, Bulk); m.Body != "bulk:x" {
		t.Errorf("got %v, want bulk:x", m.Body)
	}

	waitLinks(t, a, "b")
	waitLinks(t, b, "a")
}

// stallProxy forwards TCP connections to target. It can stop the data from
// the dialer on one connection.
type stallProxy struct {
	ln     net.Listener
	target string

	mu      sync.Mutex
	stalled map[string]bool // by the address of the dialer
	conns   []net.Conn
	closed  bool
}

func newStallProxy(t *testing.T, target string) *stallProxy {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	p := &stallProxy{ln: ln, target: target, stalled: map[string]bool{}}
	t.Cleanup(func() {
		ln.Close()

		p.mu.Lock()
		defer p.mu.Unlock()
		p.closed = true
		for _, c := range p.conns {
			c.Close()
		}
		// end the wait of a stalled forwarder
		p.stalled = map[string]bool{}
	})

	go func() {
		for {
			down, err := ln.Accept()
			if err != nil {
				return
			}
			up, err := net.Dial("tcp", target)
			if err != nil {
				down.Close()
				continue
			}

			p.mu.Lock()
			if p.closed {
				p.mu.Unlock()
				down.Close()
				up.Close()
				return
			}
			p.conns = append(p.conns, down, up)
			p.mu.Unlock()

			go p.forward(down.RemoteAddr().String(), up, down)
			go p.forward("", down, up)
		}
	}()

	return p
}

// forward copies src to dst. While the connection of dialer is stalled, it
// keeps the data that it read.
func (p *stallProxy) forward(dialer string, dst, src net.Conn) {
	buf := make([]byte, 32<<10)
	for {
		n, err := src.Read(buf)
		if err != nil {
			dst.Close()
			return
		}

		for p.isStalled(dialer) {
			time.Sleep(10 * time.Millisecond)
		}

		if _, err := dst.Write(buf[:n]); err != nil {
			src.Close()
			return
		}
	}
}

func (p *stallProxy) isStalled(dialer string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.stalled[dialer]
}

func (p *stallProxy) stall(dialer string) {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.stalled[dialer] = true
}

// TestNodeBulkStall stops the data on the bulk link from a to b. Control and
// log messages must still arrive. With one link for all classes, they would
// wait behind the bulk message.
func TestNodeBulkStall(t *testing.T) {
	nodes := testNodes(t, "a", "b")
	a, b := nodes["a"], nodes["b"]
	a.Classify = classifyPrefix

	proxy := newStallProxy(t, net.JoinHostPort("127.0.0.1", strconv.Itoa(b.port)))
	a.resolve = func(string) string { return proxy.ln.Addr().String() }

	dialTest(t, a, b)

	c, err := a.getClient("b")
	if err != nil {
		t.Fatal(err)
	}
	proxy.stall(c.link(Bulk).conn.LocalAddr().String())

	stalled := make(chan error, 1)
	go func() {
		_, err := a.Set([]string{"b"}, "bulk:stalled")
		stalled <- err
	}()

	select {
	case err := <-stalled:
		t.Fatalf("Set on a stalled bulk link returned %v", err)
	case m := <-b.Messages(Bulk):
		t.Fatalf("got %v on a stalled bulk link", m.Body)
	case <-time.After(200 * time.Millisecond):
	}

	for _, body := range []string{"control:1", "log:2"} {
		class := classifyPrefix(body)

		start := time.Now()
		if _, err := a.Set([]string{"b"}, body); err != nil {
			t.Fatalf("Set %v with a stalled bulk link: %v", body, err)
		}
		if d := time.Since(start); d > time.Second {
			t.Errorf("Set %v took %v with a stalled bulk link", body, d)
		}

		select {
		case m := <-b.Messages(class):
			if m.Body != body {
				t.Errorf("got %v, want %v", m.Body, body)
			}
		case <-time.After(time.Second):
			t.Fatalf("no %v message with a stalled bulk link", class)
		}
	}
}

// TestNodeConcurrentDials dials the same peer more than one time at the same
// time. Only one dial can add a control link. If two dials add one, each side
// can keep a different link and close the link that the other side kept.
func TestNodeConcurrentDials(t *testing.T) {
	const dials = 8

	nodes := testNodes(t, "a", "b")
	a, b := nodes["a"], nodes["b"]

	// the listener can start after the node
	addr := a.resolve("b")
	for i := 0; ; i++ {
		conn, err := net.Dial("tcp", addr)
		if err == nil {
			conn.Close()
			break
		}
		if i == 50 {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Millisecond)
	}

	// The scheduler decides if a dial gets to the client list before the
	// others read the hello of b, so try more than one time.
	for round := 0; round < 10; round++ {
		// The dials read the hello of b, then wait for the client lock.
		a.clientLock.Lock()
		errs := make(chan error, dials)
		for i := 0; i < dials; i++ {
			go func() {
				errs <- a.Dial("b")
			}()
		}
		time.Sleep(100 * time.Millisecond)
		a.clientLock.Unlock()

		connected := 0
		for i := 0; i < dials; i++ {
			select {
			case err := <-errs:
				if err == nil {
					connected++
				} else if !errors.Is(err, errAlreadyConnected) {
					t.Fatalf("Dial = %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("no result from Dial")
			}
		}
		if connected != 1 {
			t.Fatalf("round %d: %d of %d dials connected, want 1", round, connected, dials)
		}

		if err := a.Hangup("b"); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(5 * time.Second)
		for a.hasClient("b") || b.hasClient("a") {
			if time.Now().After(deadline) {
				t.Fatalf("clients after hangup: a %v, b %v", a.Links(), b.Links())
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
}

// TestNodeForward sends messages of each class through a node in the middle.
func TestNodeForward(t *testing.T) {
	nodes := testNodes(t, "a", "b", "c")
	a, b, c := nodes["a"], nodes["b"], nodes["c"]
	a.Classify = classifyPrefix

	dialTest(t, a, b)
	dialTest(t, b, c)

	// b forwards without an error to its caller, so it needs its route too
	waitRoute(t, a, "c", "b")
	waitRoute(t, b, "c", "c")

	for _, body := range []string{"control:1", "bulk:2", "log:3"} {
		set(t, a, "c", body)
		if m := receive(t, c, classifyPrefix(body)); m.Body != body {
			t.Errorf("got %v, want %v", m.Body, body)
		}
	}
}

// TestNodeHangup checks that all the links close with the control link.
func TestNodeHangup(t *testing.T) {
	nodes := testNodes(t, "a", "b")
	a, b := nodes["a"], nodes["b"]

	dialTest(t, a, b)

	if err := b.Hangup("a"); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(10 * time.Second)
	for len(a.Links()) > 0 || len(b.Links()) > 0 {
		if time.Now().After(deadline) {
			t.Fatalf("links after hangup: a %v, b %v", a.Links(), b.Links())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestDialOldPeer dials a peer that sends the handshake of an older version.
func TestDialOldPeer(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()

		enc := gob.NewEncoder(conn)
		enc.Encode("old")
		enc.Encode(true)
		enc.Encode("old-version")
		time.Sleep(time.Second)
	}()

	nodes := testNodes(t, "a")
	a := nodes["a"]
	a.resolve = func(string) string { return ln.Addr().String() }

	err = a.Dial("old")
	if err == nil || !strings.Contains(err.Error(), "older mesh protocol") {
		t.Fatalf("Dial = %v, want an older mesh protocol error", err)
	}
}

// TestDialEmptyName dials a peer that sends no name and does not want the
// connection. The dial must fail and keep no reservation.
func TestDialEmptyName(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			gob.NewEncoder(conn).Encode(hello{Protocol: PROTOCOL, Version: "test"})
			conn.Close()
		}
	}()

	nodes := testNodes(t, "a")
	a := nodes["a"]
	a.resolve = func(string) string { return ln.Addr().String() }

	if err := a.dial("x", true); err == nil {
		t.Error("dial to a peer with no name succeeded")
	}

	a.clientLock.Lock()
	defer a.clientLock.Unlock()
	if len(a.dialing) != 0 || len(a.clients) != 0 {
		t.Errorf("after the dial: dialing %v, clients %v", a.dialing, a.clients)
	}
}

// TestNodeUnequalMSA connects nodes with different MSA periods. The node with
// the shorter period must not close the idle links, because the peer sends a
// keepalive only each of its own periods.
func TestNodeUnequalMSA(t *testing.T) {
	nodes := testNodes(t, "a", "b")
	a, b := nodes["a"], nodes["b"]
	a.SetMSATimeout(1)
	b.SetMSATimeout(3)

	dialTest(t, a, b)

	links := func(n *Node, peer string) [numClasses]*link {
		c, err := n.getClient(peer)
		if err != nil {
			t.Fatal(err)
		}
		c.lock.Lock()
		defer c.lock.Unlock()

		return c.links
	}
	wantA, wantB := links(a, "b"), links(b, "a")

	// more than two periods of a, and more than one of b
	deadline := time.Now().Add(4500 * time.Millisecond)
	for time.Now().Before(deadline) {
		for _, tt := range []struct {
			got, want [numClasses]*link
			name      string
		}{
			{links(a, "b"), wantA, "a"},
			{links(b, "a"), wantB, "b"},
		} {
			for class, l := range tt.got {
				if l != tt.want[class] || l.closed() {
					t.Fatalf("%v: the %v link closed with unequal MSA periods", tt.name, Class(class))
				}
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// TestDialRejected dials a peer that keeps its existing control link. The
// dial must fail and leave no client or reservation.
func TestDialRejected(t *testing.T) {
	nodes := testNodes(t, "a", "b")
	a, b := nodes["a"], nodes["b"]

	dialTest(t, a, b)

	old, err := a.getClient("b")
	if err != nil {
		t.Fatal(err)
	}

	// b loses its client, and a keeps the link that it dialed
	b.clientLock.Lock()
	delete(b.clients, "a")
	b.clientLock.Unlock()

	if err := b.Dial("a"); !errors.Is(err, errRejected) {
		t.Fatalf("Dial = %v, want a reject", err)
	}

	b.clientLock.Lock()
	clients, dialing := len(b.clients), len(b.dialing)
	b.clientLock.Unlock()
	if clients != 0 || dialing != 0 {
		t.Errorf("after the reject: %d clients, %d dials", clients, dialing)
	}

	if c, _ := a.getClient("b"); c != old || old.link(Control).closed() {
		t.Error("a did not keep its existing control link")
	}
}

// TestDialLinkRejected dials a bulk link for a session that the peer does
// not know. The link must not be added to the client.
func TestDialLinkRejected(t *testing.T) {
	nodes := testNodes(t, "a", "b")
	a, b := nodes["a"], nodes["b"]

	dialTest(t, a, b)

	c, err := a.getClient("b")
	if err != nil {
		t.Fatal(err)
	}
	stale := newClient("b", c.addr, c.session+2, c.instance, nil)

	if _, err := a.dialLink(stale, Bulk); !errors.Is(err, errRejected) {
		t.Errorf("dialLink = %v, want a reject", err)
	}
	if l := stale.links[Bulk]; l != nil {
		t.Error("the rejected link was added to the client")
	}
}

// TestRejectCloses sends a bulk hello with an unknown session. The node must
// send a reject and close the connection.
func TestRejectCloses(t *testing.T) {
	a := testNodes(t, "a")["a"]

	var conn net.Conn
	var err error
	for i := 0; i < 50; i++ {
		// the listener can start after the node
		if conn, err = net.Dial("tcp", a.resolve("a")); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	conn.SetDeadline(time.Now().Add(5 * time.Second))

	enc, dec := gob.NewEncoder(conn), gob.NewDecoder(conn)
	var h hello
	if err := dec.Decode(&h); err != nil {
		t.Fatal(err)
	}
	if err := enc.Encode(hello{Protocol: PROTOCOL, Name: "x", Version: "test", Class: Bulk, Session: 1, Instance: 1}); err != nil {
		t.Fatal(err)
	}

	var acc accept
	if err := dec.Decode(&acc); err != nil || acc.Reject == "" {
		t.Fatalf("accept = %+v, %v, want a reject", acc, err)
	}

	var m Message
	if err := dec.Decode(&m); err != io.EOF {
		t.Errorf("after the reject: %v, want EOF", err)
	}
}

// TestNodeRestartedPeer dials from a new process with the name of a peer,
// while the link to the old process still looks alive. The new client must
// replace the old one, even though the node with the lower name dialed it.
func TestNodeRestartedPeer(t *testing.T) {
	nodes := testNodes(t, "a", "b")
	a, b := nodes["a"], nodes["b"]

	dialTest(t, a, b)

	old, err := a.getClient("b")
	if err != nil {
		t.Fatal(err)
	}

	b2 := testNodes(t, "b")["b"]
	b2.resolve = a.resolve

	if err := b2.Dial("a"); err != nil {
		t.Fatalf("Dial from the restarted peer = %v", err)
	}

	c, err := a.getClient("b")
	if err != nil || c == old || c.instance != b2.instance {
		t.Fatalf("a did not replace the client of the old process: %v", err)
	}
	if !old.link(Control).closed() {
		t.Error("the old control link is open")
	}

	waitLinks(t, a, "b")
	waitLinks(t, b2, "a")
	waitRoute(t, a, "b", "b")

	set(t, a, "b", "after the restart")
	if m := receive(t, b2, Control); m.Body != "after the restart" {
		t.Errorf("got %v", m.Body)
	}

	deadline := time.Now().Add(10 * time.Second)
	for b.hasClient("a") {
		if time.Now().After(deadline) {
			t.Fatal("the old process still has a client for a")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
