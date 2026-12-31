package minitunnel

import (
	"encoding/gob"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
)

// A mux send blocked on a full queue must give up when the TID is removed,
// otherwise one stalled stream blocks every other stream on the transport.
func TestMuxSendReleasedByRemove(t *testing.T) {
	c := makeChans()
	in := c.add(1)
	for len(in) < cap(in) {
		in <- &tunnelMessage{}
	}

	sent := make(chan error)
	go func() {
		_, err := c.send(1, &tunnelMessage{})
		sent <- err
	}()

	select {
	case <-sent:
		t.Fatal("send to a full queue returned before remove")
	case <-time.After(50 * time.Millisecond):
	}

	c.remove(1, in)

	select {
	case <-sent:
	case <-time.After(5 * time.Second):
		t.Fatal("send still blocked after remove")
	}

	if _, err := c.send(1, &tunnelMessage{}); err == nil {
		t.Fatal("send to a removed TID reported success")
	}
}

// The peer picks the ID of each connection that it asks for.
func TestRepeatedConnectID(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port

	host, guest := net.Pipe()
	defer guest.Close()
	guest.SetDeadline(time.Now().Add(5 * time.Second))
	enc, dec := gob.NewEncoder(guest), gob.NewDecoder(guest)

	// answer the handshake and the reverse tunnel request
	go func() {
		for _, typ := range []int{HANDSHAKE, DATA} {
			var m tunnelMessage
			if dec.Decode(&m) != nil {
				return
			}
			enc.Encode(&tunnelMessage{Type: typ, TID: m.TID, Ack: true})
		}
		io.Copy(io.Discard, guest)
	}()

	tun, err := Dial(host)
	if err != nil {
		t.Fatal(err)
	}
	if err := tun.Reverse(1000, "127.0.0.1", port); err != nil {
		t.Fatal(err)
	}

	connect := &tunnelMessage{Type: CONNECT, TID: 1, Host: "127.0.0.1", Port: port}
	for _, m := range []*tunnelMessage{connect, connect, {Type: DATA, TID: 1, Data: []byte("x")}} {
		if err := enc.Encode(m); err != nil {
			t.Fatal(err)
		}
	}

	// the first connection still carries data
	conn, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.ReadFull(conn, make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
}

// A stall is timed from when the connection stops taking data, so connections
// that stall together end together. Idle time does not count.
func TestMuxSendStallTime(t *testing.T) {
	c := makeChans()
	long := time.Now().Add(-2 * stallLimit).UnixNano()
	for ID, busy := range []bool{true, false} {
		in := c.add(ID)
		r := c.chans[ID]
		if busy {
			in <- &tunnelMessage{}
		}
		r.taken.Store(long)
		for len(in) < cap(in) {
			if _, err := c.send(ID, &tunnelMessage{}); err != nil {
				t.Fatal(err)
			}
		}

		sent := make(chan error, 1)
		go func() {
			_, err := c.send(ID, &tunnelMessage{})
			sent <- err
		}()
		select {
		case err := <-sent:
			if !busy || err != errStalled {
				t.Errorf("busy %v: send to a full queue = %v", busy, err)
			}
		case <-time.After(50 * time.Millisecond):
			if busy {
				t.Error("send waits for a connection that stopped long ago")
			}
			<-in
			if err := <-sent; err != nil {
				t.Errorf("send after the connection took a message = %v", err)
			}
		}
	}
}

// peer is the end of a tunnel that asks this end to connect. It uses dial in
// place of net.Dial.
type peer struct {
	*testing.T
	enc *gob.Encoder
	dec *gob.Decoder
}

func newPeer(t *testing.T, dial func(addr string) (net.Conn, error)) *peer {
	t.Helper()

	p, local := newPipe(t, dial)
	served := make(chan error, 1)
	go func() { served <- ListenAndServe(local) }()
	p.send(tunnelMessage{Type: HANDSHAKE})
	p.next()
	if err := <-served; err != nil {
		t.Fatal(err)
	}

	return p
}

// newGuest is like newPeer, but this end is the one that called Dial, as in
// minimega. It asked for a reverse tunnel to slow:80.
func newGuest(t *testing.T, dial func(addr string) (net.Conn, error)) (*Tunnel, *peer) {
	t.Helper()

	p, local := newPipe(t, dial)
	var tun *Tunnel
	done := make(chan error, 1)
	go func() {
		var err error
		if tun, err = Dial(local); err == nil {
			err = tun.Reverse(1, "slow", 80)
		}
		done <- err
	}()
	p.next()
	p.send(tunnelMessage{Type: HANDSHAKE, Ack: true})
	p.send(tunnelMessage{Type: DATA, TID: p.next().TID, Ack: true})
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	return tun, p
}

func newPipe(t *testing.T, dial func(addr string) (net.Conn, error)) (*peer, net.Conn) {
	t.Helper()

	old := netDial
	netDial = func(_, addr string) (net.Conn, error) { return dial(addr) }
	local, remote := net.Pipe()
	remote.SetDeadline(time.Now().Add(10 * time.Second))
	t.Cleanup(func() {
		remote.Close()
		netDial = old
	})

	return &peer{t, gob.NewEncoder(remote), gob.NewDecoder(remote)}, local
}

func (p *peer) send(m tunnelMessage) {
	p.Helper()

	if err := p.enc.Encode(m); err != nil {
		p.Fatalf("message %+v: %v", m, err)
	}
}

func (p *peer) next() (m tunnelMessage) {
	p.Helper()

	if err := p.dec.Decode(&m); err != nil {
		p.Fatal(err)
	}
	return m
}

// Bug: the tunnel read nothing while it connected. An address that does not
// answer then stopped all tunnels, and miniccc, for about two minutes.
func TestTunnelReadsWhileItConnects(t *testing.T) {
	release := make(chan struct{})
	p := newPeer(t, func(addr string) (net.Conn, error) {
		if addr == "slow:80" {
			<-release
		}
		return nil, errors.New("no route to " + addr)
	})

	p.send(tunnelMessage{Type: CONNECT, TID: 1, Host: "slow", Port: 80})
	p.send(tunnelMessage{Type: DATA, TID: 1, Data: []byte("x")})
	p.send(tunnelMessage{Type: CONNECT, TID: 2, Host: "other", Port: 80})
	if m := p.next(); m.Type != CLOSED || m.TID != 2 || m.Error != "no route to other:80" {
		t.Errorf("answer during the connect = %+v, want CLOSED for TID 2", m)
	}

	close(release)
	if m := p.next(); m.Type != CLOSED || m.TID != 1 || m.Error != "no route to slow:80" {
		t.Errorf("answer after the connect = %+v, want CLOSED for TID 1", m)
	}

	// the TID is free again
	p.send(tunnelMessage{Type: CONNECT, TID: 1, Host: "other", Port: 80})
	if m := p.next(); m.Type != CLOSED || m.TID != 1 || m.Error != "no route to other:80" {
		t.Errorf("answer to a second connect = %+v, want no route", m)
	}
}

// Bug: a connection that took no data stopped all tunnels, and miniccc, for good.
func TestTunnelClosesStalledConnection(t *testing.T) {
	old := stallLimit
	stallLimit = 50 * time.Millisecond

	release := make(chan struct{})
	dests := map[string]chan net.Conn{"open:80": make(chan net.Conn, 1), "slow:80": make(chan net.Conn, 1)}
	p := newPeer(t, func(addr string) (net.Conn, error) {
		if addr == "other:80" {
			return nil, errors.New("no route")
		} else if addr == "slow:80" {
			<-release
		}
		conn, dest := net.Pipe() // nobody reads dest
		dests[addr] <- dest
		return conn, nil
	})
	t.Cleanup(func() { stallLimit = old })

	for i, host := range []string{"open", "slow"} {
		p.send(tunnelMessage{Type: CONNECT, TID: i, Host: host, Port: 80})
		// one more than the queue and the write have
		for range 1024 + 2 {
			p.send(tunnelMessage{Type: DATA, TID: i, Data: []byte("x")})
		}
	}
	p.send(tunnelMessage{Type: CONNECT, TID: 2, Host: "other", Port: 80})

	wait := map[int]string{0: errStalled.Error(), 1: errStalled.Error(), 2: "no route"}
	for len(wait) > 0 {
		if m := p.next(); m.Type == CLOSED && wait[m.TID] == m.Error {
			delete(wait, m.TID)
		}
	}

	close(release)
	for addr, dest := range dests {
		conn := <-dest
		conn.SetDeadline(time.Now().Add(5 * time.Second))
		if n, err := conn.Read(make([]byte, 1)); err != io.EOF {
			t.Errorf("read of the connection to %v = %d, %v, want EOF", addr, n, err)
		}
	}
}

// eofConn is a connection whose far end sends no data, but still reads. Its EOF
// comes after the first write, because an EOF before any data closes the connection.
type eofConn struct {
	net.Conn
	once  sync.Once
	wrote chan struct{}
}

func newEOFConn(conn net.Conn) net.Conn {
	return &eofConn{Conn: conn, wrote: make(chan struct{})}
}

func (c *eofConn) Read([]byte) (int, error) {
	<-c.wrote
	return 0, io.EOF
}

func (c *eofConn) Write(b []byte) (int, error) {
	c.once.Do(func() { close(c.wrote) })
	return c.Conn.Write(b)
}

// The stall limit also applies to a connection whose destination sends no more data.
func TestTunnelStallAfterEOF(t *testing.T) {
	old := stallLimit
	stallLimit = 50 * time.Millisecond

	conn, dest := net.Pipe() // nobody reads dest
	_, p := newGuest(t, func(string) (net.Conn, error) { return newEOFConn(conn), nil })
	t.Cleanup(func() { stallLimit = old })

	p.send(tunnelMessage{Type: CONNECT, TID: 1, Host: "slow", Port: 80})
	p.send(tunnelMessage{Type: DATA, TID: 1, Data: []byte("x")})
	if m := p.next(); m.Type != CLOSED || m.Error != "" {
		t.Fatalf("answer = %+v, want CLOSED with no error", m)
	}

	// one more than the queue has, while the write of the first one waits
	for range 1024 + 1 {
		p.send(tunnelMessage{Type: DATA, TID: 1, Data: []byte("x")})
	}
	if m := p.next(); m.TID != 1 || m.Error != errStalled.Error() {
		t.Errorf("answer to more data = %+v, want %v for 1", m, errStalled)
	}
	p.next() // the error of the write

	dest.SetDeadline(time.Now().Add(5 * time.Second))
	if n, err := dest.Read(make([]byte, 1)); err != io.EOF {
		t.Errorf("read of the connection = %d, %v, want EOF", n, err)
	}
}

// closeConn sends on closed when the tunnel closes the connection.
type closeConn struct {
	net.Conn
	closed chan struct{}
}

func (c closeConn) Close() error {
	select {
	case c.closed <- struct{}{}:
	default:
	}
	return c.Conn.Close()
}

// Bug: a writer that waited for its destination when the tunnel ended stayed for
// ever, with its connection.
func TestTunnelEndStopsWaitingWriters(t *testing.T) {
	old := stallLimit
	stallLimit = 50 * time.Millisecond

	dests := make(chan net.Conn, 2)
	closed := map[string]chan struct{}{"slow:80": make(chan struct{}, 1), "ended:80": make(chan struct{}, 1)}
	tun, p := newGuest(t, func(addr string) (net.Conn, error) {
		conn, dest := net.Pipe()
		dests <- dest
		if addr == "ended:80" {
			return closeConn{newEOFConn(conn), closed[addr]}, nil
		}
		return closeConn{conn, closed[addr]}, nil
	})
	t.Cleanup(func() { stallLimit = old })
	tun.reverseLock.Lock()
	tun.requested["ended:80"] = true
	tun.reverseLock.Unlock()

	var conns []net.Conn
	for ID, host := range []string{"slow", "ended"} {
		p.send(tunnelMessage{Type: CONNECT, TID: ID, Host: host, Port: 80})
		p.send(tunnelMessage{Type: DATA, TID: ID, Data: []byte("xy")})
		dest := <-dests
		if _, err := dest.Read(make([]byte, 1)); err != nil { // the write goes on
			t.Fatal(err)
		}
		conns = append(conns, dest)
	}
	if m := p.next(); m.Type != CLOSED || m.TID != 1 {
		t.Fatalf("answer = %+v, want CLOSED for 1", m)
	}

	tun.transport.Close()
	for addr, c := range closed {
		polltest.Within(t, "the end of the connection to "+addr, func() { <-c })
	}
	for ID, dest := range conns {
		if n, err := dest.Read(make([]byte, 1)); err != io.EOF {
			t.Errorf("read of connection %v = %d, %v, want EOF", ID, n, err)
		}
	}
}

// The end of the tunnel does not drop the data that a connection still takes, also
// when the connection needs longer than stallLimit for all of it.
func TestTunnelEndKeepsQueuedData(t *testing.T) {
	old := stallLimit
	stallLimit = time.Second

	conn, dest := net.Pipe()
	tun, p := newGuest(t, func(string) (net.Conn, error) { return conn, nil })
	t.Cleanup(func() { stallLimit = old })

	const want = "abcdefghijkl"
	p.send(tunnelMessage{Type: CONNECT, TID: 1, Host: "slow", Port: 80})
	for _, c := range want {
		p.send(tunnelMessage{Type: DATA, TID: 1, Data: []byte(string(c))})
	}
	// the answer shows that all data is in the queue
	p.send(tunnelMessage{Type: CONNECT, TID: 2, Host: "other", Port: 80})
	p.next()

	dest.SetDeadline(time.Now().Add(10 * time.Second))
	var got []byte
	for {
		c := make([]byte, 1)
		if _, err := dest.Read(c); err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		got = append(got, c...)

		if len(got) == 1 { // the writer runs
			tun.transport.Close()
			polltest.Until(t, "the tunnel ends", func() bool { return !tun.chans.has(1) })
		}
		time.Sleep(100 * time.Millisecond) // a slow reader
	}
	if string(got) != want {
		t.Errorf("data after the end of the tunnel = %q, want %q", got, want)
	}
}
