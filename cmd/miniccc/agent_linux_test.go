// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bytes"
	"encoding/gob"
	"errors"
	"io"
	"net"
	"os"
	"runtime"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/internal/ron"
)

const agentUUID = "a1b2c3d4-0000-4000-8000-000000000001"

// agent is miniccc in the test process: resetClient, mux, and what they start.
// Each dial gives it a new connection.
type agent struct {
	hosts chan *agentConn // the connections, in the order of the dials
	stop  atomic.Bool     // the next dial ends the agent
	ended chan struct{}   // closed by the dial that ends the agent
}

// agentConn is the guest end of a connection. host is the other end if the
// test plays the server.
type agentConn struct {
	net.Conn
	host       net.Conn
	failWrites atomic.Bool
}

func (c *agentConn) Write(p []byte) (int, error) {
	if c.failWrites.Load() {
		return 0, syscall.EPIPE
	}
	return c.Conn.Write(p)
}

// startAgent runs miniccc with the given UUID in this process. With a nil
// dial, the test plays the server, see accept.
func startAgent(t *testing.T, uuid string, dial func() (net.Conn, error)) *agent {
	t.Helper()

	others := goleak.IgnoreCurrent()
	setVar(t, f_family, "unix")
	setVar(t, f_serial, "")
	setVar(t, f_uuid, agentUUID)
	setVar(t, f_path, t.TempDir())
	setVar(t, &reconnectWait, time.Millisecond)
	setVar(t, &reconnectBackoff, time.Millisecond)
	setVar(t, &RetryInterval, time.Millisecond)
	NewClient()
	client.Lock()
	client.UUID = uuid
	client.Responses = nil // of an earlier test
	client.Unlock()

	a := &agent{hosts: make(chan *agentConn, 16), ended: make(chan struct{})}
	var last *agentConn
	setVar(t, &netDial, func(string, string) (net.Conn, error) {
		if a.stop.Load() {
			// dial releases the client lock, and the agent is gone
			close(a.ended)
			runtime.Goexit()
		}

		c := &agentConn{}
		if dial == nil {
			c.Conn, c.host = net.Pipe()
		} else if conn, err := dial(); err != nil {
			return nil, err
		} else {
			c.Conn = conn
		}
		client.writeMu.Lock()
		last = c
		client.writeMu.Unlock()
		a.hosts <- c
		return c, nil
	})

	t.Cleanup(func() {
		a.stop.Store(true)
		client.writeMu.Lock()
		if last != nil {
			last.Close()
		}
		client.writeMu.Unlock()
		polltest.Within(t, "the end of the agent", func() { <-a.ended })

		kill(-1)
		setEncoder(nil)
		ufsReset()
		goleak.VerifyNone(t, others) // the lost connections left nothing behind
		client.Lock()
		defer client.Unlock()
		client.conn, client.dec, client.Tags, client.Responses, client.UUID = nil, nil, nil, nil, ""
		sess = nil
	})

	go resetClient()
	return a
}

// host is the server end of a connection of the agent.
type host struct {
	*agentConn
	enc  *gob.Encoder
	msgs chan *ron.Message // what the agent sends after the handshake
}

// dialed waits for the next connection of the agent.
func (a *agent) dialed(t *testing.T) *agentConn {
	t.Helper()

	select {
	case c := <-a.hosts:
		return c
	case <-time.After(5 * time.Second):
		t.Fatal("the agent did not dial")
		return nil
	}
}

// accept waits for the next connection and does the handshake as the server. It
// calls each function of during while the agent sends its handshake.
func (a *agent) accept(t *testing.T, during ...func()) *host {
	t.Helper()

	c := a.dialed(t)
	h := &host{agentConn: c, enc: gob.NewEncoder(c.host), msgs: make(chan *ron.Message, 4096)}
	t.Cleanup(func() { c.host.Close() })

	// the test fails and does not hang if the agent does not read or write
	c.host.SetDeadline(time.Now().Add(10 * time.Second))

	var magic [3]byte
	if _, err := io.ReadFull(c.host, magic[:]); err != nil || string(magic[:]) != "RON" {
		t.Fatalf("magic bytes = %q, %v", magic, err)
	}
	if _, err := io.WriteString(c.host, "RON"); err != nil {
		t.Fatal(err)
	}
	var first [1]byte
	if _, err := io.ReadFull(c.host, first[:]); err != nil {
		t.Fatal(err)
	}
	for _, f := range during {
		f()
	}

	dec := gob.NewDecoder(io.MultiReader(bytes.NewReader(first[:]), c.host))
	m := new(ron.Message)
	if err := dec.Decode(m); err != nil || m.Type != ron.MESSAGE_CLIENT || m.Client == nil {
		t.Fatalf("handshake = %+v, %v", m, err)
	}
	h.msgs <- m
	go func() {
		for {
			m := new(ron.Message)
			if dec.Decode(m) != nil {
				return
			}
			h.msgs <- m
		}
	}()

	m = &ron.Message{Type: ron.MESSAGE_CLIENT, Client: &ron.Client{UUID: agentUUID}}
	h.send(t, m)
	return h
}

// send sends a message to the agent.
func (h *host) send(t *testing.T, m *ron.Message) {
	t.Helper()

	if err := h.enc.Encode(m); err != nil {
		t.Fatalf("send %v: %v", m.Type, err)
	}
}

// next returns the next message of the agent with the type.
func (h *host) next(t *testing.T, typ ron.Type) *ron.Message {
	t.Helper()

	for deadline := time.After(5 * time.Second); ; {
		select {
		case m := <-h.msgs:
			if m.Type == typ {
				return m
			}
		case <-deadline:
			t.Fatalf("the agent sent no %v message", typ)
		}
	}
}

// tunnel sends messages through the cc connection as the minitunnel of the
// server.
type tunnel struct {
	h   *host
	buf bytes.Buffer
	enc *gob.Encoder
}

// tunnelMsg has the fields of a minitunnel message.
type tunnelMsg struct {
	Type   int
	TID    int
	Source int
	Host   string
	Port   int
	Data   []byte
}

// types of a tunnelMsg
const (
	tunnelConnect = 1
	tunnelData    = 3
	tunnelForward = 4
)

// tunnel starts the tunnel of the connection.
func (h *host) tunnel(t *testing.T) *tunnel {
	t.Helper()

	tun := &tunnel{h: h}
	tun.enc = gob.NewEncoder(&tun.buf)
	if err := tun.send(tunnelMsg{}); err != nil {
		t.Fatal(err)
	}
	h.next(t, ron.MESSAGE_TUNNEL)
	return tun
}

func (tun *tunnel) send(m tunnelMsg) error {
	tun.buf.Reset()
	tun.enc.Encode(m)
	return tun.h.enc.Encode(&ron.Message{Type: ron.MESSAGE_TUNNEL, Tunnel: bytes.Clone(tun.buf.Bytes())})
}

// connect makes the agent connect to a new server, and returns the end of the
// server.
func (tun *tunnel) connect(t *testing.T) net.Conn {
	t.Helper()

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	tun.send(tunnelMsg{Type: tunnelConnect, TID: 1, Host: "127.0.0.1", Port: l.Addr().(*net.TCPAddr).Port})
	conn, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	return conn
}

// A tunnel ends with its cc connection. Its data must not go to the next one,
// where the server does not know it.
func TestTunnelEndsWithConnection(t *testing.T) {
	a := startAgent(t, agentUUID, nil)
	h := a.accept(t)
	conn := h.tunnel(t).connect(t)
	defer conn.Close()

	h.host.Close()
	next := a.accept(t, func() {
		if _, err := conn.Write([]byte("late")); err != nil {
			t.Fatal(err)
		}
		time.Sleep(50 * time.Millisecond) // a wrong send waits for the handshake
	})
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Read(make([]byte, 1)); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("read of the tunnel after the lost connection: %v, want its end", err)
	}
	for range 3 { // the handshake, the late data, and a heartbeat
		if m := <-next.msgs; m.Type == ron.MESSAGE_TUNNEL {
			t.Error("the next connection got data of the tunnel")
		}
	}
}

// Bug: mux waited for good for a tunnel that did not read, and the agent did
// not see the lost connection.
func TestMuxReconnectsWhenTunnelDoesNotRead(t *testing.T) {
	t.Run("no tunnel handshake", func(t *testing.T) {
		a := startAgent(t, agentUUID, nil)
		h := a.accept(t)
		for range 3 {
			h.enc.Encode(&ron.Message{Type: ron.MESSAGE_TUNNEL, Tunnel: []byte("\x07garbage")})
		}
		a.accept(t)
	})

	t.Run("no answers", func(t *testing.T) {
		a := startAgent(t, agentUUID, nil)
		h := a.accept(t)
		tun := h.tunnel(t)

		// the tunnel answers each request, because it cannot listen on the port
		h.failWrites.Store(true)
		for tun.send(tunnelMsg{Type: tunnelForward, TID: 1, Source: -1}) == nil {
		}
		a.accept(t)
	})

	t.Run("destination does not read", func(t *testing.T) {
		shortWriteTimeout(t, 500*time.Millisecond)
		a := startAgent(t, agentUUID, nil)
		h := a.accept(t)
		tun := h.tunnel(t)

		conn := tun.connect(t)
		defer conn.Close()

		data := make([]byte, 16<<10)
		for tun.send(tunnelMsg{Type: tunnelData, TID: 1, Data: data}) == nil {
		}
		a.accept(t)
	})
}

// Bug: file chunks that no command waits for filled the queue, and mux waited
// for good.
func TestMuxReconnectsWhenNoCommandTakesFiles(t *testing.T) {
	setVar(t, &fileIdleTimeout, 50*time.Millisecond)
	a := startAgent(t, agentUUID, nil)
	h := a.accept(t)

	for range cap(newSession(nil).files) + 2 {
		if h.enc.Encode(chunk("a", 0, "x", false)) != nil {
			break
		}
	}
	a.accept(t)
}

// The agent connects again after each kind of error, and after a server that
// rejects it.
func TestMuxReconnects(t *testing.T) {
	a := startAgent(t, agentUUID, nil)

	// the server closes the connection before and after the handshake
	a.dialed(t).host.Close()
	a.accept(t).host.Close()

	// a message that is not gob
	h := a.accept(t)
	h.host.Write([]byte("\x07garbage"))

	// a type and a pipe mode that the agent does not know keep the connection
	h = a.accept(t)
	h.send(t, &ron.Message{Type: 99})
	h.send(t, &ron.Message{Type: ron.MESSAGE_PIPE, PipeMode: 99})
	h.send(t, &ron.Message{Type: ron.MESSAGE_HEARTBEAT})
	h.send(t, &ron.Message{Type: ron.MESSAGE_COMMAND, Commands: map[int]*ron.Command{1: {ID: 1, Command: []string{"echo", "hi"}}}})
	for {
		if m := h.next(t, ron.MESSAGE_CLIENT); len(m.Client.Responses) != 0 {
			if got := m.Client.Responses[0]; got.ID != 1 || got.Stdout != "hi\n" {
				t.Errorf("response = %+v, want the output", got)
			}
			break
		}
	}
	if len(a.hosts) != 0 {
		t.Error("the agent dialed again after an unknown message")
	}
}

// A client on a serial port with no UUID takes the one that the server sends.
func TestMuxAdoptsUUID(t *testing.T) {
	a := startAgent(t, "", nil)
	h := a.accept(t)

	if m := h.next(t, ron.MESSAGE_CLIENT); m.UUID != "" {
		t.Errorf("handshake with the UUID %q, want none", m.UUID)
	}
	if m := h.next(t, ron.MESSAGE_CLIENT); m.UUID != agentUUID {
		t.Errorf("heartbeat with the UUID %q, want %q", m.UUID, agentUUID)
	}
}
