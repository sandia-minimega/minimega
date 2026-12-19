// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package ron

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.uber.org/goleak"
)

// socketDir returns a new folder with a short path for unix sockets.
func socketDir(t *testing.T) string {
	t.Helper()

	dir, err := os.MkdirTemp("", "ron")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })

	return dir
}

func hasListener(s *Server, addr string) bool {
	s.listenersLock.Lock()
	defer s.listenersLock.Unlock()

	_, ok := s.listeners[addr]
	return ok
}

func TestListenUnixTwiceFails(t *testing.T) {
	s := newSessionServer(t)
	path := filepath.Join(socketDir(t), "cc")

	if err := s.ListenUnix(path); err != nil {
		t.Fatalf("ListenUnix: %v", err)
	}
	if err := s.ListenUnix(path); err == nil || !strings.Contains(err.Error(), "already listening") {
		t.Fatalf("second ListenUnix error = %v, want already listening", err)
	}
}

func TestListenUnixClientSetsCCActive(t *testing.T) {
	vm := &ccFakeVM{uuid: ccTestUUID}
	s := newSessionServer(t, vm)
	path := filepath.Join(socketDir(t), "cc")

	if err := s.ListenUnix(path); err != nil {
		t.Fatalf("ListenUnix: %v", err)
	}

	conn, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}

	p := startPeer(t, conn, "", clientHello(ccTestUUID))
	if reply := p.waitReply(t); reply.Client == nil || reply.Client.UUID != ccTestUUID {
		t.Fatalf("handshake reply = %+v, want client %v", reply, ccTestUUID)
	}
	waitCCCalls(t, vm, true)
	if !s.HasClient(ccTestUUID) {
		t.Fatal("client was not added")
	}

	conn.Close()
	waitCCCalls(t, vm, true, false)
	if s.HasClient(ccTestUUID) {
		t.Fatal("client is still in the client list after disconnect")
	}
}

func TestCloseUnix(t *testing.T) {
	s := newSessionServer(t)
	dir := socketDir(t)
	first, second := filepath.Join(dir, "first"), filepath.Join(dir, "second")

	if err := s.CloseUnix(filepath.Join(dir, "unknown")); err != nil {
		t.Fatalf("CloseUnix for an unknown path: %v", err)
	}

	ignore := goleak.IgnoreCurrent()

	if err := s.ListenUnix(first); err != nil {
		t.Fatalf("ListenUnix(first): %v", err)
	}
	if err := s.CloseUnix(first); err != nil {
		t.Fatalf("CloseUnix(first): %v", err)
	}

	if hasListener(s, first) {
		t.Fatal("closed listener is still in the listener list")
	}
	goleak.VerifyNone(t, ignore)

	if err := s.ListenUnix(second); err != nil {
		t.Fatalf("ListenUnix(second): %v", err)
	}
	if !hasListener(s, second) {
		t.Fatal("second listener is not in the listener list")
	}
}

func TestListenTCPTwiceFails(t *testing.T) {
	s := newSessionServer(t)
	port := freePort(t)

	if err := s.Listen(port); err != nil {
		t.Fatalf("Listen(%d): %v", port, err)
	}
	if err := s.Listen(port); err == nil {
		t.Fatalf("second Listen(%d) succeeded", port)
	}
}

// acceptSerial accepts one connection on ln, which stands in for the serial
// socket of QEMU.
func acceptSerial(t *testing.T, ln *net.UnixListener) net.Conn {
	t.Helper()

	ln.SetDeadline(time.Now().Add(5 * time.Second))

	conn, err := ln.Accept()
	if err != nil {
		t.Fatalf("accept serial connection: %v", err)
	}
	return conn
}

func TestDialSerialReconnects(t *testing.T) {
	vm := &ccFakeVM{uuid: ccTestUUID}
	s := newSessionServer(t, vm)
	path := filepath.Join(socketDir(t), "serial")

	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })

	ignore := goleak.IgnoreCurrent()

	if err := s.DialSerial(path, ccTestUUID); err != nil {
		t.Fatalf("DialSerial: %v", err)
	}

	connect := func() *cccPeer {
		t.Helper()

		m := Message{Type: MESSAGE_CLIENT, Version: "v1", Client: &Client{Hostname: "guest"}}
		p := startPeer(t, acceptSerial(t, ln), "", m)

		reply := p.waitReply(t)
		if reply.UUID != ccTestUUID || reply.Client == nil || reply.Client.UUID != ccTestUUID {
			t.Fatalf("handshake reply = %+v, want the VM UUID %v", reply, ccTestUUID)
		}
		return p
	}

	first := connect()
	waitCCCalls(t, vm, true)

	first.conn.Close()
	waitCCCalls(t, vm, true, false)

	second := connect()
	waitCCCalls(t, vm, true, false, true)

	s.UnregisterVM(vm)
	vm.wantCalls(t, true, false, true, false)

	second.conn.Close()
	waitFor(t, "the serial connection to close", func() bool {
		s.connsLock.Lock()
		defer s.connsLock.Unlock()

		_, ok := s.conns[path]
		return !ok
	})

	if s.HasClient(ccTestUUID) {
		t.Fatal("client is still in the client list after disconnect")
	}
	goleak.VerifyNone(t, ignore)
	vm.wantCalls(t, true, false, true, false)
}

// A VM killed and started again gets a new serial monitor. The old one, if it
// was waiting to retry a handshake, must not dial the new QEMU and close the
// connection of the new monitor.
func TestDialSerialReplacesOldMonitor(t *testing.T) {
	vm := &ccFakeVM{uuid: ccTestUUID}
	s := newSessionServer(t, vm)
	path := filepath.Join(socketDir(t), "serial")

	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })

	if err := s.DialSerial(path, ccTestUUID); err != nil {
		t.Fatalf("DialSerial: %v", err)
	}

	// the first QEMU exits before miniccc connects, so the old monitor waits
	// to retry its handshake
	acceptSerial(t, ln).Close()

	if err := s.DialSerial(path, ccTestUUID); err != nil {
		t.Fatalf("DialSerial: %v", err)
	}

	m := Message{Type: MESSAGE_CLIENT, Version: "v1", Client: &Client{Hostname: "guest"}}
	p := startPeer(t, acceptSerial(t, ln), "", m)
	p.waitReply(t)
	waitCCCalls(t, vm, true)

	ln.SetDeadline(time.Now().Add((CLIENT_RECONNECT_RATE + 1) * time.Second))
	if conn, err := ln.Accept(); err == nil {
		conn.Close()
		t.Fatal("the old monitor dialed the serial port of the new QEMU")
	}
	vm.wantCalls(t, true)
}
