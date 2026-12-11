// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package minitunnel

import (
	"encoding/gob"
	"io"
	"net"
	"testing"
	"time"
)

// A connection that Accept returned before close but that is added after it
// must be closed, not tunneled past a completed CloseForward.
func TestForwardRejectsConnectionAfterClose(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &forward{listener: ln}
	f.close()

	server, client := net.Pipe()
	defer client.Close()

	if f.addConnection(server) {
		t.Error("addConnection accepted a connection after close")
	}
	if _, err := server.Write([]byte("x")); err == nil {
		t.Error("connection added after close is still open")
	}
}

// DATA already queued when the local side half-closes must still reach the
// local connection, and an idle writer must still exit once the reader is done.
func TestTransferDrainsQueuedDataAfterHalfClose(t *testing.T) {
	for _, queued := range []int{0, 100} {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()

		peer, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer peer.Close()
		local, err := ln.Accept()
		if err != nil {
			t.Fatal(err)
		}

		tun := &Tunnel{enc: gob.NewEncoder(io.Discard), chans: makeChans()}
		in, _ := tun.chans.add(1)
		for i := 0; i < queued; i++ {
			in <- &tunnelMessage{Type: DATA, TID: 1, Data: []byte("x")}
		}

		// the reader sees EOF at once, so done closes while DATA is queued
		peer.(*net.TCPConn).CloseWrite()
		go tun.transfer(in, local, 1)

		peer.SetReadDeadline(time.Now().Add(5 * time.Second))
		got, err := io.ReadAll(peer) // ends when the writer closes local
		if err != nil || len(got) != queued {
			t.Errorf("queued %d: got %d bytes, %v", queued, len(got), err)
		}
	}
}
