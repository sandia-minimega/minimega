// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package meshage

import (
	"fmt"
	"net"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/sandia-minimega/minimega/v2/internal/polltest"
)

// realMesh holds the one node of the test binary that NewNode starts. Its
// goroutines have no stop, so the tests share it.
var realMesh struct {
	once sync.Once
	node *Node
	recv chan *Message
	port int
}

// freePort returns a port that is free for TCP on all addresses and for UDP
// on 0.0.0.0, as NewNode binds them.
func freePort() (int, error) {
	var err error
	for range 20 {
		var ln net.Listener
		ln, err = net.Listen("tcp", ":0")
		if err != nil {
			continue
		}
		port := ln.Addr().(*net.TCPAddr).Port

		var udp *net.UDPConn
		udp, err = net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(0, 0, 0, 0), Port: port})
		ln.Close()
		if err != nil {
			continue
		}
		udp.Close()

		return port, nil
	}

	return 0, err
}

// realNode returns the node that NewNode started, its receive channel, and
// its port. Do not write a field of the node: its goroutines run.
func realNode(t *testing.T) (*Node, chan *Message, int) {
	t.Helper()

	realMesh.once.Do(func() {
		port, err := freePort()
		if err != nil {
			t.Errorf("find a free port: %v", err)
			return
		}

		realMesh.node, realMesh.recv = NewNode("real-node", "realns", 0, net.IPv4(127, 0, 0, 1), port, "test")
		realMesh.port = port
	})
	if realMesh.node == nil {
		t.Fatal("the real node did not start")
	}

	return realMesh.node, realMesh.recv, realMesh.port
}

func TestRealNode(t *testing.T) {
	quiet(t)

	rn, rrecv, port := realNode(t)
	resetMSA(rn)

	p := testNode(t, fmt.Sprintf("p-%d", nextInstance.Add(1)))
	pump(t, p)
	p.port = port

	// The listener of the real node may still be starting.
	polltest.Until(t, "p to dial the real node", func() bool { return p.Dial("127.0.0.1") == nil })

	// A periodic MSA of the real node can rate-limit the MSA of its new
	// handler; the next periodic MSA comes within 10 s.
	polltest.UntilWithin(t, "p to route to the real node", 15*time.Second, func() bool {
		return slices.Contains(p.BroadcastRecipients(), "real-node")
	})
	polltest.UntilWithin(t, "the real node to route to p", 15*time.Second, func() bool {
		return slices.Contains(rn.BroadcastRecipients(), p.name)
	})

	got, err := p.Set([]string{"real-node"}, "ping")
	if err != nil || !cmp.Equal([]string{"real-node"}, got) {
		t.Fatalf("p.Set() = %v, %v; want [real-node], nil", got, err)
	}
	if m := recv(t, rrecv); m == nil || m.Source != p.name || m.Body != "ping" {
		t.Errorf("the real node got %v, want ping from %v", m, p.name)
	}

	got, err = rn.Set([]string{p.name}, "pong")
	if err != nil || !cmp.Equal([]string{p.name}, got) {
		t.Fatalf("rn.Set() = %v, %v; want [%v], nil", got, err, p.name)
	}
	if m := recv(t, p.receive); m == nil || m.Source != "real-node" || m.Body != "pong" {
		t.Errorf("p got %v, want pong from real-node", m)
	}

	ns := fmt.Sprintf("other-%d", nextInstance.Add(1))
	udp, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port})
	if err != nil {
		t.Fatal(err)
	}
	defer udp.Close()
	var sent time.Time
	polltest.Until(t, "the real node to drop a solicitation from another namespace", func() bool {
		if time.Since(sent) >= 100*time.Millisecond {
			udp.Write([]byte("meshage:" + ns + ":x"))
			sent = time.Now()
		}

		return logged("got solicitation from namespace " + ns + ", dropping")
	})

	if err := p.Hangup("real-node"); err != nil {
		t.Fatalf("Hangup() error = %v", err)
	}
	polltest.Until(t, "the nodes to drop each other", func() bool {
		return !p.hasClient("real-node") && !rn.hasClient(p.name)
	})
}
