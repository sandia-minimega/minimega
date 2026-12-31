// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package meshage

import (
	"bytes"
	"errors"
	"io"
	"net"
	"testing"
	"testing/iotest"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/sandia-minimega/minimega/v2/internal/polltest"
)

func TestClientSend(t *testing.T) {
	sent := Message{Command: MESSAGE, ID: 7, Body: "x"}

	tests := []struct {
		name       string
		host       string
		acks       []uint64
		timeout    time.Duration
		failWrites bool
		err        string
		closed     bool
	}{
		{name: "acked", host: "b", acks: []uint64{7}},
		{name: "stale ACK first", host: "b", acks: []uint64{3, 7}},
		{name: "no ACK", host: "b", timeout: 20 * time.Millisecond, err: "timeout", closed: true},
		{name: "write fails", host: "b", failWrites: true, err: "scripted write failure", closed: true},
		{name: "unknown host", host: "x", err: "no such client x"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			n := testNode(t, "a")
			if tt.timeout != 0 {
				n.timeout = tt.timeout
			}
			conn := &scriptConn{failWrites: tt.failWrites}
			c := addClient(n, "b", conn)
			defer removeClient(n, "b")
			for _, id := range tt.acks {
				c.ack <- id
			}

			m := sent
			err := n.clientSend(tt.host, &m)

			if tt.err != "" {
				if err == nil || err.Error() != tt.err {
					t.Errorf("clientSend() error = %v, want %v", err, tt.err)
				}
			} else {
				if err != nil {
					t.Errorf("clientSend() error = %v", err)
				}
				if diff := cmp.Diff([]Message{sent}, decodeMessages(t, conn.written())); diff != "" {
					t.Errorf("written (-want +got):\n%s", diff)
				}
			}
			if conn.isClosed() != tt.closed {
				t.Errorf("conn closed = %v, want %v", conn.isClosed(), tt.closed)
			}
		})
	}
}

func TestClientHandler(t *testing.T) {
	quiet(t)

	msg := func(id uint64) Message {
		return Message{Command: MESSAGE, Source: "b", Recipients: []string{"a"}, ID: id, Body: "hi"}
	}
	encoded := gobStream(t, msg(1))
	boom := errors.New("boom")

	tests := []struct {
		name       string
		in         io.Reader
		failWrites bool
		acks       []uint64 // the ACK IDs written
		queued     int      // the messages in messagePump
		ackChan    []uint64 // the IDs in c.ack
	}{
		{name: "message", in: bytes.NewReader(gobStream(t, msg(4))), acks: []uint64{4}, queued: 1},
		{name: "MSA", in: bytes.NewReader(gobStream(t, Message{Command: MSA, Source: "b", ID: 3, Body: []string{"x"}})), acks: []uint64{3}, queued: 1},
		{name: "ACK", in: bytes.NewReader(gobStream(t, Message{Command: ACK, ID: 5})), ackChan: []uint64{5}},
		{name: "fragmented", in: iotest.OneByteReader(bytes.NewReader(gobStream(t, msg(1), msg(2)))), acks: []uint64{1, 2}, queued: 2},
		{name: "error after a message", in: iotest.TimeoutReader(bytes.NewReader(gobStream(t, msg(1)))), acks: []uint64{1}, queued: 1},
		{name: "truncated", in: bytes.NewReader(encoded[:len(encoded)/2])},
		{name: "garbage", in: bytes.NewReader([]byte("garbage"))},
		{name: "read error", in: iotest.ErrReader(boom)},
		{name: "ACK write fails", in: bytes.NewReader(gobStream(t, msg(1))), failWrites: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			n := testNode(t, "a")
			n.lastMSA = time.Now()
			conn := &scriptConn{r: tt.in, failWrites: tt.failWrites}
			c := addClient(n, "b", conn)

			polltest.Within(t, "clientHandler to return", func() { n.clientHandler("b") })

			var acks []uint64
			for _, m := range decodeMessages(t, conn.written()) {
				if m.Command != ACK {
					t.Errorf("wrote %v, want only ACKs", &m)
				}
				acks = append(acks, m.ID)
			}
			if diff := cmp.Diff(tt.acks, acks, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("ACK IDs written (-want +got):\n%s", diff)
			}
			if got := len(n.messagePump); got != tt.queued {
				t.Errorf("%v messages queued, want %v", got, tt.queued)
			}
			var ackChan []uint64
			for len(c.ack) > 0 {
				ackChan = append(ackChan, <-c.ack)
			}
			if diff := cmp.Diff(tt.ackChan, ackChan, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("c.ack (-want +got):\n%s", diff)
			}
			if !conn.isClosed() {
				t.Error("the conn is open after the handler returned")
			}
			if n.hasClient("b") {
				t.Error("b is a client after the handler returned")
			}
		})
	}
}

func TestClientHandlerUnknownClient(t *testing.T) {
	n := testNode(t, "a")

	polltest.Within(t, "clientHandler to return", func() { n.clientHandler("zz") })
}

func TestClientHandlerReadDeadline(t *testing.T) {
	quiet(t)

	n := testNode(t, "a")
	n.msaTimeout = 25 * time.Millisecond
	n.lastMSA = time.Now()
	p1, q1 := net.Pipe()
	defer q1.Close()
	addClient(n, "b", p1)
	done := serve(n, "b")

	polltest.Within(t, "the handler to give up on a silent peer", func() { <-done })

	if n.hasClient("b") {
		t.Error("b is a client after the read deadline")
	}
	if _, err := q1.Read(make([]byte, 1)); err != io.EOF {
		t.Errorf("read on the peer end = %v, want EOF", err)
	}
}

func TestHangup(t *testing.T) {
	quiet(t)

	n := testNode(t, "a")
	n.lastMSA = time.Now()
	p1, q1 := net.Pipe()
	defer q1.Close()
	addClient(n, "b", p1)
	done := serve(n, "b")

	if err := n.Hangup("b"); err != nil {
		t.Errorf("Hangup(b) error = %v", err)
	}
	polltest.Within(t, "the handler to return", func() { <-done })
	if n.hasClient("b") {
		t.Error("b is a client after Hangup")
	}

	if err := n.Hangup("zz"); err == nil || err.Error() != "no such client zz" {
		t.Errorf("Hangup(zz) error = %v, want no such client zz", err)
	}
}

func FuzzClientHandler(f *testing.F) {
	half := gobStream(f, Message{Command: MESSAGE, Source: "b", Recipients: []string{"a"}, Body: "hi"})

	f.Add(gobStream(f, Message{Command: MESSAGE, Source: "b", Recipients: []string{"a"}, ID: 1, Body: "hi"}))
	f.Add(gobStream(f, Message{Command: MSA, Source: "b", ID: 1, Body: []string{"x"}}))
	f.Add(gobStream(f, Message{Command: ACK, ID: 5}))
	f.Add(gobStream(f, Message{Command: MSA, Source: "b", ID: 1}))
	f.Add(gobStream(f, Message{Command: MSA, Source: "b", ID: 1, Body: mesh{"x": {"y"}}}))
	f.Add(gobStream(f, Message{Command: 7, Source: "b", ID: 1}))
	f.Add(gobStream(f,
		Message{Command: MESSAGE, Source: "b", Recipients: []string{"a"}, ID: 1, Body: "one"},
		Message{Command: MESSAGE, Source: "b", Recipients: []string{"z"}, ID: 2, Body: "two"},
	))
	f.Add([]byte("garbage"))
	f.Add([]byte{})
	f.Add(half[:len(half)/2])

	f.Fuzz(func(t *testing.T, data []byte) {
		// A message is at least 3 bytes, so the messages fit the 1024 buffers.
		if len(data) > 2048 {
			return
		}

		n := testNode(t, "a")
		n.timeout = 10 * time.Millisecond
		n.lastMSA = time.Now()
		conn := &scriptConn{r: bytes.NewReader(data)}
		addClient(n, "peer", conn)

		polltest.Within(t, "clientHandler to return", func() { n.clientHandler("peer") })

		for len(n.messagePump) > 0 {
			m := <-n.messagePump
			if _, ok := m.Body.([]string); m.Command == MSA && !ok {
				continue // a peer is trusted to send a client list
			}
			n.dispatch(m)
		}

		if n.hasClient("peer") {
			t.Error("peer is a client after the handler returned")
		}
		if !conn.isClosed() {
			t.Error("the conn is open after the handler returned")
		}
	})
}
