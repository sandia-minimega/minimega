// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package ron

import (
	"bytes"
	"encoding/gob"
	"fmt"
	"net"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/sandia-minimega/minimega/v2/internal/minitunnel"
	"github.com/sandia-minimega/minimega/v2/internal/polltest"
)

// guestTunnel is the guest end of the minitunnel transport in the connection
// of a client.
type guestTunnel struct {
	*guardClient
	rest []byte
}

func (g *guestTunnel) Read(p []byte) (int, error) {
	for len(g.rest) == 0 {
		m, err := g.recv()
		if err != nil {
			return 0, err
		}
		if m.Type == MESSAGE_TUNNEL {
			g.rest = m.Tunnel
		}
	}

	n := copy(p, g.rest)
	g.rest = g.rest[n:]
	return n, nil
}

func (g *guestTunnel) Write(p []byte) (int, error) {
	if err := g.enc.Encode(&Message{Type: MESSAGE_TUNNEL, Tunnel: p}); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (g *guestTunnel) Close() error {
	return g.conn.Close()
}

// tunnelMessage has the fields of a minitunnel message.
type tunnelMessage struct {
	Type   int
	Ack    bool
	TID    int
	Source int
	Host   string
	Port   int
	Error  string
	Data   []byte
}

// rawGuest is a guest that sends any tunnel message that a test wants.
type rawGuest struct {
	tunnel *guestTunnel
	buf    bytes.Buffer
	enc    *gob.Encoder
	dec    *gob.Decoder
}

// newRawGuest answers the tunnel handshake of the server on tc.
func newRawGuest(t *testing.T, tc *guardClient) *rawGuest {
	t.Helper()

	g := &rawGuest{tunnel: &guestTunnel{guardClient: tc}}
	g.enc, g.dec = gob.NewEncoder(&g.buf), gob.NewDecoder(g.tunnel)

	if m := g.next(t); m.Type != minitunnel.HANDSHAKE {
		t.Fatalf("first tunnel message = %+v, want a handshake", m)
	}
	g.send(t, tunnelMessage{Type: minitunnel.HANDSHAKE, Ack: true})

	return g
}

func (g *rawGuest) next(t *testing.T) tunnelMessage {
	t.Helper()

	var m tunnelMessage
	if err := g.dec.Decode(&m); err != nil {
		t.Fatalf("read a tunnel message: %v", err)
	}
	return m
}

// send sends all of msgs in one cc message.
func (g *rawGuest) send(t *testing.T, msgs ...tunnelMessage) {
	t.Helper()

	for _, m := range msgs {
		if err := g.enc.Encode(m); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := g.tunnel.Write(g.buf.Bytes()); err != nil {
		t.Fatalf("send tunnel messages: %v", err)
	}
	g.buf.Reset()
}

// The server must refuse a tunnel that the guest asks for.
func TestGuestTunnelRefused(t *testing.T) {
	s := newTestServer(t, nil)
	_, path := s.bind(t, uuidA)
	g := newRawGuest(t, mustDial(t, s, path, "", uuidA))

	port := freePort(t)
	for _, m := range []tunnelMessage{
		{Type: minitunnel.FORWARD, TID: 1, Source: port, Host: "127.0.0.1", Port: 80},
		{Type: minitunnel.CONNECT, TID: 2, Host: "127.0.0.1", Port: port},
	} {
		g.send(t, m)
		if r := g.next(t); r.TID != m.TID || r.Error != "refused" {
			t.Errorf("reply to %+v = %+v, want a refusal", m, r)
		}
	}
}

// The server must accept the connections of a reverse tunnel that the operator
// created.
func TestReverseBoundClient(t *testing.T) {
	s := newTestServer(t, nil)
	_, path := s.bind(t, uuidA)
	tc := mustDial(t, s, path, "", uuidA)

	if err := minitunnel.ListenAndServe(&guestTunnel{guardClient: tc}); err != nil {
		t.Fatalf("ListenAndServe: %v", err)
	}
	polltest.Until(t, "the tunnel is up", func() bool {
		_, err := s.ListForwards(uuidA)
		return err == nil
	})

	dst, served := serveOnce(t)
	src := freePort(t)
	if err := s.Reverse(&Filter{UUID: uuidA}, src, "127.0.0.1", dst); err != nil {
		t.Fatalf("Reverse: %v", err)
	}
	checkReverse(t, src, served)
}

// A guest must not open more than MaxTunnelStreams streams.
func TestGuestTunnelStreamLimit(t *testing.T) {
	s := newTestServer(t, nil)
	_, path := s.bind(t, uuidA)
	g := newRawGuest(t, mustDial(t, s, path, "", uuidA))
	polltest.Until(t, "the tunnel is up", func() bool {
		_, err := s.ListForwards(uuidA)
		return err == nil
	})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port

	errs := make(chan error, 1)
	go func() { errs <- s.Reverse(nil, 1000, "127.0.0.1", port) }()
	g.send(t, tunnelMessage{Type: minitunnel.DATA, TID: g.next(t).TID, Ack: true})
	if err := <-errs; err != nil {
		t.Fatalf("Reverse: %v", err)
	}

	connects := make([]tunnelMessage, MaxTunnelStreams+1)
	for i := range connects {
		connects[i] = tunnelMessage{Type: minitunnel.CONNECT, TID: i + 1, Host: "127.0.0.1", Port: port}
	}
	g.send(t, connects...)

	if r := g.next(t); r.TID != len(connects) || r.Type != minitunnel.CLOSED || r.Error == "" {
		t.Fatalf("reply = %+v, want a refusal of stream %d", r, len(connects))
	}
}

// A handler that waits for a tunnel consumer that does not read must not hold
// Destroy, and Destroy must end the goroutines of the tunnel.
func TestDestroyWithStalledTunnel(t *testing.T) {
	ignore := goleak.IgnoreCurrent()

	handled := make(chan struct{}, 16)
	s := newTestServer(t, func(m *Message) {
		if m.Type == MESSAGE_TUNNEL {
			handled <- struct{}{}
		}
	})
	_, path := s.bind(t, uuidA)
	tc := mustDial(t, s, path, "", uuidA)
	g := newRawGuest(t, tc)

	port := freePort(t)
	polltest.Until(t, "the server forwards the port", func() bool {
		return s.Forward(uuidA, port, "127.0.0.1", 80) == nil
	})

	user, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		t.Fatal(err)
	}
	defer user.Close()
	user.(*net.TCPConn).SetReadBuffer(4096)

	connect := g.next(t)
	if connect.Type != minitunnel.CONNECT {
		t.Fatalf("tunnel message = %+v, want CONNECT", connect)
	}

	// The first message is larger than the socket buffers, and user does not
	// read. The others then fill the queue of the stream, so the handler
	// cannot finish the write of the last cc message.
	g.send(t, tunnelMessage{Type: minitunnel.DATA, TID: connect.TID, Data: make([]byte, 8<<20)})
	small := make([]tunnelMessage, 3000)
	for i := range small {
		small[i] = tunnelMessage{Type: minitunnel.DATA, TID: connect.TID, Data: []byte("x")}
	}
	g.send(t, small...)

	for _, what := range []string{"handshake", "large message", "small messages"} {
		select {
		case <-handled:
		case <-time.After(5 * time.Second):
			t.Fatalf("the server did not get the %v", what)
		}
	}

	polltest.Within(t, "Destroy", s.Destroy)

	tc.conn.Close()
	goleak.VerifyNone(t, ignore)
}

// A guest that sends tunnel requests and does not read the replies must lose
// its connection when a reply times out. Its handler must not wait for ever.
func TestUnreadTunnelRepliesDropClient(t *testing.T) {
	ignore := goleak.IgnoreCurrent()

	const addr = "cc"

	s := newTestServer(t, nil)
	s.RegisterVM(&fakeVM{uuid: uuidA, tags: map[string]string{}})

	// a write to a net.Pipe blocks until the other end reads
	clientConn, serverConn := net.Pipe()
	defer clientConn.Close()

	ln := &oneConnListener{conns: make(chan net.Conn, 1), closed: make(chan struct{})}
	ln.conns <- serverConn
	s.listenersLock.Lock()
	s.listeners[addr] = ln
	s.listenersLock.Unlock()
	go s.serve(addr, ln, uuidA)

	tc, _, err := handshake(t, clientConn, "")
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}
	g := newRawGuest(t, tc)

	old := writeTimeout.Swap(int64(50 * time.Millisecond))
	defer writeTimeout.Store(old)

	connects := make([]tunnelMessage, 2000)
	for i := range connects {
		connects[i] = tunnelMessage{Type: minitunnel.CONNECT, TID: i + 1, Host: "127.0.0.1", Port: 80}
	}
	g.send(t, connects...)

	polltest.Until(t, "the client is removed", func() bool { return !s.HasClient(uuidA) })

	polltest.Within(t, "Destroy", s.Destroy)
	goleak.VerifyNone(t, ignore)
}
