// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package iomeshage

import (
	"bytes"
	"encoding/gob"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/meshage"
	"github.com/sandia-minimega/minimega/v2/internal/polltest"
)

// freePort returns a port that is free for both TCP and UDP.
func freePort(t *testing.T) int {
	t.Helper()

	for i := 0; i < 20; i++ {
		ln, err := net.Listen("tcp", ":0")
		if err != nil {
			t.Fatal(err)
		}
		port := ln.Addr().(*net.TCPAddr).Port
		pc, err := net.ListenPacket("udp4", fmt.Sprintf(":%d", port))
		ln.Close()
		if err == nil {
			pc.Close()
			return port
		}
	}

	t.Fatal("no port is free for both TCP and UDP")
	return 0
}

// newMeshIOM returns an IOMeshage on a real mesh node with one peer. The peer
// speaks the mesh protocol on a socket and answers each request with answer.
func newMeshIOM(t *testing.T, answer func(Message) Message) *IOMeshage {
	t.Helper()

	gob.Register(Message{})

	port := freePort(t)
	node := meshage.NewNode("self", t.Name(), 0, meshage.DEFAULT_MSA_TIMEOUT, net.IPv4(127, 0, 0, 1), port, "test")

	iom, err := New(t.TempDir(), node, "", false)
	if err != nil {
		t.Fatal(err)
	}

	var conn net.Conn
	polltest.Until(t, "the mesh node listens", func() bool {
		conn, err = net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		return err == nil
	})

	var wg sync.WaitGroup
	done := make(chan struct{})
	t.Cleanup(func() {
		conn.Close()
		close(done)
		wg.Wait()
	})

	// minimega passes the messages of the node to iomeshage in the same way
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case m := <-node.Messages(meshage.Control):
				iom.Messages <- m
			case <-done:
				return
			}
		}
	}()

	enc, dec := gob.NewEncoder(conn), gob.NewDecoder(conn)

	// gob matches the fields of the meshage handshake by name. A node with no
	// Classify function sends every message on the control link.
	var hello struct {
		Protocol int
		Name     string
		Version  string
		MSA      time.Duration
		Class    meshage.Class
		Session  uint64
		Instance uint64
	}
	if err := dec.Decode(&hello); err != nil {
		t.Fatalf("handshake: %v", err)
	}
	hello.Name, hello.Class, hello.Session, hello.Instance = "peer", meshage.Control, 1, 1
	if err := enc.Encode(hello); err != nil {
		t.Fatalf("handshake: %v", err)
	}

	var accept struct{ Reject string }
	if err := dec.Decode(&accept); err != nil || accept.Reject != "" {
		t.Fatalf("handshake: %v, rejected: %q", err, accept.Reject)
	}

	send := func(m meshage.Message) error {
		m.Source, m.Instance, m.CurrentRoute = "peer", 1, []string{"peer"}
		return enc.Encode(m)
	}
	if err := send(meshage.Message{Command: meshage.MSA, ID: 1, Body: []string{"self"}}); err != nil {
		t.Fatalf("announcing the peer: %v", err)
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			var m meshage.Message
			if dec.Decode(&m) != nil {
				return // the test closed the connection
			}
			if m.Command == meshage.ACK {
				continue
			}
			if enc.Encode(meshage.Message{Command: meshage.ACK, Seq: m.Seq}) != nil {
				return
			}
			if m.Command != meshage.MESSAGE {
				continue
			}

			req := m.Body.(Message)
			resp := answer(req)
			resp.From, resp.Type, resp.Filename, resp.TID = "peer", TYPE_RESPONSE, req.Filename, req.TID
			if send(meshage.Message{Command: meshage.MESSAGE, Recipients: []string{"self"}, Body: resp}) != nil {
				return
			}
		}
	}()

	return iom
}

// TestGetFromNewPeer checks that Get asks a peer that has just joined the mesh.
// The node refreshes its own view of the mesh only every 10 seconds.
func TestGetFromNewPeer(t *testing.T) {
	data := []byte("contents")
	iom := newMeshIOM(t, func(req Message) Message {
		resp := Message{ACK: true, Part: 1, Size: int64(len(data)), Perm: 0640}
		if req.Type == TYPE_XFER {
			resp.Part, resp.Data = req.Part, data
		}
		return resp
	})

	path := filepath.Join(iom.base, "f")
	polltest.Until(t, "Get fetches the file from the new peer", func() bool {
		if err := iom.Get("f"); err != nil && err != ErrInFlight {
			t.Fatalf("Get: %v", err)
		}
		_, err := os.Stat(path)
		return err == nil && len(iom.Status()) == 0
	})

	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, data) {
		t.Errorf("got %q, %v; want %q", got, err, data)
	}
}

// TestStreamRejectsBadPart checks that Stream ends at a part that the peer
// could not read. Older nodes send such a part with no data.
func TestStreamRejectsBadPart(t *testing.T) {
	iom := newMeshIOM(t, func(req Message) Message {
		return Message{ACK: true, Part: 1, Size: 10}
	})

	var parts chan []byte
	polltest.Until(t, "Stream finds the file", func() bool {
		var err error
		parts, err = iom.Stream("f")
		return err == nil
	})

	for p := range parts {
		t.Errorf("Stream returned a part of %v bytes, want none", len(p))
	}
}
