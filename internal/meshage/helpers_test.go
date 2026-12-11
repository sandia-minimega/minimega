// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package meshage

import (
	"bytes"
	"encoding/gob"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"go.uber.org/goleak"
)

// waitGoroutines waits until no goroutine is left but those of leakOptions.
func waitGoroutines(tb testing.TB) {
	tb.Helper()

	var err error
	defer func() {
		if err != nil {
			tb.Logf("goroutines left: %v", err)
		}
	}()

	polltest.UntilWithin(tb, "the goroutines of the test to end", 15*time.Second, func() bool {
		err = goleak.Find(leakOptions()...)

		return err == nil
	})
}

// quiet makes the test wait, after all its other cleanups, until the
// goroutines that it started end. Call it first.
func quiet(t *testing.T) {
	t.Helper()

	t.Cleanup(func() { waitGoroutines(t) })
}

// nextInstance gives each node a new instance, so that MSA sequence numbers
// do not collide across tests and -count runs.
var nextInstance atomic.Uint64

// testNode returns a node with no goroutine and no listener.
func testNode(t testing.TB, name string) *Node {
	t.Helper()

	n := &Node{
		name:             name,
		namespace:        "test",
		version:          "test",
		network:          mesh{},
		effectiveNetwork: mesh{},
		routes:           map[string]string{},
		clients:          map[string]*client{},
		sequences:        map[uint64]uint64{},
		receive:          make(chan *Message, RECEIVE_BUFFER),
		messagePump:      make(chan *Message, RECEIVE_BUFFER),
		broadcastIP:      net.IPv4(127, 0, 0, 1),
		timeout:          2 * time.Second,
		msaTimeout:       5 * time.Second,
		instance:         nextInstance.Add(1),
		rand:             rand.New(rand.NewSource(1)),
	}

	t.Cleanup(func() {
		n.clientLock.Lock()
		for _, c := range n.clients {
			c.conn.Close()
		}
		n.clientLock.Unlock()

		polltest.Until(t, "the clients of "+name+" to end", func() bool {
			return n.numClients() == 0
		})
	})

	return n
}

// scriptConn is a net.Conn that reads from r and records what is written.
type scriptConn struct {
	r          io.Reader // nil reads io.EOF
	failWrites bool      // with failWrites, the writes after okWrites fail
	okWrites   int

	mu     sync.Mutex
	buf    bytes.Buffer
	writes int
	closed bool
}

func (c *scriptConn) Read(p []byte) (int, error) {
	if c.r == nil {
		return 0, io.EOF
	}

	return c.r.Read(p)
}

func (c *scriptConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.closed {
		return 0, net.ErrClosed
	}
	if c.failWrites && c.writes >= c.okWrites {
		return 0, errors.New("scripted write failure")
	}
	c.writes++

	return c.buf.Write(p)
}

func (c *scriptConn) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.closed = true

	return nil
}

func (c *scriptConn) LocalAddr() net.Addr  { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1} }
func (c *scriptConn) RemoteAddr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1} }

func (c *scriptConn) SetDeadline(time.Time) error      { return nil }
func (c *scriptConn) SetReadDeadline(time.Time) error  { return nil }
func (c *scriptConn) SetWriteDeadline(time.Time) error { return nil }

// written returns a copy of the bytes written so far.
func (c *scriptConn) written() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()

	return bytes.Clone(c.buf.Bytes())
}

func (c *scriptConn) isClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.closed
}

// addClient puts a client on conn in n.clients. It starts no handler.
func addClient(n *Node, name string, conn net.Conn) *client {
	c := &client{
		name: name,
		conn: conn,
		enc:  gob.NewEncoder(conn),
		dec:  gob.NewDecoder(conn),
		ack:  make(chan uint64, RECEIVE_BUFFER),
	}

	n.clientLock.Lock()
	n.clients[name] = c
	n.clientLock.Unlock()

	return c
}

func removeClient(n *Node, name string) {
	n.clientLock.Lock()
	delete(n.clients, name)
	n.clientLock.Unlock()
}

// fakeClients adds k clients fake-0... on scriptConns, with no handler, and
// removes them when the test ends.
func fakeClients(t *testing.T, n *Node, k int) {
	t.Helper()

	for i := 0; i < k; i++ {
		addClient(n, fmt.Sprintf("fake-%d", i), &scriptConn{})
	}

	t.Cleanup(func() {
		for i := 0; i < k; i++ {
			removeClient(n, fmt.Sprintf("fake-%d", i))
		}
	})
}

// serve runs the handler of client name and closes the returned channel when
// the handler returns.
func serve(n *Node, name string) <-chan struct{} {
	done := make(chan struct{})

	go func() {
		defer close(done)

		n.clientHandler(name)
	}()

	return done
}

// pump dispatches the messages of n.messagePump, as messageHandler does,
// until the test ends. Set n.Snoop before pump.
func pump(t *testing.T, n *Node) {
	t.Helper()

	stop := make(chan struct{})
	done := make(chan struct{})

	go func() {
		defer close(done)

		for {
			select {
			case m := <-n.messagePump:
				n.dispatch(m)
			case <-stop:
				return
			}
		}
	}()

	t.Cleanup(func() {
		close(stop)
		<-done
	})
}

// connect makes a dial to b and checks that each node lists the other.
func connect(t *testing.T, a, b *Node) {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	a.port = ln.Addr().(*net.TCPAddr).Port

	accepted := make(chan struct{})
	go func() {
		defer close(accepted)

		conn, err := ln.Accept()
		if err != nil {
			t.Errorf("accept: %v", err)
			return
		}
		b.newConnection(conn)
	}()

	if err := a.dial("127.0.0.1", false); err != nil {
		t.Fatalf("dial %v to %v: %v", a.name, b.name, err)
	}
	<-accepted

	if !a.hasClient(b.name) || !b.hasClient(a.name) {
		t.Fatalf("%v and %v do not list each other", a.name, b.name)
	}
}

// resetMSA lets the next MSA of n through the rate limit.
func resetMSA(n *Node) {
	n.msaLock.Lock()
	n.lastMSA = time.Time{}
	n.msaLock.Unlock()
}

func forceMSA(n *Node) {
	resetMSA(n)
	n.MSA()
}

func clientNames(n *Node) []string {
	n.clientLock.Lock()
	defer n.clientLock.Unlock()

	var names []string
	for k := range n.clients {
		names = append(names, k)
	}
	sort.Strings(names)

	return names
}

// settleMesh floods a new MSA from each node and waits until each node knows
// the client list of each node, and then until each node can route to each
// other node.
func settleMesh(t *testing.T, nodes ...*Node) {
	t.Helper()

	for _, n := range nodes {
		forceMSA(n)
	}

	want := map[string][]string{}
	for _, n := range nodes {
		want[n.name] = clientNames(n)
	}

	for _, n := range nodes {
		var seen string
		learned := func() bool {
			n.meshLock.Lock()
			defer n.meshLock.Unlock()

			seen = fmt.Sprint(n.network)
			for x, w := range want {
				if !slices.Equal(n.network[x], w) {
					return false
				}
			}

			return true
		}
		func() {
			defer func() {
				if t.Failed() {
					t.Logf("%v knows %v, want %v", n.name, seen, want)
				}
			}()

			polltest.Until(t, n.name+" to learn the client lists", learned)
		}()
	}

	for _, n := range nodes {
		var others []string
		for _, o := range nodes {
			if o != n {
				others = append(others, o.name)
			}
		}
		sort.Strings(others)

		polltest.Until(t, n.name+" to route to each node", func() bool {
			got := n.BroadcastRecipients()
			sort.Strings(got)

			return slices.Equal(got, others)
		})
	}
}

// gobStream encodes values with one encoder.
func gobStream(tb testing.TB, values ...any) []byte {
	tb.Helper()

	var b bytes.Buffer
	enc := gob.NewEncoder(&b)
	for _, v := range values {
		if err := enc.Encode(v); err != nil {
			tb.Fatalf("encode %v: %v", v, err)
		}
	}

	return b.Bytes()
}

// decodeMessages decodes Message values until io.EOF.
func decodeMessages(tb testing.TB, b []byte) []Message {
	tb.Helper()

	var ms []Message
	dec := gob.NewDecoder(bytes.NewReader(b))
	for {
		var m Message
		err := dec.Decode(&m)
		if err == io.EOF {
			return ms
		}
		if err != nil {
			tb.Fatalf("decode message %v: %v", len(ms), err)
		}
		ms = append(ms, m)
	}
}

// seedWhere returns the first seed in 1..10000 whose source makes pred true.
func seedWhere(tb testing.TB, pred func(*rand.Rand) bool) int64 {
	tb.Helper()

	for seed := int64(1); seed <= 10000; seed++ {
		if pred(rand.New(rand.NewSource(seed))) {
			return seed
		}
	}
	tb.Fatal("no seed in 1..10000 meets the condition")

	return 0
}

// recv receives one message from ch.
func recv(t *testing.T, ch <-chan *Message) *Message {
	t.Helper()

	var m *Message
	polltest.Within(t, "a message", func() {
		select {
		case m = <-ch:
		case <-time.After(6 * time.Second):
		}
	})

	return m
}
