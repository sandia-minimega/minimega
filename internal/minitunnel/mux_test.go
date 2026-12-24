package minitunnel

import (
	"encoding/gob"
	"errors"
	"net"
	"strings"
	"testing"
	"time"
)

// A mux send blocked on a full queue must give up when the TID is removed,
// otherwise one stalled stream blocks every other stream on the transport.
func TestMuxSendReleasedByRemove(t *testing.T) {
	c := makeChans()
	in := c.add(1)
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

// Bug: the tunnel read nothing while it connected. An address that does not
// answer then stopped all tunnels, and miniccc, for about two minutes.
func TestTunnelReadsWhileItConnects(t *testing.T) {
	release := make(chan struct{})
	old := netDial
	netDial = func(_, addr string) (net.Conn, error) {
		if strings.HasPrefix(addr, "slow:") {
			<-release
		}
		return nil, errors.New("no route to " + addr)
	}

	local, remote := net.Pipe()
	remote.SetDeadline(time.Now().Add(5 * time.Second))
	served := make(chan error, 1)
	go func() { served <- ListenAndServe(local) }()
	enc, dec := gob.NewEncoder(remote), gob.NewDecoder(remote)
	do := func(m tunnelMessage) (answer tunnelMessage) {
		t.Helper()
		if err := errors.Join(enc.Encode(m), dec.Decode(&answer)); err != nil {
			t.Fatalf("message %+v: %v", m, err)
		}
		return answer
	}
	t.Cleanup(func() {
		remote.Close()
		netDial = old
	})

	do(tunnelMessage{Type: HANDSHAKE})
	if err := <-served; err != nil {
		t.Fatal(err)
	}
	for _, m := range []tunnelMessage{{Type: CONNECT, TID: 1, Host: "slow", Port: 80}, {Type: DATA, TID: 1, Data: []byte("x")}} {
		if err := enc.Encode(m); err != nil {
			t.Fatal(err)
		}
	}
	if m := do(tunnelMessage{Type: CONNECT, TID: 2, Host: "other", Port: 80}); m.Type != CLOSED || m.TID != 2 || m.Error != "no route to other:80" {
		t.Errorf("answer during the connect = %+v, want CLOSED for TID 2", m)
	}

	close(release)
	var m tunnelMessage
	if err := dec.Decode(&m); err != nil || m.Type != CLOSED || m.TID != 1 || m.Error != "no route to slow:80" {
		t.Errorf("answer after the connect = %+v, %v, want CLOSED for TID 1", m, err)
	}
}
