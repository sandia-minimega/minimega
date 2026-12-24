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
	"syscall"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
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

// Bug: after DisconnectUFS returned, the goroutine of the session could send
// UFS_CLOSE, which ended the next session in the guest.
func TestDisconnectUFSWaitsForSession(t *testing.T) {
	s, c, msgs := ufsTestClient(t)
	for range 100 {
		for len(msgs) > 0 {
			<-msgs // a full channel blocks the writes to the guest
		}
		port, err := s.ListenUFS("client")
		if err != nil {
			t.Fatal(err)
		}
		peer, err := net.Dial("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
		if err != nil {
			t.Fatal(err)
		}
		polltest.Until(t, "the session has a connection", func() bool {
			_, conn := ufsState(c)
			return conn != nil
		})
		c.Lock()
		done := c.ufsDone
		c.Unlock()

		peer.Close()
		if err := s.DisconnectUFS("client"); err != nil {
			t.Fatal(err)
		}
		select {
		case <-done:
		default:
			t.Fatal("the goroutine of the session runs after DisconnectUFS")
		}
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

// listeningSockets returns the listening sockets of this process.
func listeningSockets(t *testing.T) map[string]bool {
	t.Helper()

	fds, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}

	res := map[string]bool{}
	for _, e := range fds {
		fd, err := strconv.Atoi(e.Name())
		if err != nil {
			t.Fatal(err)
		}
		if v, err := syscall.GetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_ACCEPTCONN); err != nil || v == 0 {
			continue
		}
		if name, err := os.Readlink("/proc/self/fd/" + e.Name()); err == nil {
			res[name] = true
		}
	}

	return res
}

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

	before := listeningSockets(t)
	if port, err := s.ListenUFS("client"); err == nil || err.Error() != "client disconnected: client" {
		t.Errorf("ListenUFS = %d, %v; want client disconnected", port, err)
	}
	if l, _ := ufsState(c); l != nil {
		l.Close()
		t.Error("the dropped client has a UFS listener")
	}
	for name := range listeningSockets(t) {
		if !before[name] {
			t.Errorf("ListenUFS left %v open", name)
		}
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

// Bug: a second ListenUFS left the connection of the first one open, and the end
// of that connection sent UFS_CLOSE to the guest.
func TestListenUFSClosesReplacedConn(t *testing.T) {
	s, c, msgs := ufsTestClient(t)
	t.Cleanup(c.closePipes)

	port, err := s.ListenUFS("client")
	if err != nil {
		t.Fatal(err)
	}
	peer, err := net.Dial("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	polltest.Until(t, "the connection is recorded", func() bool {
		_, conn := ufsState(c)
		return conn != nil
	})

	if _, err := s.ListenUFS("client"); err != nil {
		t.Fatal(err)
	}

	if _, conn := ufsState(c); conn != nil {
		t.Error("the new session has the connection of the replaced one")
	}
	peer.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := peer.Read(make([]byte, 1)); err != io.EOF {
		t.Errorf("the replaced connection is still open: read error %v", err)
	}

	for range 2 {
		if m := <-msgs; m.UfsMode != UFS_OPEN {
			t.Errorf("got ufs mode %v, want UFS_OPEN", m.UfsMode)
		}
	}
	select {
	case m := <-msgs:
		t.Errorf("the replaced session sent ufs mode %v", m.UfsMode)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestUFSErrors(t *testing.T) {
	a, b := net.Pipe()
	a.Close()
	b.Close()
	s := &Server{clients: map[string]*client{"closed": newGuestClient("closed", a)}}

	_, listenMissing := s.ListenUFS("missing")
	_, listenClosed := s.ListenUFS("closed")

	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"ListenUFS for a missing client", listenMissing, "no such client: missing"},
		{"DisconnectUFS for a missing client", s.DisconnectUFS("missing"), "no such client: missing"},
		{"ListenUFS on a closed connection", listenClosed, io.ErrClosedPipe.Error()},
	} {
		if tc.err == nil || tc.err.Error() != tc.want {
			t.Errorf("%v: error = %v, want %v", tc.name, tc.err, tc.want)
		}
	}
	if l, _ := ufsState(s.clients["closed"]); l != nil {
		l.Close()
		t.Error("the closed client has a UFS listener")
	}
}

func TestUFSSession(t *testing.T) {
	s := newSessionServer(t, newSessionVM(sessionUUID))

	c, p, err := handshakePipe(t, s, "", clientHello(sessionUUID), "")
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}
	startSession(t, s, c)

	// the server drops data that arrives before a connection
	p.send(t, &Message{Type: MESSAGE_UFS, UUID: sessionUUID, UfsMode: UFS_DATA, Tunnel: []byte("early")})
	// the server reads this message, which has no effect, only after "early"
	p.send(t, &Message{Type: MESSAGE_COMMAND, UUID: sessionUUID})

	port, err := s.ListenUFS(sessionUUID)
	if err != nil {
		t.Fatal(err)
	}
	if m := p.nextOf(t, MESSAGE_UFS); m.UfsMode != UFS_OPEN {
		t.Fatalf("got ufs mode %v, want UFS_OPEN", m.UfsMode)
	}

	conn, err := net.Dial("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	if _, err := io.WriteString(conn, "from the host"); err != nil {
		t.Fatal(err)
	}
	if m := p.nextOf(t, MESSAGE_UFS); m.UfsMode != UFS_DATA || string(m.Tunnel) != "from the host" {
		t.Fatalf("guest got ufs mode %v with %q", m.UfsMode, m.Tunnel)
	}

	p.send(t, &Message{Type: MESSAGE_UFS, UUID: sessionUUID, UfsMode: UFS_DATA, Tunnel: []byte("from the guest")})
	buf := make([]byte, len("from the guest"))
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != "from the guest" {
		t.Fatalf("host got %q, %v", buf, err)
	}

	// the end of the connection ends the mount on the guest, but not the listener
	conn.Close()
	if m := p.nextOf(t, MESSAGE_UFS); m.UfsMode != UFS_CLOSE {
		t.Fatalf("got ufs mode %v, want UFS_CLOSE", m.UfsMode)
	}
	if err := s.DisconnectUFS(sessionUUID); err != nil {
		t.Fatalf("DisconnectUFS: %v", err)
	}
	if m := p.nextOf(t, MESSAGE_UFS); m.UfsMode != UFS_CLOSE {
		t.Fatalf("got ufs mode %v, want UFS_CLOSE", m.UfsMode)
	}
}
