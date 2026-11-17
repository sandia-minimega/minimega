package minitunnel

import (
	"encoding/gob"
	"io"
	"net"
	"testing"
	"time"
)

// A mux send blocked on a full queue must give up when the TID is removed,
// otherwise one stalled stream blocks every other stream on the transport.
func TestMuxSendReleasedByRemove(t *testing.T) {
	c := makeChans()
	in, err := c.add(1)
	if err != nil {
		t.Fatal(err)
	}
	for len(in) < cap(in) {
		in <- &tunnelMessage{}
	}

	sent := make(chan bool)
	go func() { sent <- c.send(1, &tunnelMessage{}) }()

	select {
	case <-sent:
		t.Fatal("send to a full queue returned before remove")
	case <-time.After(50 * time.Millisecond):
	}

	c.remove(1)

	select {
	case <-sent:
	case <-time.After(5 * time.Second):
		t.Fatal("send still blocked after remove")
	}

	if c.send(1, &tunnelMessage{}) {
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
