// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package minitunnel

import (
	"encoding/gob"
	"io"
	"net"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
)

type fakeRemote struct {
	enc *gob.Encoder
	dec *gob.Decoder
}

// startPolicyTunnel dials a tunnel with policy p and returns it with a fake
// remote end that the test drives with raw tunnel messages.
func startPolicyTunnel(t *testing.T, p Policy) (*Tunnel, *fakeRemote) {
	t.Helper()

	local, remote := net.Pipe()
	t.Cleanup(func() {
		local.Close()
		remote.Close()
	})

	r := &fakeRemote{enc: gob.NewEncoder(remote), dec: gob.NewDecoder(remote)}

	errs := make(chan error, 1)
	go func() {
		var hs tunnelMessage
		if err := r.dec.Decode(&hs); err != nil {
			errs <- err
			return
		}
		errs <- r.enc.Encode(&tunnelMessage{Type: HANDSHAKE, Ack: true})
	}()

	tun, err := DialWithPolicy(local, p)
	if err != nil {
		t.Fatalf("DialWithPolicy: %v", err)
	}
	if err := <-errs; err != nil {
		t.Fatalf("remote handshake: %v", err)
	}

	return tun, r
}

func (r *fakeRemote) send(t *testing.T, m *tunnelMessage) {
	t.Helper()

	if err := r.enc.Encode(m); err != nil {
		t.Fatalf("send: %v", err)
	}
}

func (r *fakeRemote) recv(t *testing.T) *tunnelMessage {
	t.Helper()

	res := make(chan *tunnelMessage, 1)
	go func() {
		m := new(tunnelMessage)
		if err := r.dec.Decode(m); err != nil {
			res <- nil
			return
		}
		res <- m
	}()

	select {
	case m := <-res:
		if m == nil {
			t.Fatal("tunnel closed")
		}
		return m
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for tunnel message")
	}

	return nil
}

// allow makes a reverse tunnel to port, so that the remote end may connect to
// it.
func (r *fakeRemote) allow(t *testing.T, tun *Tunnel, port int) {
	t.Helper()

	errs := make(chan error, 1)
	go func() { errs <- tun.Reverse(1000, "127.0.0.1", port) }()

	m := r.recv(t)
	if m.Type != FORWARD {
		t.Fatalf("message = %+v, want FORWARD", m)
	}
	r.send(t, &tunnelMessage{Type: DATA, TID: m.TID, Ack: true})

	if err := <-errs; err != nil {
		t.Fatalf("Reverse: %v", err)
	}
}

func freePort(t *testing.T) int {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	return ln.Addr().(*net.TCPAddr).Port
}

func listen(t *testing.T) (net.Listener, int) {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })

	return ln, ln.Addr().(*net.TCPAddr).Port
}

// accepted reports whether ln accepts a connection within d.
func accepted(t *testing.T, ln net.Listener, d time.Duration) bool {
	t.Helper()

	ln.(*net.TCPListener).SetDeadline(time.Now().Add(d))
	conn, err := ln.Accept()
	if err != nil {
		return false
	}
	t.Cleanup(func() { conn.Close() })

	return true
}

// The remote end may only connect to the destination of a reverse tunnel, and
// it may not make this end listen.
func TestRemoteRequestsRefused(t *testing.T) {
	allowed, allowedPort := listen(t)
	other, otherPort := listen(t)

	reasons := make(chan string, 8)
	tun, r := startPolicyTunnel(t, Policy{OnRefuse: func(reason string) { reasons <- reason }})
	r.allow(t, tun, allowedPort)

	r.send(t, &tunnelMessage{Type: CONNECT, TID: 1, Host: "127.0.0.1", Port: allowedPort})
	if !accepted(t, allowed, 5*time.Second) {
		t.Fatal("connect to the reverse tunnel's destination did not dial")
	}

	for _, m := range []*tunnelMessage{
		{Type: CONNECT, TID: 2, Host: "127.0.0.1", Port: otherPort},
		{Type: CONNECT, TID: 3, Host: "localhost", Port: allowedPort},
		{Type: CONNECT, TID: 4, Host: strings.Repeat("x\n", 4096), Port: allowedPort},
	} {
		r.send(t, m)
		if got := r.recv(t); got.Type != CLOSED || got.TID != m.TID || got.Error != "refused" {
			t.Fatalf("unexpected reply: %+v", got)
		}
		if reason := <-reasons; strings.Contains(reason, "\n") || len(reason) > 1024 {
			t.Errorf("reason has a newline or is too long: %.80q", reason)
		}
	}
	if accepted(t, other, 200*time.Millisecond) || accepted(t, allowed, 200*time.Millisecond) {
		t.Fatal("refused connect dialed")
	}

	port := freePort(t)
	r.send(t, &tunnelMessage{Type: FORWARD, TID: 5, Source: port, Host: "127.0.0.1", Port: allowedPort})
	if m := r.recv(t); m.TID != 5 || !m.Ack || m.Error != "refused" {
		t.Fatalf("unexpected reply: %+v", m)
	}
	if conn, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port))); err == nil {
		conn.Close()
		t.Fatal("refused forward is listening")
	}
	if n := len(reasons); n != 1 {
		t.Fatalf("OnRefuse calls for the forward = %d, want 1", n)
	}
}

func TestPolicyMaxStreams(t *testing.T) {
	ln, port := listen(t)

	tun, r := startPolicyTunnel(t, Policy{MaxStreams: 2})
	r.allow(t, tun, port)

	for tid := 1; tid <= 2; tid++ {
		r.send(t, &tunnelMessage{Type: CONNECT, TID: tid, Host: "127.0.0.1", Port: port})
		if !accepted(t, ln, 5*time.Second) {
			t.Fatalf("stream %d did not dial", tid)
		}
	}

	r.send(t, &tunnelMessage{Type: CONNECT, TID: 3, Host: "127.0.0.1", Port: port})
	if m := r.recv(t); m.Type != CLOSED || m.TID != 3 || !strings.Contains(m.Error, "too many") {
		t.Fatalf("unexpected reply: %+v", m)
	}
}

func TestDuplicateTIDRefused(t *testing.T) {
	ln, port := listen(t)

	tun, r := startPolicyTunnel(t, Policy{})
	r.allow(t, tun, port)

	r.send(t, &tunnelMessage{Type: CONNECT, TID: 5, Host: "127.0.0.1", Port: port})
	if !accepted(t, ln, 5*time.Second) {
		t.Fatal("first connect did not dial")
	}

	r.send(t, &tunnelMessage{Type: CONNECT, TID: 5, Host: "127.0.0.1", Port: port})
	if m := r.recv(t); m.Type != CLOSED || m.TID != 5 || !strings.Contains(m.Error, "already exists") {
		t.Fatalf("unexpected reply: %+v", m)
	}
}

func TestMaxMessageEndsTunnel(t *testing.T) {
	tun, r := startPolicyTunnel(t, Policy{MaxMessage: 1024})

	go r.enc.Encode(&tunnelMessage{Type: DATA, TID: 99, Data: make([]byte, 4096)})

	select {
	case <-tun.quit:
	case <-time.After(5 * time.Second):
		t.Fatal("oversize message did not end the tunnel")
	}
}

// The limit applies to each message, not to all messages of the tunnel.
func TestMaxMessageAllowsManyMessages(t *testing.T) {
	ln, port := listen(t)

	tun, r := startPolicyTunnel(t, Policy{MaxMessage: 1024})
	r.allow(t, tun, port)

	for i := 0; i < 8; i++ {
		r.send(t, &tunnelMessage{Type: DATA, TID: 99, Data: make([]byte, 512)})
	}
	r.send(t, &tunnelMessage{Type: CONNECT, TID: 1, Host: "127.0.0.1", Port: port})
	if !accepted(t, ln, 5*time.Second) {
		t.Fatal("the tunnel ended after messages below the limit")
	}
}

// A CONNECT that fails must give its stream back.
func TestPolicyFailedConnectFreesStream(t *testing.T) {
	ln, port := listen(t)

	tun, r := startPolicyTunnel(t, Policy{MaxStreams: 1})
	closed := freePort(t)
	r.allow(t, tun, port)
	r.allow(t, tun, closed)

	r.send(t, &tunnelMessage{Type: CONNECT, TID: 1, Host: "127.0.0.1", Port: closed})
	if m := r.recv(t); m.Type != CLOSED || m.TID != 1 || m.Error == "" {
		t.Fatalf("reply to a CONNECT that fails = %+v", m)
	}

	r.send(t, &tunnelMessage{Type: CONNECT, TID: 2, Host: "127.0.0.1", Port: port})
	if !accepted(t, ln, 5*time.Second) {
		t.Fatal("CONNECT after a failed one did not dial")
	}
}

// The local end of a forward must close a connection above the stream limit.
func TestPolicyMaxStreamsForward(t *testing.T) {
	var refused atomic.Int32
	tun, r := startPolicyTunnel(t, Policy{
		MaxStreams: 1,
		OnRefuse:   func(string) { refused.Add(1) },
	})

	port := freePort(t)
	if err := tun.Forward(port, "127.0.0.1", 80); err != nil {
		t.Fatal(err)
	}

	dial := func() net.Conn {
		conn, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		return conn
	}

	dial()
	if m := r.recv(t); m.Type != CONNECT {
		t.Fatalf("message for the first connection = %+v, want CONNECT", m)
	}

	if _, err := dial().Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("read on the second connection = %v, want EOF", err)
	}
	if n := refused.Load(); n != 1 {
		t.Fatalf("OnRefuse calls = %d, want 1", n)
	}
}

// A panic while the tunnel handles a message must end the tunnel, not the
// process.
func TestDispatchPanicEndsTunnel(t *testing.T) {
	tun, r := startPolicyTunnel(t, Policy{
		OnRefuse: func(string) { panic("boom") },
	})

	r.send(t, &tunnelMessage{Type: CONNECT, TID: 1, Host: "127.0.0.1", Port: 80})

	select {
	case <-tun.quit:
	case <-time.After(5 * time.Second):
		t.Fatal("the tunnel did not end after a panic")
	}
}

// Close must end the mux and the streams of a tunnel with a peer that does not
// read. The mux then waits for that stream and does not read the transport.
func TestCloseEndsStalledStream(t *testing.T) {
	old := drainTimeout.Swap(int64(50 * time.Millisecond))
	defer drainTimeout.Store(old)

	for _, name := range []string{"connect", "forward"} {
		t.Run(name, func(t *testing.T) {
			ignore := goleak.IgnoreCurrent()

			tun, r := startPolicyTunnel(t, Policy{})

			// peer is the end that does not read
			var peer net.Conn
			tid := 1
			if name == "connect" {
				ln, port := listen(t)
				r.allow(t, tun, port)
				r.send(t, &tunnelMessage{Type: CONNECT, TID: tid, Host: "127.0.0.1", Port: port})

				var err error
				if peer, err = ln.Accept(); err != nil {
					t.Fatal(err)
				}
			} else {
				port := freePort(t)
				if err := tun.Forward(port, "127.0.0.1", 80); err != nil {
					t.Fatal(err)
				}

				var err error
				if peer, err = net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port))); err != nil {
					t.Fatal(err)
				}
				tid = r.recv(t).TID
			}
			defer peer.Close()
			peer.(*net.TCPConn).SetReadBuffer(4096)

			// larger than the socket buffers, so the write to peer blocks
			r.send(t, &tunnelMessage{Type: DATA, TID: tid, Data: make([]byte, 8<<20)})

			// fill the queue of the stream, until the mux reads no more
			sent := make(chan struct{})
			go func() {
				defer close(sent)
				for r.enc.Encode(&tunnelMessage{Type: DATA, TID: tid, Data: []byte("x")}) == nil {
				}
			}()
			polltest.Until(t, "the queue of the stream is full", func() bool {
				tun.chans.Lock()
				defer tun.chans.Unlock()
				c := tun.chans.chans[tid].c
				return len(c) == cap(c)
			})

			tun.Close()
			<-sent

			goleak.VerifyNone(t, ignore)
		})
	}
}
