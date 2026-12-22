// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package ron

import (
	"encoding/gob"
	"errors"
	"io"
	"net"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"
)

// blockedWriter signals the first Write and then blocks until release closes.
type blockedWriter struct {
	once    sync.Once
	started chan struct{}
	release chan struct{}
}

func (w *blockedWriter) Write(p []byte) (int, error) {
	w.once.Do(func() { close(w.started) })
	<-w.release

	return len(p), nil
}

func TestUFSMessageDoesNotWaitForDisconnectSend(t *testing.T) {
	w := &blockedWriter{
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(w.release) }) }
	defer release()

	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	ufsConn, peer := net.Pipe()
	defer ufsConn.Close()
	defer peer.Close()

	c := &client{
		Client:      &Client{UUID: "client"},
		enc:         gob.NewEncoder(w),
		ufsListener: l,
		ufsConn:     ufsConn,
	}
	s := &Server{clients: map[string]*client{"client": c}}

	disconnected := make(chan error, 1)
	go func() { disconnected <- s.DisconnectUFS("client") }()

	select {
	case <-w.started:
	case <-time.After(5 * time.Second):
		t.Fatal("DisconnectUFS did not send UFS_CLOSE")
	}

	// the guest sends UFS data while the host is blocked on UFS_CLOSE
	received := make(chan struct{})
	go func() {
		c.ufsMessage(&Message{Type: MESSAGE_UFS, UfsMode: UFS_DATA, Tunnel: []byte("data")})
		close(received)
	}()

	select {
	case <-received:
	case <-time.After(5 * time.Second):
		t.Fatal("ufsMessage blocked while DisconnectUFS was sending")
	}

	release()

	select {
	case err := <-disconnected:
		if err != nil {
			t.Fatalf("DisconnectUFS: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("DisconnectUFS did not return")
	}

	c.Lock()
	gotListener, gotConn := c.ufsListener, c.ufsConn
	c.Unlock()
	if gotListener != nil || gotConn != nil {
		t.Fatalf("UFS state was not cleared: listener=%v conn=%v", gotListener, gotConn)
	}

	if _, err := l.Accept(); err == nil {
		t.Fatal("UFS listener is still open")
	}
	if _, err := peer.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("UFS connection is still open: read error %v", err)
	}
}

func TestDisconnectUFSNotRunning(t *testing.T) {
	c := &client{Client: &Client{UUID: "client"}}
	s := &Server{clients: map[string]*client{"client": c}}

	if err := s.DisconnectUFS("client"); err == nil {
		t.Fatal("expected an error when UFS is not running")
	}
}

// ufsTestClient returns a registered client whose messages arrive on the
// returned channel.
func ufsTestClient(t *testing.T) (*Server, *client, <-chan *Message) {
	t.Helper()

	r, w := io.Pipe()
	t.Cleanup(func() { r.Close() })

	msgs := make(chan *Message, 16)
	go func() {
		dec := gob.NewDecoder(r)
		for {
			m := &Message{}
			if err := dec.Decode(m); err != nil {
				return
			}
			msgs <- m
		}
	}()

	c := &client{
		Client: &Client{UUID: "client"},
		uuid:   "client",
		enc:    gob.NewEncoder(w),
	}
	s := &Server{clients: map[string]*client{"client": c}}

	return s, c, msgs
}

func ufsState(c *client) (net.Listener, net.Conn) {
	c.Lock()
	defer c.Unlock()

	return c.ufsListener, c.ufsConn
}

// An old listener that closes after a new ListenUFS must not clear the new
// listener.
func TestListenUFSOldListenerKeepsNewSession(t *testing.T) {
	s, c, _ := ufsTestClient(t)

	if _, err := s.ListenUFS("client"); err != nil {
		t.Fatal(err)
	}
	l1, _ := ufsState(c)

	if _, err := s.ListenUFS("client"); err != nil {
		t.Fatal(err)
	}
	l2, _ := ufsState(c)
	defer l2.Close()

	l1.Close()

	for i := 0; i < 20; i++ {
		if l, _ := ufsState(c); l != l2 {
			t.Fatalf("old listener cleared the new one: %v", l)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// An old connection that ends after a new session started must not clear the
// new connection or send UFS_CLOSE.
func TestListenUFSOldConnKeepsNewSession(t *testing.T) {
	s, c, msgs := ufsTestClient(t)

	port, err := s.ListenUFS("client")
	if err != nil {
		t.Fatal(err)
	}
	l, _ := ufsState(c)
	defer l.Close()
	if m := <-msgs; m.UfsMode != UFS_OPEN {
		t.Fatalf("got ufs mode %v, want UFS_OPEN", m.UfsMode)
	}

	peer, err := net.Dial("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()

	var conn1 net.Conn
	for i := 0; i < 500 && conn1 == nil; i++ {
		_, conn1 = ufsState(c)
		time.Sleep(time.Millisecond)
	}
	if conn1 == nil {
		t.Fatal("accept goroutine did not record the connection")
	}

	// a new session replaces the connection
	conn2, peer2 := net.Pipe()
	defer conn2.Close()
	defer peer2.Close()
	c.Lock()
	c.ufsConn = conn2
	c.Unlock()

	peer.Close()

	select {
	case m := <-msgs:
		t.Fatalf("old connection sent ufs mode %v", m.UfsMode)
	case <-time.After(200 * time.Millisecond):
	}

	if _, conn := ufsState(c); conn != conn2 {
		t.Fatalf("old connection cleared the new one: %v", conn)
	}
}

// The listener and connection must close when the client goes away.
func TestRemoveClientClosesUFS(t *testing.T) {
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	ufsConn, peer := net.Pipe()
	defer ufsConn.Close()
	defer peer.Close()

	a, b := net.Pipe()
	defer b.Close()

	c := &client{
		Client:          &Client{UUID: "client"},
		conn:            a,
		cancelHeartbeat: make(chan struct{}),
		ufsListener:     l,
		ufsConn:         ufsConn,
	}
	s := &Server{clients: map[string]*client{"client": c}}

	s.removeClient(c)

	l.(*net.TCPListener).SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := l.Accept(); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatal("UFS listener is still open")
	}
	peer.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := peer.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("UFS connection is still open: read error %v", err)
	}
}

// A connection that arrives while the session ends must not start a tunnel.
// Nothing would close it.
func TestListenUFSDropsConnOfEndedSession(t *testing.T) {
	s, c, msgs := ufsTestClient(t)

	port, err := s.ListenUFS("client")
	if err != nil {
		t.Fatal(err)
	}
	l, _ := ufsState(c)
	defer l.Close()
	if m := <-msgs; m.UfsMode != UFS_OPEN {
		t.Fatalf("got ufs mode %v, want UFS_OPEN", m.UfsMode)
	}

	// The accept goroutine waits for the lock after Accept. The session ends
	// before it gets the lock.
	c.Lock()
	peer, err := net.Dial("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		c.Unlock()
		t.Fatal(err)
	}
	defer peer.Close()
	c.ufsListener = nil
	c.Unlock()

	peer.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := peer.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("connection of the ended session is still open: read error %v", err)
	}
	if _, conn := ufsState(c); conn != nil {
		t.Fatal("connection of the ended session was recorded")
	}
}

// writerFunc is a function that acts as an io.Writer.
type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// Bug: when the server dropped the client during the send of UFS_OPEN, nothing
// closed the new listener.
func TestListenUFSClosesListenerOfDroppedClient(t *testing.T) {
	a, b := net.Pipe()
	t.Cleanup(func() { a.Close(); b.Close() })

	c := newGuestClient("client", a)
	s := &Server{clients: map[string]*client{"client": c}}

	var once sync.Once
	c.enc = gob.NewEncoder(writerFunc(func(p []byte) (int, error) {
		once.Do(func() { s.removeClient(c) })
		return len(p), nil
	}))

	if port, err := s.ListenUFS("client"); err == nil || err.Error() != "client disconnected: client" {
		t.Errorf("ListenUFS = %d, %v; want client disconnected", port, err)
	}
	if l, _ := ufsState(c); l != nil {
		l.Close()
		t.Error("the dropped client has a UFS listener")
	}
}

// Bug: a second ListenUFS left the listener of the first one open.
func TestListenUFSClosesReplacedListener(t *testing.T) {
	s, c, _ := ufsTestClient(t)
	t.Cleanup(c.closePipes)

	first, err := s.ListenUFS("client")
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.ListenUFS("client")
	if err != nil {
		t.Fatal(err)
	}

	if conn, err := net.Dial("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(first))); err == nil {
		conn.Close()
		t.Error("the replaced listener is still open")
	}

	conn, err := net.Dial("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(second)))
	if err != nil {
		t.Fatalf("dial the new listener: %v", err)
	}
	conn.Close()
}
