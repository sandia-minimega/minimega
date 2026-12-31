// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

//go:build linux
// +build linux

package main

import (
	"encoding/gob"
	"errors"
	"io"
	"net"
	"os"
	"runtime"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/ron"
)

// faultConn is the guest end of a connection. After fail, Read and Write
// return the given errors, as on a vsock connection after a transport reset.
type faultConn struct {
	net.Conn

	mu                sync.Mutex
	readErr, writeErr error
}

// fail makes Read return readErr and Write return writeErr. A readErr also
// ends a pending Read.
func (c *faultConn) fail(readErr, writeErr error) {
	c.mu.Lock()
	c.readErr, c.writeErr = readErr, writeErr
	c.mu.Unlock()

	if readErr != nil {
		c.Conn.Close()
	}
}

func (c *faultConn) errs() (error, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.readErr, c.writeErr
}

func (c *faultConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if readErr, _ := c.errs(); readErr != nil {
		return 0, readErr
	}

	return n, err
}

func (c *faultConn) Write(b []byte) (int, error) {
	if _, writeErr := c.errs(); writeErr != nil {
		return 0, writeErr
	}

	return c.Conn.Write(b)
}

// shortReconnectWait makes the client dial again soon after a lost connection.
func shortReconnectWait(t *testing.T) {
	old := reconnectWait
	reconnectWait = time.Millisecond
	t.Cleanup(func() { reconnectWait = old })
}

// serveBound acts as the host end of a channel bound to uuid: it answers the
// handshake, sends the UUIDs that the client claimed on claims, and reads
// messages until host closes. Like ron.Server, it refuses another UUID.
func serveBound(host net.Conn, uuid string, claims chan<- [2]string) {
	defer host.Close()

	var magic [3]byte
	if _, err := io.ReadFull(host, magic[:]); err != nil {
		return
	}
	if _, err := io.WriteString(host, "RON"); err != nil {
		return
	}

	enc, dec := gob.NewEncoder(host), gob.NewDecoder(host)

	var m ron.Message
	if err := dec.Decode(&m); err != nil || m.Client == nil {
		return
	}
	claims <- [2]string{m.UUID, m.Client.UUID}

	switch m.Client.UUID {
	case "":
		m.UUID, m.Client.UUID = uuid, uuid
	case uuid:
	default:
		return
	}

	if err := enc.Encode(&m); err != nil {
		return
	}

	for dec.Decode(&m) == nil {
	}
}

// waitBound waits until the server acknowledged a handshake as want.
func waitBound(t *testing.T, want string) {
	t.Helper()

	deadline := time.Now().Add(10 * time.Second)
	for {
		got := clientUUID()
		if got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("client UUID = %q, want %q", got, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// reconnectHost is the host side of a client loop that the test runs: each
// dial gets a new connection, bound to the next UUID in bound. The dial after
// the last one stops the client loop.
type reconnectHost struct {
	guests  chan *faultConn
	claims  chan [2]string
	stopped chan struct{}
}

// startClient starts the client loop.
func startClient(t *testing.T, bound []string) *reconnectHost {
	t.Helper()

	saveClientFlags(t)
	*f_family, *f_serial, *f_uuid = "vsock", "", ""
	NewClient()
	shortReconnectWait(t)

	h := &reconnectHost{
		guests:  make(chan *faultConn, len(bound)),
		claims:  make(chan [2]string, len(bound)),
		stopped: make(chan struct{}),
	}

	dialer := vsockDialer
	t.Cleanup(func() {
		select {
		case <-h.stopped:
		case <-time.After(10 * time.Second):
			t.Error("client loop did not stop")
		}

		resetClientState()
		vsockDialer = dialer
	})

	calls := 0
	vsockDialer = func(int) (net.Conn, error) {
		if calls == len(bound) {
			// stop the client loop; dial releases the client lock
			close(h.stopped)
			runtime.Goexit()
		}

		guest, host := net.Pipe()
		go serveBound(host, bound[calls], h.claims)
		calls++

		g := &faultConn{Conn: guest}
		h.guests <- g

		return g, nil
	}

	go resetClient()

	return h
}

// connected waits for the next connection and its handshake as want.
func (h *reconnectHost) connected(t *testing.T, want string) *faultConn {
	t.Helper()

	var g *faultConn
	select {
	case g = <-h.guests:
	case <-h.stopped:
		t.Fatal("client loop stopped")
	case <-time.After(10 * time.Second):
		t.Fatal("client did not dial")
	}

	select {
	case <-h.claims:
	case <-time.After(10 * time.Second):
		t.Fatal("no handshake")
	}

	waitBound(t, want)

	return g
}

// TestReconnect ends the connection with each error that a lost vsock
// connection can give and checks that miniccc connects again once and
// completes the handshake.
func TestReconnect(t *testing.T) {
	for _, e := range []struct {
		name string
		err  error
	}{
		{"EOF", io.EOF},
		{"ECONNRESET", syscall.ECONNRESET},
		{"ENOTCONN", syscall.ENOTCONN},
		{"EPIPE", syscall.EPIPE},
		{"ESHUTDOWN", syscall.ESHUTDOWN},
		{"ECONNABORTED", syscall.ECONNABORTED},
	} {
		t.Run(e.name, func(t *testing.T) {
			h := startClient(t, []string{testUUIDA, testUUIDB})

			first := h.connected(t, testUUIDA)

			// errors as the vsock connection, an *os.File, gives them
			opErr := func(op string) error {
				if errors.Is(e.err, io.EOF) {
					return e.err
				}
				return &os.PathError{Op: op, Path: "vsock:2:9002", Err: e.err}
			}

			first.fail(opErr("read"), opErr("write"))

			second := h.connected(t, testUUIDB)

			select {
			case <-h.stopped:
				t.Fatal("client connected again after the second handshake")
			case <-time.After(100 * time.Millisecond):
			}

			// end the last connection, so that the client loop dials and stops
			second.fail(io.EOF, nil)
		})
	}
}

// TestHostBoundReconnectClaimsNoUUID restores a snapshot of a vsock guest
// into another VM: the second connection is bound to another UUID.
func TestHostBoundReconnectClaimsNoUUID(t *testing.T) {
	saveClientFlags(t)
	*f_family, *f_serial, *f_uuid = "vsock", "", ""
	NewClient()
	shortReconnectWait(t)

	bound := []string{testUUIDA, testUUIDB}
	hosts := make(chan net.Conn, len(bound))
	claims := make(chan [2]string, len(bound))
	stopped := make(chan struct{})

	dialer := vsockDialer
	calls := 0
	vsockDialer = func(int) (net.Conn, error) {
		if calls == len(bound) {
			// stop the client loop; dial releases the client lock
			close(stopped)
			runtime.Goexit()
		}

		guest, host := net.Pipe()
		go serveBound(host, bound[calls], claims)
		calls++
		hosts <- host

		return guest, nil
	}

	go resetClient()

	for i, want := range bound {
		var host net.Conn
		select {
		case host = <-hosts:
		case <-time.After(10 * time.Second):
			t.Fatalf("connection %d: client did not dial", i+1)
		}

		select {
		case got := <-claims:
			if got != [2]string{} {
				t.Errorf("connection %d: handshake claimed message UUID %q, client UUID %q; want empty", i+1, got[0], got[1])
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("connection %d: no handshake", i+1)
		}

		waitBound(t, want)

		// the connection resets, as when the snapshot is restored
		host.Close()
	}

	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("client did not reconnect")
	}

	resetClientState()
	vsockDialer = dialer
}
