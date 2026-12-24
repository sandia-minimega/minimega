// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"encoding/gob"
	"io"
	"net"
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

// accept waits for the next connection and does the handshake as the server.
func (a *agent) accept(t *testing.T) *host {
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

	dec := gob.NewDecoder(c.host)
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
