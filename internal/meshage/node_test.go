// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package meshage

import (
	"encoding/gob"
	"fmt"
	"io"
	"math/rand"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/sandia-minimega/minimega/v2/internal/polltest"
)

func TestMesh(t *testing.T) {
	t.Run("no topology", func(t *testing.T) {
		n := testNode(t, "a")

		if diff := cmp.Diff(map[string][]string{"a": nil}, n.Mesh()); diff != "" {
			t.Errorf("Mesh() (-want +got):\n%s", diff)
		}
	})

	t.Run("copy", func(t *testing.T) {
		n := testNode(t, "a")
		n.effectiveNetwork = mesh{"a": {"b"}, "b": {"a"}}

		got := n.Mesh()
		if diff := cmp.Diff(map[string][]string{"a": {"b"}, "b": {"a"}}, got); diff != "" {
			t.Errorf("Mesh() (-want +got):\n%s", diff)
		}

		got["a"][0] = "z"
		if n.effectiveNetwork["a"][0] != "b" {
			t.Errorf("a change to the result changed the node: %v", n.effectiveNetwork)
		}
	})
}

// TestBroadcastRecipientsSeesNewPeer checks that BroadcastRecipients includes a
// peer as soon as its MSA arrives, before the periodic refresh that Mesh waits
// for; iomeshage relies on this to decide whether it is alone in the mesh.
func TestBroadcastRecipientsSeesNewPeer(t *testing.T) {
	n := newNode("a", t.Name(), 0, net.IPv4(127, 0, 0, 1), 0, "test")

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

func TestSequence(t *testing.T) {
	n := testNode(t, "a")

	for want := uint64(1); want <= 3; want++ {
		if got := n.sequence(); got != want {
			t.Errorf("sequence() = %v, want %v", got, want)
		}
	}
	if got := n.sequences[n.instance]; got != 3 {
		t.Errorf("sequences[instance] = %v, want 3", got)
	}
}

func TestHandleMSA(t *testing.T) {
	tests := []struct {
		name    string
		network mesh
		body    []string
		want    []string
		update  bool
	}{
		{name: "new source", network: mesh{}, body: []string{"y"}, want: []string{"y"}, update: true},
		{name: "same list", network: mesh{"x": {"y"}}, body: []string{"y"}, want: []string{"y"}},
		{name: "same length, other names", network: mesh{"x": {"y"}}, body: []string{"z"}, want: []string{"z"}, update: true},
		{name: "other length", network: mesh{"x": {"y"}}, body: []string{"y", "z"}, want: []string{"y", "z"}, update: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			n := testNode(t, "a")
			n.network = tt.network

			n.handleMSA(&Message{Command: MSA, Source: "x", Body: tt.body})

			if diff := cmp.Diff(tt.want, n.network["x"]); diff != "" {
				t.Errorf("network[x] (-want +got):\n%s", diff)
			}
			if n.updateNetwork != tt.update {
				t.Errorf("updateNetwork = %v, want %v", n.updateNetwork, tt.update)
			}
		})
	}
}

// selfClients returns network[name] of n and updateNetwork.
func selfClients(n *Node) ([]string, bool, bool) {
	n.meshLock.Lock()
	defer n.meshLock.Unlock()

	v, ok := n.network[n.name]

	return v, ok, n.updateNetwork
}

func TestMSA(t *testing.T) {
	quiet(t)

	n := testNode(t, "a")
	n.timeout = 50 * time.Millisecond

	// (1) No clients: no flood, and no client list.
	forceMSA(n)
	if got, _, _ := selfClients(n); len(got) != 0 {
		t.Errorf("network[a] = %v with no clients", got)
	}

	// (2) Rate-limited: the list does not change.
	n.lastMSA = time.Now()
	b := &scriptConn{}
	addClient(n, "b", b)
	defer removeClient(n, "b")
	n.MSA()
	if got, _, _ := selfClients(n); len(got) != 0 {
		t.Errorf("network[a] = %v after a rate-limited MSA", got)
	}

	// (3) The list changes and the MSA goes to b, which never ACKs.
	forceMSA(n)
	waitGoroutines(t)
	got, _, update := selfClients(n)
	if diff := cmp.Diff([]string{"b"}, got); diff != "" {
		t.Errorf("network[a] (-want +got):\n%s", diff)
	}
	if !update {
		t.Error("updateNetwork is false after the client list changed")
	}
	if !b.isClosed() {
		t.Error("the conn of b is open after the ACK timeout")
	}
	want := []Message{{Source: "a", Instance: n.instance, CurrentRoute: []string{"a"}, ID: 1, Command: MSA, Body: []string{"b"}}}
	if diff := cmp.Diff(want, decodeMessages(t, b.written())); diff != "" {
		t.Errorf("written messages (-want +got):\n%s", diff)
	}

	// (4) Same list: updateNetwork stays false.
	n.meshLock.Lock()
	n.updateNetwork = false
	n.meshLock.Unlock()
	forceMSA(n)
	waitGoroutines(t)
	if _, _, update := selfClients(n); update {
		t.Error("updateNetwork is true, but the client list did not change")
	}

	// (5) Another client.
	removeClient(n, "b")
	addClient(n, "c", &scriptConn{})
	defer removeClient(n, "c")
	forceMSA(n)
	waitGoroutines(t)
	got, _, _ = selfClients(n)
	if diff := cmp.Diff([]string{"c"}, got); diff != "" {
		t.Errorf("network[a] (-want +got):\n%s", diff)
	}
}

func TestMSATimeoutAccessors(t *testing.T) {
	n := testNode(t, "a")

	n.SetMSATimeout(3)

	if got := n.GetMSATimeout(); got != 3*time.Second {
		t.Errorf("GetMSATimeout() = %v, want 3s", got)
	}
}

var solicitationTests = []struct {
	in              string
	namespace, host string
	ok              bool
}{
	{in: "meshage:ns:host", namespace: "ns", host: "host", ok: true},
	{in: "meshage::", ok: true},
	{in: "meshage:ns:host\n", namespace: "ns", host: "host\n", ok: true},
	{in: "meshage:ns"},
	{in: "meshage:a:b:c"},
	{in: "MESHAGE:a:b"},
	{in: " meshage:a:b"},
	{in: ""},
}

func TestParseSolicitation(t *testing.T) {
	for _, tt := range solicitationTests {
		t.Run(tt.in, func(t *testing.T) {
			namespace, host, ok := parseSolicitation([]byte(tt.in))

			if namespace != tt.namespace || host != tt.host || ok != tt.ok {
				t.Errorf("parseSolicitation(%q) = %q, %q, %v; want %q, %q, %v", tt.in, namespace, host, ok, tt.namespace, tt.host, tt.ok)
			}
		})
	}
}

func FuzzParseSolicitation(f *testing.F) {
	for _, tt := range solicitationTests {
		f.Add(tt.in)
	}

	f.Fuzz(func(t *testing.T, s string) {
		namespace, host, ok := parseSolicitation([]byte(s))

		if want := strings.Count(s, ":") == 2 && strings.HasPrefix(s, "meshage:"); ok != want {
			t.Fatalf("parseSolicitation(%q) ok = %v, want %v", s, ok, want)
		}
		if ok && "meshage:"+namespace+":"+host != s {
			t.Fatalf("parseSolicitation(%q) = %q, %q; they do not rebuild the input", s, namespace, host)
		}
	})
}

func TestHandleSolicitation(t *testing.T) {
	quiet(t)

	skip := seedWhere(t, func(r *rand.Rand) bool { return r.Intn(SOLICIT_RATIO) != 0 })
	draw := seedWhere(t, func(r *rand.Rand) bool { return r.Intn(SOLICIT_RATIO) == 0 })

	tests := []struct {
		name    string
		in      string
		clients int
		seed    int64
		dial    bool
	}{
		{name: "too few fields", in: "meshage:test"},
		{name: "other protocol", in: "other:test:b"},
		{name: "too many fields", in: "meshage:test:b:c"},
		{name: "other namespace", in: "meshage:other:b"},
		{name: "self", in: "meshage:test:a"},
		{name: "crowded and skipped", in: "meshage:test:127.0.0.1", clients: SOLICIT_LIMIT + 1, seed: skip},
		{name: "valid", in: "meshage:test:127.0.0.1", dial: true},
		{name: "at the limit", in: "meshage:test:127.0.0.1", clients: SOLICIT_LIMIT, seed: skip, dial: true},
		{name: "crowded but drawn", in: "meshage:test:127.0.0.1", clients: SOLICIT_LIMIT + 1, seed: draw, dial: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			n := testNode(t, "a")
			if tt.seed != 0 {
				n.rand = rand.New(rand.NewSource(tt.seed))
			}
			fakeClients(t, n, tt.clients)

			// handshake is what the dial sent after the handshake of a peer
			// that no longer solicits. A solicited dial hangs up: io.EOF.
			type handshake struct {
				name string
				err  error
			}
			var result chan handshake
			if tt.dial {
				ln, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				defer ln.Close()
				n.port = ln.Addr().(*net.TCPAddr).Port

				result = make(chan handshake, 1)
				go func() {
					conn, err := ln.Accept()
					if err != nil {
						result <- handshake{err: err}
						return
					}
					defer conn.Close()

					enc, dec := gob.NewEncoder(conn), gob.NewDecoder(conn)
					for _, v := range []any{"b", false, "test"} {
						if err := enc.Encode(v); err != nil {
							result <- handshake{err: err}
							return
						}
					}
					var h handshake
					h.err = dec.Decode(&h.name)
					result <- h
				}()
			}

			if got := n.handleSolicitation([]byte(tt.in)); got != tt.dial {
				t.Fatalf("handleSolicitation(%q) = %v, want %v", tt.in, got, tt.dial)
			}
			if tt.dial {
				var h handshake
				polltest.Within(t, "the listener to get the dial", func() { h = <-result })
				if h.err != io.EOF {
					t.Errorf("dial sent name %q (error %v) to a peer that does not solicit; want io.EOF from a solicited dial", h.name, h.err)
				}
			}
		})
	}
}

func TestDegreeSolicits(t *testing.T) {
	quiet(t)

	udp, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer udp.Close()

	n := testNode(t, "a")
	n.port = udp.LocalAddr().(*net.UDPAddr).Port
	n.rand = rand.New(rand.NewSource(seedWhere(t, func(r *rand.Rand) bool { return r.Intn(2) == 1 })))

	n.SetDegree(1)

	udp.SetReadDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, 1024)
	read, _, err := udp.ReadFromUDP(buf)
	if err != nil {
		t.Fatalf("read solicitation: %v", err)
	}

	n.SetDegree(0)

	namespace, host, ok := parseSolicitation(buf[:read])
	if namespace != "test" || host != "a" || !ok {
		t.Errorf("solicitation %q parses to %q, %q, %v; want test, a, true", buf[:read], namespace, host, ok)
	}
	if got := n.GetDegree(); got != 0 {
		t.Errorf("GetDegree() = %v, want 0", got)
	}
}

// zeroSource is a random source that gives only 0. It counts its numbers.
type zeroSource struct{ count int }

func (s *zeroSource) Seed(int64) {}

func (s *zeroSource) Int63() int64 {
	s.count++
	return 0
}

// Bug: a node that started before its network never solicited again.
func TestCheckDegreeRetriesAfterError(t *testing.T) {
	quiet(t)

	udp, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer udp.Close()

	n := testNode(t, "retry")
	n.port = udp.LocalAddr().(*net.UDPAddr).Port
	n.degree = 1
	// each wait has a random length, which is 0 here
	waits := &zeroSource{}
	n.rand = rand.New(waits)

	calls := 0
	polltest.Within(t, "the degree check to return", func() {
		n.meetDegree(func() error {
			n.broadcastIP = net.ParseIP("::1") // the dial fails
			if calls++; calls == 3 {
				n.broadcastIP = net.IPv4(127, 0, 0, 1)
				n.SetDegree(0) // the loop ends after this solicitation
			}
			return n.solicit()
		})
	})
	if calls != 3 || waits.count != calls {
		t.Errorf("%d waits after %d solicitations, want 3 after 3", waits.count, calls)
	}

	udp.SetReadDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, 1024)
	read, _, err := udp.ReadFromUDP(buf)
	if err != nil {
		t.Fatalf("no solicitation after two errors: %v", err)
	}
	if got, want := string(buf[:read]), "meshage:test:retry"; got != want {
		t.Errorf("solicitation = %q, want %q", got, want)
	}
	text := fmt.Sprintf("checkDegree: dial udp4 [::1]:%v:", n.port)
	if got := strings.Count(strings.Join(testRing.Dump(), "\n"), text); got != 1 {
		t.Errorf("the error is in the log %d times, want 1", got)
	}
}
