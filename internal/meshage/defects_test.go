// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package meshage

import (
	"encoding/gob"
	"math/rand"
	"net"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/sandia-minimega/minimega/v2/internal/polltest"
)

// Bug F1: a MSA whose body is not a client list panics in handleMSA.
func TestDispatchDropsMSAWithoutClientList(t *testing.T) {
	quiet(t)

	tests := []struct {
		name string
		body any
		ok   bool
	}{
		{name: "nil", body: nil},
		{name: "string", body: "x"},
		{name: "mesh", body: mesh{"x": {"y"}}},
		{name: "ints", body: []int{1}},
		{name: "client list", body: []string{"y"}, ok: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			n := testNode(t, "a")

			n.dispatch(&Message{Command: MSA, Source: "x", Instance: 77, ID: 1, Body: tt.body, CurrentRoute: []string{"x"}})
			waitGoroutines(t)

			n.sequenceLock.Lock()
			seq := n.sequences[77]
			n.sequenceLock.Unlock()

			n.meshLock.Lock()
			got, stored := n.network["x"]
			n.meshLock.Unlock()

			if !tt.ok {
				if seq != 0 || stored {
					t.Errorf("bad MSA kept: sequence %v, network[x] = %v", seq, got)
				}

				return
			}

			if seq != 1 {
				t.Errorf("sequence = %v, want 1", seq)
			}
			if diff := cmp.Diff([]string{"y"}, got); diff != "" {
				t.Errorf("network[x] (-want +got):\n%s", diff)
			}
		})
	}
}

// Bug F2: handleSolicitation and checkDegree draw from n.rand with no lock.
func TestSolicitationAndCheckDegreeDrawTogether(t *testing.T) {
	quiet(t)

	ln, udp := tcpAndUDP(t)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			conn.Close()
		}
	}()

	n := testNode(t, "a")
	n.degree = 18
	n.port = ln.Addr().(*net.TCPAddr).Port
	n.rand = rand.New(rand.NewSource(seedWhere(t, func(r *rand.Rand) bool {
		return r.Intn(2) == 1 && r.Intn(2) == 1
	})))
	fakeClients(t, n, 17)

	done := make(chan struct{})
	go func() {
		defer close(done)

		n.checkDegree()
	}()

	// After the datagram, checkDegree has passed its last log call and draws
	// with no sync; its first wait is 1 s whichever goroutine draws first.
	udp.SetReadDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, 1024)
	if _, _, err := udp.ReadFromUDP(buf); err != nil {
		t.Fatalf("read solicitation: %v", err)
	}

	if n.handleSolicitation([]byte("meshage:test:127.0.0.1")) {
		t.Error("handleSolicitation dialed, want the draw to skip")
	}

	addClient(n, "last", &scriptConn{})
	defer removeClient(n, "last")

	polltest.Within(t, "checkDegree to return", func() { <-done })
}

// tcpAndUDP returns a TCP listener and a UDP socket on one port of 127.0.0.1.
// The test closes both when it ends.
func tcpAndUDP(t *testing.T) (*net.TCPListener, *net.UDPConn) {
	t.Helper()

	for range 20 {
		ln, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}

		udp, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: ln.Addr().(*net.TCPAddr).Port})
		if err != nil {
			ln.Close()
			continue
		}

		t.Cleanup(func() {
			ln.Close()
			udp.Close()
		})

		return ln, udp
	}
	t.Fatal("no port is free for both TCP and UDP")

	return nil, nil
}

// Bug F3: SetDegree writes n.degree with no lock while other goroutines read it.
func TestSetDegreeRaces(t *testing.T) {
	quiet(t)

	t.Run("GetDegree", func(t *testing.T) {
		n := testNode(t, "a")

		// No sync orders the read with the write, so the race detector stays
		// quiet only when both take clientLock.
		done := make(chan struct{})
		go func() {
			n.SetDegree(0)
			close(done)
		}()
		n.GetDegree()
		<-done
	})

	t.Run("newConnection", func(t *testing.T) {
		n := testNode(t, "a")
		p1, p2 := net.Pipe()

		done := make(chan struct{})
		go func() {
			n.newConnection(p1)
			close(done)
		}()

		// Write after the read, which clientLock then orders only when the read
		// holds it. A stack trace orders the two with no sync the race detector sees.
		polltest.Until(t, "newConnection to send its name", func() bool {
			return goroutineIn("(*Node).newConnection", "net.(*pipe).write")
		})
		n.SetDegree(0)
		p2.Close()
		polltest.Within(t, "newConnection to return", func() { <-done })
	})
}

// goroutineIn reports whether the stack of a goroutine has each of frames.
func goroutineIn(frames ...string) bool {
	buf := make([]byte, 1<<20)
	buf = buf[:runtime.Stack(buf, true)]

	for _, g := range strings.Split(string(buf), "\n\n") {
		found := true
		for _, f := range frames {
			if !strings.Contains(g, f) {
				found = false
				break
			}
		}
		if found {
			return true
		}
	}

	return false
}

// Bug F4: clientHandler reads n.msaTimeout without a lock.
func TestSetMSATimeoutWhileClientHandlerRuns(t *testing.T) {
	quiet(t)

	n := testNode(t, "a")
	p1, q1 := net.Pipe()
	defer q1.Close()
	addClient(n, "b", p1)
	done := serve(n, "b")

	// No sync orders the handler's reads of msaTimeout with the writes below,
	// so the race detector stays quiet only when both take msaTimeoutLock.
	enc, dec := gob.NewEncoder(q1), gob.NewDecoder(q1)
	var msa Message
	if err := dec.Decode(&msa); err != nil {
		t.Fatalf("decode the start MSA: %v", err)
	}
	if msa.Command != MSA || !cmp.Equal(msa.Body, []string{"b"}) {
		t.Errorf("start message = %v with body %v, want a MSA with body [b]", &msa, msa.Body)
	}

	n.SetMSATimeout(1)

	if err := enc.Encode(Message{Command: ACK, ID: msa.ID}); err != nil {
		t.Fatalf("encode the ACK: %v", err)
	}

	// The handler reads msaTimeout again for the write deadline of its ACK.
	if err := enc.Encode(Message{Command: MESSAGE, Source: "b", ID: 7}); err != nil {
		t.Fatalf("encode the message: %v", err)
	}
	n.SetMSATimeout(2)
	var ack Message
	if err := dec.Decode(&ack); err != nil {
		t.Fatalf("decode the ACK of the message: %v", err)
	}
	if ack.Command != ACK || ack.ID != 7 {
		t.Errorf("reply = %v, want an ACK of ID 7", &ack)
	}
	q1.Close()
	polltest.Within(t, "the handler to return", func() { <-done })
}

// Bug F5: Dot reads the effective network without meshLock.
func TestDotWhileNetworkUpdates(t *testing.T) {
	quiet(t)

	n := testNode(t, "a")
	n.network = mesh{"a": {"b"}, "b": {"a"}}
	n.updateNetwork = true

	// No sync orders Dot with the write, so the race detector stays quiet only
	// when both take meshLock.
	done := make(chan struct{})
	go func() {
		n.checkUpdateNetwork()
		close(done)
	}()
	n.Dot()
	<-done
}

// Bug F6: the handler of an old connection deletes the newer client of the same name.
func TestOldHandlerKeepsNewerClient(t *testing.T) {
	quiet(t)

	n := testNode(t, "a")
	p1, q1 := net.Pipe()
	defer q1.Close()
	addClient(n, "b", p1)
	done := serve(n, "b")

	enc, dec := gob.NewEncoder(q1), gob.NewDecoder(q1)
	var msa Message
	if err := dec.Decode(&msa); err != nil {
		t.Fatalf("decode the start MSA: %v", err)
	}
	if err := enc.Encode(Message{Command: ACK, ID: msa.ID}); err != nil {
		t.Fatalf("encode the ACK: %v", err)
	}

	c2 := addClient(n, "b", &scriptConn{})
	defer removeClient(n, "b")

	q1.Close()
	polltest.Within(t, "the old handler to return", func() { <-done })

	n.clientLock.Lock()
	got := n.clients["b"]
	n.clientLock.Unlock()
	if got != c2 {
		t.Errorf("clients[b] = %p, want the newer client %p", got, c2)
	}
}

// Bug F7: a full ACK buffer blocks clientHandler, so it stops reading the connection.
func TestHandlerSurvivesExtraACKs(t *testing.T) {
	quiet(t)

	n := testNode(t, "a")
	n.lastMSA = time.Now()
	p1, q1 := net.Pipe()
	defer q1.Close()
	addClient(n, "b", p1)
	done := serve(n, "b")

	var got Message
	polltest.Within(t, "the handler to ACK a message after 1025 stray ACKs", func() {
		enc, dec := gob.NewEncoder(q1), gob.NewDecoder(q1)
		for i := 0; i < RECEIVE_BUFFER+1; i++ {
			if err := enc.Encode(Message{Command: ACK, ID: 99}); err != nil {
				t.Errorf("encode ACK %v: %v", i, err)
				return
			}
		}
		if err := enc.Encode(Message{Command: MESSAGE, Source: "b", Recipients: []string{"a"}, ID: 0, Body: "after"}); err != nil {
			t.Errorf("encode the message: %v", err)
			return
		}
		if err := dec.Decode(&got); err != nil {
			t.Errorf("decode the ACK: %v", err)
		}
	})
	if got.Command != ACK || got.ID != 0 {
		t.Errorf("reply = %v, want an ACK with ID 0", &got)
	}

	q1.Close()
	polltest.Within(t, "the handler to return", func() { <-done })
}

// Bug F8: dispatch stores each MSA in its own goroutine, so an older client list can overwrite a newer one.
func TestDispatchStoresMSAsInOrder(t *testing.T) {
	quiet(t)

	n := testNode(t, "a")
	msa := func(id uint64, body ...string) *Message {
		return &Message{Command: MSA, Source: "x", Instance: 78, ID: id, Body: body, CurrentRoute: []string{"x"}}
	}

	n.dispatch(msa(1, "y"))
	n.dispatch(msa(2, "y", "z"))

	n.meshLock.Lock()
	got := n.network["x"]
	n.meshLock.Unlock()
	if diff := cmp.Diff([]string{"y", "z"}, got); diff != "" {
		t.Errorf("network[x] after the two MSAs (-want +got):\n%s", diff)
	}
}

// Bug: GetMSATimeout waited for an MSA that waits for meshLock, so no client
// handler sent an ACK in that time.
func TestGetMSATimeoutDuringMSA(t *testing.T) {
	quiet(t)

	n := testNode(t, "a")
	n.meshLock.Lock()

	done := make(chan struct{})
	go func() {
		defer close(done)
		n.MSA()
	}()
	defer func() {
		n.meshLock.Unlock()
		<-done
	}()

	polltest.Until(t, "the MSA to hold msaLock", func() bool {
		if n.msaLock.TryLock() {
			n.msaLock.Unlock()
			return false
		}
		return true
	})

	got := make(chan time.Duration, 1)
	go func() { got <- n.GetMSATimeout() }()

	select {
	case <-got:
	case <-time.After(5 * time.Second):
		t.Error("GetMSATimeout waits for the MSA")
	}
}
