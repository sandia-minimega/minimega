// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package harness

import (
	"encoding/gob"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/minitunnel"
	"github.com/sandia-minimega/minimega/v2/internal/ron"
)

// newRonServer starts a ron server that accepts any client on a local TCP
// port. It returns the address of the server and its files directory.
func newRonServer(t *testing.T) (string, string) {
	t.Helper()

	// keep the files directory below the temporary directory, so that a path
	// that leaves the files directory stays in the temporary directory
	files := filepath.Join(t.TempDir(), "files")

	s, err := ron.NewServer(files, "ns", nil)
	if err != nil {
		t.Fatal(err)
	}
	s.UseVMs = false

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()

	if err := s.Listen(port); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		// Destroy waits for the clients to disconnect
		if err := poll(10*time.Second, 10*time.Millisecond, func() error {
			if n := s.Clients(); n != 0 {
				return os.ErrDeadlineExceeded
			}
			return nil
		}); err != nil {
			t.Errorf("clients still connected to the ron server")
		}
		s.Destroy()
	})

	return net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), files
}

func dialRonPeer(t *testing.T, addr, uuid string) *RonPeer {
	t.Helper()

	p, err := DialRonPeer(addr, uuid)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)

	return p
}

// The harness has its own copy of the message types of ron.
func TestRonPeerMessageTypes(t *testing.T) {
	for got, want := range map[RonType]ron.Type{
		RonClientMessage: ron.MESSAGE_CLIENT,
		ronTunnelMessage: ron.MESSAGE_TUNNEL,
		RonFileMessage:   ron.MESSAGE_FILE,
	} {
		if int(got) != int(want) {
			t.Errorf("message type %v = %d, want %d as in ron", want, got, want)
		}
	}
}

// A heartbeat and a message without a payload reach the server in a form that
// it accepts or refuses, but that it can decode.
func TestRonPeerHeartbeat(t *testing.T) {
	addr, _ := newRonServer(t)
	p := dialRonPeer(t, addr, "peer")

	if err := p.Heartbeat("other", map[string]string{"k": "v"}); err != nil {
		t.Fatal(err)
	}
	if p.WaitClosed(200 * time.Millisecond) {
		t.Fatal("server closed the connection after a heartbeat")
	}

	if err := p.SendWithoutPayload(RonFileMessage); err != nil {
		t.Fatal(err)
	}
	if !p.WaitClosed(5 * time.Second) {
		t.Fatal("server did not close the connection after a file message without a file")
	}
}

func TestRonPeerHandshakeRefused(t *testing.T) {
	addr, _ := newRonServer(t)

	if p, err := DialRonPeer(addr, "../peer"); err == nil {
		p.Close()
		t.Fatal("server accepted a UUID that is not a file name")
	}
}

func TestRonPeerSendFile(t *testing.T) {
	addr, files := newRonServer(t)
	p := dialRonPeer(t, addr, "peer")

	if err := p.SendFile(7, "tmp/peer.txt", []byte("from the peer")); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(files, "ns", "miniccc_responses", "7", "peer", "tmp", "peer.txt")
	// the server creates the file before it writes the data
	if err := poll(5*time.Second, 10*time.Millisecond, func() error {
		b, err := os.ReadFile(path)
		if err == nil && string(b) != "from the peer" {
			err = fmt.Errorf("read %v = %q", path, b)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if p.WaitClosed(100 * time.Millisecond) {
		t.Fatal("server closed the connection after a permitted file")
	}

	// the server closes the connection of a client that sends a file for a
	// path outside the client's response directory
	if err := p.SendFile(7, "../../../../escaped", []byte("from the peer")); err != nil {
		t.Fatal(err)
	}
	if !p.WaitClosed(5 * time.Second) {
		t.Fatal("server did not close the connection")
	}
	if _, err := os.Stat(filepath.Join(files, "escaped")); err == nil {
		t.Fatal("peer wrote a file outside its response directory")
	}
}

func TestRonPeerRequestFile(t *testing.T) {
	addr, files := newRonServer(t)

	// more than one part (ron.PART_SIZE)
	want := strings.Repeat("0123456789abcdef", 20000)
	if err := os.WriteFile(filepath.Join(files, "served"), []byte(want), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(files), "secret"), []byte("host secret"), 0600); err != nil {
		t.Fatal(err)
	}

	p := dialRonPeer(t, addr, "peer")

	got, err := p.RequestFile("served", 5*time.Second)
	if err != nil || string(got) != want {
		t.Fatalf("RequestFile(served) = %d bytes, %v; want %d bytes", len(got), err, len(want))
	}

	got, err = p.RequestFile("../secret", 5*time.Second)
	if err == nil {
		t.Fatalf("RequestFile(../secret) = %q, want an error", got)
	}
	// the server drops a client that asks for a file outside the files directory
	if !strings.Contains(err.Error(), "server closed the connection") {
		t.Fatalf("RequestFile(../secret) error = %v, want the server to close the connection", err)
	}
}

func TestRonPeerTunnelConnectRefused(t *testing.T) {
	addr, _ := newRonServer(t)
	p := dialRonPeer(t, addr, "peer")

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	accepted := make(chan struct{})
	go func() {
		if conn, err := ln.Accept(); err == nil {
			conn.Close()
			close(accepted)
		}
	}()

	reply, err := p.TunnelConnect("127.0.0.1", ln.Addr().(*net.TCPAddr).Port, []byte("hello"), 5*time.Second)
	if err == nil {
		t.Fatalf("TunnelConnect = %q, want an error", reply)
	}
	if !strings.Contains(err.Error(), "no reverse tunnel") {
		t.Fatalf("TunnelConnect error = %v, want the refusal of the server", err)
	}

	select {
	case <-accepted:
		t.Fatal("server connected to the listener for the peer")
	case <-time.After(100 * time.Millisecond):
	}
}

// The local end of this tunnel connects for the remote end, as a minitunnel
// does when it trusts the remote end.
func TestRonPeerTunnelConnectReply(t *testing.T) {
	server, conn := net.Pipe()
	defer server.Close()

	p := newRonPeer(conn)
	go p.read()
	defer p.Close()

	go func() {
		enc, dec := gob.NewEncoder(server), gob.NewDecoder(server)

		tun := newTunnelStream(func(b []byte) error {
			return enc.Encode(&ron.Message{Type: ron.MESSAGE_TUNNEL, Tunnel: b})
		})

		go func() {
			defer tun.in.Close()

			for {
				var m ron.Message
				if err := dec.Decode(&m); err != nil {
					return
				}
				tun.in.Write(m.Tunnel)
			}
		}()

		tun.enc.Encode(&tunnelMessage{Type: minitunnel.HANDSHAKE})

		var ack, connect, data tunnelMessage
		tun.dec.Decode(&ack)
		tun.dec.Decode(&connect)
		tun.dec.Decode(&data)

		tun.enc.Encode(&tunnelMessage{
			Type: minitunnel.DATA,
			TID:  connect.TID,
			Data: []byte(fmt.Sprintf("%v:%v got %s", connect.Host, connect.Port, data.Data)),
		})
	}()

	reply, err := p.TunnelConnect("127.0.0.1", 80, []byte("hello"), 5*time.Second)
	if err != nil || string(reply) != "127.0.0.1:80 got hello" {
		t.Fatalf("TunnelConnect = %q, %v; want the reply of the destination", reply, err)
	}
}
