// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package minitunnel

import (
	"encoding/gob"
	"net"
	"testing"
	"time"
)

// The dialing end is the host, the other end a guest that may send anything.
func TestPeerCannotOpenConnectionsOrListeners(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port

	host, guest := net.Pipe()
	defer guest.Close()
	enc, dec := gob.NewEncoder(guest), gob.NewDecoder(guest)

	go func() {
		var m tunnelMessage
		if dec.Decode(&m) == nil {
			enc.Encode(&tunnelMessage{Type: HANDSHAKE, Ack: true})
		}
	}()

	if _, err := Dial(host); err != nil {
		t.Fatal(err)
	}
	guest.SetDeadline(time.Now().Add(5 * time.Second))

	for _, m := range []tunnelMessage{
		{Type: CONNECT, TID: 1, Host: "127.0.0.1", Port: port},
		{Type: FORWARD, TID: 2, Source: 0, Host: "127.0.0.1", Port: port},
	} {
		if err := enc.Encode(&m); err != nil {
			t.Fatal(err)
		}

		var resp tunnelMessage
		if err := dec.Decode(&resp); err != nil {
			t.Fatalf("message type %v got no refusal: %v", m.Type, err)
		}
		if resp.TID != m.TID || resp.Error != "refused" {
			t.Errorf("message type %v: reply %+v, want a refusal", m.Type, resp)
		}
	}
}
