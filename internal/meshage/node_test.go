// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package meshage

import (
	"encoding/gob"
	"errors"
	"fmt"
	"io"
	"net"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
)

// TestBroadcastRecipientsSeesNewPeer checks that BroadcastRecipients includes a
// peer as soon as its MSA arrives, before the periodic refresh that Mesh waits
// for; iomeshage relies on this to decide whether it is alone in the mesh.
func TestBroadcastRecipientsSeesNewPeer(t *testing.T) {
	n := newNode("a", t.Name(), 0, DEFAULT_MSA_TIMEOUT, net.IPv4(127, 0, 0, 1), 0, "test")

	// a is connected to b, and b's MSA says it is connected to a
	n.network["a"] = []string{"b"}
	n.handleMSA(&Message{Source: "b", Body: []string{"a"}})

	if got := n.Mesh(); len(got) != 1 {
		t.Fatalf("Mesh() = %v before the periodic refresh, want only a", got)
	}

	got := n.BroadcastRecipients()
	if len(got) != 1 || got[0] != "b" {
		t.Fatalf("BroadcastRecipients() = %v, want [b]", got)
	}
}

// testPeer is the side of a handshake that dials the node.
type testPeer struct {
	conn net.Conn
	enc  *gob.Encoder
	dec  *gob.Decoder
}

// openHandshake connects a peer to n over a pipe and returns the peer and the
// hello of n. The handshake stays open until the peer answers.
func openHandshake(t *testing.T, n *Node) (*testPeer, hello) {
	t.Helper()

	local, remote := net.Pipe()
	t.Cleanup(func() { remote.Close() })
	go n.newConnection(local)

	p := &testPeer{conn: remote, enc: gob.NewEncoder(remote), dec: gob.NewDecoder(remote)}

	remote.SetDeadline(time.Now().Add(10 * time.Second))
	h, err := readHello(p.dec)
	if err != nil {
		t.Fatal(err)
	}

	return p, h
}

// answer sends the hello of a control link and returns the reject of the
// node, which is empty when the node accepts the link.
func (p *testPeer) answer(name string, solicited bool) (string, error) {
	h := hello{Protocol: PROTOCOL, Name: name, Version: "test", Class: Control, Session: 1, Instance: 1, Solicited: solicited}
	if err := p.enc.Encode(h); err != nil {
		return "", err
	}

	var a accept
	if err := p.dec.Decode(&a); err != nil {
		return "", err
	}

	// read the MSAs of the node until the test closes the connection
	p.conn.SetDeadline(time.Time{})
	go io.Copy(io.Discard, p.conn)

	return a.Reject, nil
}

// TestSolicitedOpenHandshake checks that an open handshake does not take a
// client slot, because it can be for the bulk or log link of a peer. A node
// below its degree must accept a peer that answers its solicitation.
func TestSolicitedOpenHandshake(t *testing.T) {
	n := newTestNode(t, "h")
	n.degree = 2
	// a node with a degree solicits when a peer disconnects
	defer func() { n.degree = 0 }()

	a, _ := openHandshake(t, n)
	if reject, err := a.answer("a", true); err != nil || reject != "" {
		t.Fatalf("first peer: reject %q, %v, want an accept", reject, err)
	}

	openHandshake(t, n)

	b, h := openHandshake(t, n)
	if !h.Solicited {
		t.Fatal("a node with 1 peer and degree 2 does not solicit while a handshake is open")
	}
	if reject, err := b.answer("b", true); err != nil || reject != "" {
		t.Errorf("second peer: reject %q, %v, want an accept", reject, err)
	}
}

// TestDegreeParallelHandshakes opens more handshakes than a node has free
// client slots. Only one of the peers that answer the solicitation can
// connect. A peer that dials the node directly can always connect.
func TestDegreeParallelHandshakes(t *testing.T) {
	const peers = 4

	n := newTestNode(t, "h")
	n.degree = 1
	defer func() { n.degree = 0 }()

	var open []*testPeer
	for i := 0; i < peers; i++ {
		p, h := openHandshake(t, n)
		if !h.Solicited {
			t.Errorf("handshake %d: a node with no peers does not solicit", i)
		}
		open = append(open, p)
	}

	type result struct {
		reject string
		err    error
	}
	results := make(chan result, peers)
	for i, p := range open {
		go func() {
			reject, err := p.answer(fmt.Sprintf("peer%d", i), true)
			results <- result{reject, err}
		}()
	}

	accepted := 0
	for range open {
		r := <-results
		if r.err != nil {
			t.Fatal(r.err)
		}
		if r.reject == "" {
			accepted++
		}
	}
	if got := n.numClients(); accepted != 1 || got != 1 {
		t.Errorf("accepted %d peers and has %d clients, want 1 with degree 1", accepted, got)
	}

	p, h := openHandshake(t, n)
	if h.Solicited {
		t.Error("a node with its degree of peers solicits")
	}
	if reject, err := p.answer("direct", false); err != nil || reject != "" {
		t.Errorf("direct dial: reject %q, %v, want an accept", reject, err)
	}
}

// TestDialMarksSolicited checks that the hello of a dial says if the dial
// answers a solicitation. The peer uses it to keep its degree.
func TestDialMarksSolicited(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })

	hellos := make(chan hello, 2)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}

			enc := gob.NewEncoder(conn)
			enc.Encode(hello{Protocol: PROTOCOL, Name: "peer", Version: "test", Solicited: true})
			h, _ := readHello(gob.NewDecoder(conn))
			hellos <- h
			enc.Encode(accept{Reject: "test"})
			conn.Close()
		}
	}()

	n := newTestNode(t, "a")
	n.resolve = func(string) string { return ln.Addr().String() }

	for _, solicited := range []bool{true, false} {
		if err := n.dial("peer", solicited); !errors.Is(err, errRejected) {
			t.Fatalf("dial = %v, want a reject", err)
		}
		if h := <-hellos; h.Solicited != solicited {
			t.Errorf("hello of a dial has Solicited %v, want %v", h.Solicited, solicited)
		}
	}
}

// TestListenerSilentConnection connects a peer while another connection sends
// nothing. The peer must not wait for the handshake timeout of the silent
// connection.
func TestListenerSilentConnection(t *testing.T) {
	nodes := testNodes(t, "a", "b")
	a, b := nodes["a"], nodes["b"]

	var silent net.Conn
	polltest.Until(t, "b listens", func() bool {
		var err error
		silent, err = net.Dial("tcp", a.resolve("b"))
		return err == nil
	})
	t.Cleanup(func() { silent.Close() })

	silent.SetReadDeadline(time.Now().Add(b.timeout / 2))
	if _, err := readHello(gob.NewDecoder(silent)); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() { done <- a.Dial("b") }()

	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(b.timeout / 2):
		t.Fatal("the peer waits for the silent connection")
	}
}
