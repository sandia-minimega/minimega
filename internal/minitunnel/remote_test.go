// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package minitunnel_test

import (
	"encoding/gob"
	"net"
	"strconv"
	"testing"
	"time"

	. "github.com/sandia-minimega/minimega/v2/internal/minitunnel"
)

// The tests in this file act as a remote end that does not call
// ListenAndServe, but that sends requests to the end that called Dial.

// message has the fields of the messages that the ends of a tunnel exchange.
type message struct {
	Type   int
	Ack    bool
	TID    int
	Source int
	Host   string
	Port   int
	Error  string
	Data   []byte
}

// remote is the end of a tunnel that the local end dialed.
type remote struct {
	t   *testing.T
	enc *gob.Encoder

	// in gets each message from the local end
	in chan message
}

// dialRemote returns the tunnel of the end that calls Dial and the remote end
// that answered its handshake.
func dialRemote(t *testing.T) (*Tunnel, *remote) {
	t.Helper()

	g, h := pipe(t)

	r := &remote{t: t, enc: gob.NewEncoder(g), in: make(chan message, 16)}

	go func() {
		dec := gob.NewDecoder(g)

		var m message
		if err := dec.Decode(&m); err != nil {
			return
		}
		if err := r.enc.Encode(&message{Type: HANDSHAKE, Ack: true}); err != nil {
			return
		}

		for {
			var m message
			if err := dec.Decode(&m); err != nil {
				return
			}
			r.in <- m
		}
	}()

	tun, err := Dial(h)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}

	return tun, r
}

// send sends a message to the local end.
func (r *remote) send(m message) {
	r.t.Helper()

	if err := r.enc.Encode(&m); err != nil {
		r.t.Fatalf("send to the local end: %v", err)
	}
}

// recv returns the next message from the local end.
func (r *remote) recv() message {
	r.t.Helper()

	select {
	case m := <-r.in:
		return m
	case <-time.After(5 * time.Second):
		r.t.Fatal("no message from the local end")
	}

	return message{}
}

// listen returns a listener on a free local port and a channel that gets each
// connection to it.
func listen(t *testing.T) (int, <-chan net.Conn) {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })

	conns := make(chan net.Conn, 16)

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { conn.Close() })
			conns <- conn
		}
	}()

	return ln.Addr().(*net.TCPAddr).Port, conns
}

// reverse asks the remote end for a reverse tunnel and acknowledges the
// request as the remote end.
func (r *remote) reverse(tun *Tunnel, source int, host string, dest int) {
	r.t.Helper()

	res := make(chan error, 1)
	go func() { res <- tun.Reverse(source, host, dest) }()

	m := r.recv()
	if m.Type != FORWARD {
		r.t.Fatalf("message type = %v, want FORWARD", m.Type)
	}
	r.send(message{Type: DATA, TID: m.TID, Ack: true})

	if err := <-res; err != nil {
		r.t.Fatalf("Reverse: %v", err)
	}
}

// refuseReverse asks the remote end for a reverse tunnel and refuses the
// request as the remote end.
func (r *remote) refuseReverse(tun *Tunnel, source int, host string, dest int) {
	r.t.Helper()

	res := make(chan error, 1)
	go func() { res <- tun.Reverse(source, host, dest) }()

	m := r.recv()
	r.send(message{Type: DATA, TID: m.TID, Ack: true, Error: "refused"})

	if err := <-res; err == nil {
		r.t.Fatal("nil error on Reverse that the remote end refused")
	}
}

// mustConnect sends a CONNECT for port and requires a connection on conns.
func (r *remote) mustConnect(port int, conns <-chan net.Conn) {
	r.t.Helper()

	r.send(message{Type: CONNECT, TID: 1, Host: "127.0.0.1", Port: port})

	select {
	case <-conns:
	case m := <-r.in:
		r.t.Fatalf("answer to CONNECT = %+v, want a connection", m)
	case <-time.After(5 * time.Second):
		r.t.Fatal("no connection for CONNECT")
	}
}

func TestRemoteCannotConnectWithoutReverse(t *testing.T) {
	_, r := dialRemote(t)

	port, conns := listen(t)

	r.send(message{Type: CONNECT, TID: 1, Host: "127.0.0.1", Port: port})

	select {
	case m := <-r.in:
		if m.Type != CLOSED || m.TID != 1 || m.Error == "" {
			t.Fatalf("answer to CONNECT = %+v, want CLOSED with an error", m)
		}
	case <-conns:
		t.Fatalf("local end connected to 127.0.0.1:%v for the remote end", port)
	case <-time.After(5 * time.Second):
		t.Fatal("no answer to CONNECT")
	}
}

func TestRemoteCannotConnectToOtherDestination(t *testing.T) {
	tun, r := dialRemote(t)

	allowed, _ := listen(t)
	port, conns := listen(t)

	r.reverse(tun, freePort(t), "127.0.0.1", allowed)

	for _, m := range []message{
		{Type: CONNECT, TID: 1, Host: "127.0.0.1", Port: port},
		{Type: CONNECT, TID: 2, Host: "localhost", Port: allowed},
	} {
		r.send(m)

		select {
		case got := <-r.in:
			if got.Type != CLOSED || got.TID != m.TID || got.Error == "" {
				t.Fatalf("answer to CONNECT = %+v, want CLOSED with an error", got)
			}
		case <-conns:
			t.Fatalf("local end connected to %v:%v for the remote end", m.Host, m.Port)
		case <-time.After(5 * time.Second):
			t.Fatal("no answer to CONNECT")
		}
	}
}

func TestRemoteConnectsToReverseDestination(t *testing.T) {
	tun, r := dialRemote(t)

	port, conns := listen(t)

	r.reverse(tun, freePort(t), "127.0.0.1", port)

	r.send(message{Type: CONNECT, TID: 1, Host: "127.0.0.1", Port: port})
	r.send(message{Type: DATA, TID: 1, Data: []byte("hello")})

	select {
	case conn := <-conns:
		buf := make([]byte, 5)
		conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		if _, err := conn.Read(buf); err != nil || string(buf) != "hello" {
			t.Fatalf("read from the tunnel = %q, %v", buf, err)
		}
	case m := <-r.in:
		t.Fatalf("answer to CONNECT = %+v, want a connection", m)
	case <-time.After(5 * time.Second):
		t.Fatal("no connection for CONNECT")
	}
}

func TestRemoteCannotConnectAfterFailedReverse(t *testing.T) {
	tun, r := dialRemote(t)

	port, conns := listen(t)

	r.refuseReverse(tun, freePort(t), "127.0.0.1", port)

	r.send(message{Type: CONNECT, TID: 1, Host: "127.0.0.1", Port: port})

	select {
	case m := <-r.in:
		if m.Type != CLOSED || m.TID != 1 || m.Error == "" {
			t.Fatalf("answer to CONNECT = %+v, want CLOSED with an error", m)
		}
	case <-conns:
		t.Fatalf("local end connected to 127.0.0.1:%v for the remote end", port)
	case <-time.After(5 * time.Second):
		t.Fatal("no answer to CONNECT")
	}
}

// A user of the remote port can connect before the local end gets the ACK.
func TestRemoteConnectsBeforeACK(t *testing.T) {
	tun, r := dialRemote(t)

	source := freePort(t)
	port, conns := listen(t)

	res := make(chan error, 1)
	go func() { res <- tun.Reverse(source, "127.0.0.1", port) }()

	m := r.recv()
	r.mustConnect(port, conns)
	r.send(message{Type: DATA, TID: m.TID, Ack: true})

	if err := <-res; err != nil {
		t.Fatalf("Reverse: %v", err)
	}
}

// A refused request must not end an equal reverse tunnel that works.
func TestRemoteConnectsAfterRefusedDuplicate(t *testing.T) {
	tun, r := dialRemote(t)

	source := freePort(t)
	port, conns := listen(t)

	r.reverse(tun, source, "127.0.0.1", port)
	r.refuseReverse(tun, source, "127.0.0.1", port)
	r.mustConnect(port, conns)
}

func TestRemoteCannotRequestForward(t *testing.T) {
	_, r := dialRemote(t)

	source := freePort(t)

	r.send(message{Type: FORWARD, TID: 1, Source: source, Host: "127.0.0.1", Port: 80})

	if m := r.recv(); m.TID != 1 || m.Error == "" {
		t.Errorf("answer to FORWARD = %+v, want an error", m)
	}

	conn, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(source)))
	if err == nil {
		conn.Close()
		t.Fatalf("local end listens on port %v for the remote end", source)
	}
}

// A second CONNECT with a TID that is in use must not stop the process.
func TestRemoteConnectWithTIDInUse(t *testing.T) {
	tun, r := dialRemote(t)

	port, conns := listen(t)

	r.reverse(tun, freePort(t), "127.0.0.1", port)

	r.send(message{Type: CONNECT, TID: 1, Host: "127.0.0.1", Port: port})

	select {
	case <-conns:
	case <-time.After(5 * time.Second):
		t.Fatal("no connection for the first CONNECT")
	}

	r.send(message{Type: CONNECT, TID: 1, Host: "127.0.0.1", Port: port})

	if m := r.recv(); m.Type != CLOSED || m.TID != 1 || m.Error == "" {
		t.Fatalf("answer to the second CONNECT = %+v, want CLOSED with an error", m)
	}

	select {
	case <-conns:
		t.Fatal("local end connected for the second CONNECT")
	case <-time.After(100 * time.Millisecond):
	}
}
