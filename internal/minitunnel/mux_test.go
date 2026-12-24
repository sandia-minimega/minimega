package minitunnel

import (
	"encoding/gob"
	"errors"
	"io"
	"net"
	"strings"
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

// The time of a stall starts when the connection stops, so several connections
// that stall together end together. The time that a connection is idle does not
// count.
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

// The data that waits for a connection has a limit in bytes too.
func TestMuxSendQueueBytes(t *testing.T) {
	c := makeChans()
	in := c.add(1)
	send := func(size int) <-chan error {
		sent := make(chan error, 1)
		go func() {
			// each text of the message counts
			_, err := c.send(1, &tunnelMessage{Data: make([]byte, size/2), Error: strings.Repeat("e", size-size/2-size/4), Host: strings.Repeat("h", size/4)})
			sent <- err
		}()
		return sent
	}
	waits := func(sent <-chan error) {
		t.Helper()
		select {
		case err := <-sent:
			t.Fatalf("send with no room = %v, want a wait", err)
		case <-time.After(50 * time.Millisecond):
		}
	}

	if err := <-send(maxQueue); err != nil {
		t.Fatal(err)
	}
	sent := send(1)
	waits(sent)
	c.chans[1].took(<-in)
	if err := <-sent; err != nil {
		t.Fatal(err)
	}
	if err := <-send(maxQueue - 1); err != nil {
		t.Fatal(err)
	}
	sent = send(1)
	waits(sent)
	c.remove(1, in)
	<-sent

	// the connection of a message that never fits ends
	c.add(1)
	if err := <-send(maxQueue + 1); err != errTooLarge || c.has(1) {
		t.Errorf("send of a large message = %v, want %v", err, errTooLarge)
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

// The peer of minimega is a guest. Its connections must not use memory without a
// limit, also when they wait for an answer.
func TestTunnelLimitsRemotes(t *testing.T) {
	release, open := make(chan struct{}), make(chan net.Conn, 1)
	first, dest := net.Pipe()
	open <- first
	tun, p := newGuest(t, func(string) (net.Conn, error) {
		select {
		case conn := <-open:
			return conn, nil
		case <-release:
			return nil, errors.New("no route")
		}
	})

	connect := func(ID int) { p.send(tunnelMessage{Type: CONNECT, TID: -ID, Host: "slow", Port: 80}) }
	wantAnswer := func(ID int, want error) {
		t.Helper()
		if m := p.next(); m.Type != CLOSED || m.TID != -ID || m.Error != want.Error() {
			t.Fatalf("answer = %+v, want %v for %v", m, want, -ID)
		}
	}

	connect(1)
	p.send(tunnelMessage{Type: DATA, TID: -1, Data: []byte("x")})
	if _, err := dest.Read(make([]byte, 1)); err != nil { // it is open
		t.Fatal(err)
	}
	for ID := 2; ID <= maxRemotes+1; ID++ {
		connect(ID)
	}
	wantAnswer(maxRemotes+1, errRemotes)

	// a large message ends its connection, which counts until the dial ends
	p.send(tunnelMessage{Type: DATA, TID: -2, Data: make([]byte, maxQueue+1)})
	wantAnswer(2, errTooLarge)
	connect(2)
	wantAnswer(2, errRemotes)

	close(release)
	for range maxRemotes - 2 {
		if m := p.next(); m.Error != "no route" {
			t.Fatalf("answer after the connects = %+v, want no route", m)
		}
	}
	dest.Close()
	p.next()
	polltest.Until(t, "no connection counts", func() bool { return tun.remotes.Load() == 0 })
}

// The peer of a guest is minimega, so the guest has no limit.
func TestTunnelGuestHasNoLimit(t *testing.T) {
	release := make(chan struct{})
	p := newPeer(t, func(string) (net.Conn, error) {
		<-release
		return nil, errors.New("no route")
	})

	for ID := range maxRemotes + 2 {
		p.send(tunnelMessage{Type: CONNECT, TID: ID, Host: "slow", Port: 80})
	}
	close(release)
	for range maxRemotes + 2 {
		if m := p.next(); m.Error != "no route" {
			t.Fatalf("answer to a connect = %+v, want no route", m)
		}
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
