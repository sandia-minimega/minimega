// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package ron

import (
	"bytes"
	"encoding/gob"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"go.uber.org/goleak"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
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

	if err := s.ListenUnix(path, ""); err != nil {
		t.Fatalf("ListenUnix: %v", err)
	}
	if err := s.ListenUnix(path, ""); err == nil || !strings.Contains(err.Error(), "already listening") {
		t.Fatalf("second ListenUnix error = %v, want already listening", err)
	}
}

func TestListenUnixClientSetsCCActive(t *testing.T) {
	vm := &ccFakeVM{uuid: ccTestUUID}
	s := newSessionServer(t, vm)
	path := filepath.Join(socketDir(t), "cc")

	if err := s.ListenUnix(path, ""); err != nil {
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

// Bug: a guest on the cc socket of one container connected as another VM.
func TestListenUnixKeepsVM(t *testing.T) {
	for _, tt := range []struct {
		name, reported string
		wantErr        string
	}{
		{"own UUID", sessionUUID, ""},
		{"swapped bytes", unmangle(sessionUUID), ""},
		{"no UUID", "", ""},
		{"other VM", otherUUID, "does not match"},
		{"swapped bytes of other VM", unmangle(otherUUID), "does not match"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			logs := log.NewRing(100)
			log.AddLogRing(t.Name(), logs, log.ERROR)
			t.Cleanup(func() { log.DelLogger(t.Name()) })

			s := newSessionServer(t, newSessionVM(sessionUUID), newSessionVM(otherUUID))
			path := filepath.Join(socketDir(t), "cc")
			if err := s.ListenUnix(path, sessionUUID); err != nil {
				t.Fatalf("ListenUnix: %v", err)
			}
			conn, err := net.Dial("unix", path)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()

			p := startPeer(t, conn, "", clientHello(tt.reported))
			if tt.wantErr == "" {
				p.waitReply(t)
				polltest.Until(t, "the client connects", func() bool { return s.HasClient(sessionUUID) })
			} else {
				polltest.Within(t, "the server closes the connection", func() { <-p.done })
				if got := strings.Join(logs.Dump(), "\n"); !strings.Contains(got, tt.wantErr) {
					t.Errorf("log %q, want %q", got, tt.wantErr)
				}
				if s.HasClient(sessionUUID) {
					t.Errorf("the guest connected as its own VM %v", sessionUUID)
				}
			}
			if s.HasClient(otherUUID) {
				t.Errorf("the guest of %v connected as the VM %v", sessionUUID, otherUUID)
			}
		})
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

	if err := s.ListenUnix(first, ""); err != nil {
		t.Fatalf("ListenUnix(first): %v", err)
	}
	if err := s.CloseUnix(first); err != nil {
		t.Fatalf("CloseUnix(first): %v", err)
	}

	if hasListener(s, first) {
		t.Fatal("closed listener is still in the listener list")
	}
	goleak.VerifyNone(t, ignore)

	if err := s.ListenUnix(second, ""); err != nil {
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
	polltest.Until(t, "the serial connection to close", func() bool {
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

// A connection that never sends the handshake must not stop the server from
// accepting other clients.
func TestSilentConnDoesNotBlockAccept(t *testing.T) {
	vm := &ccFakeVM{uuid: ccTestUUID}
	s := newSessionServer(t, vm)
	path := filepath.Join(socketDir(t), "cc")

	if err := s.ListenUnix(path, ""); err != nil {
		t.Fatalf("ListenUnix: %v", err)
	}

	silent, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { silent.Close() })

	conn, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })

	p := startPeer(t, conn, "", clientHello(ccTestUUID))
	if reply := p.waitReply(t); reply.Client == nil || reply.Client.UUID != ccTestUUID {
		t.Fatalf("handshake reply = %+v, want client %v", reply, ccTestUUID)
	}
}

// The server closes a connection that does not finish the handshake in time,
// and it does not apply that limit to a client that finished the handshake.
func TestHandshakeTimeout(t *testing.T) {
	vm := &ccFakeVM{uuid: ccTestUUID}
	s := newSessionServer(t, vm)
	s.handshakeTimeout = 200 * time.Millisecond
	path := filepath.Join(socketDir(t), "cc")

	if err := s.ListenUnix(path, ""); err != nil {
		t.Fatalf("ListenUnix: %v", err)
	}

	silent, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { silent.Close() })

	conn, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })

	p := startPeer(t, conn, "", clientHello(ccTestUUID))
	p.waitReply(t)

	silent.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := silent.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("read from silent connection = %v, want EOF", err)
	}

	time.Sleep(2 * s.handshakeTimeout)
	if !s.HasClient(ccTestUUID) {
		t.Fatal("client was dropped after the handshake timeout")
	}
}

// DialSerial keeps trying while the serial port is not there, for example
// while the VM is down before a restart.
func TestDialSerialRetriesAfterDialError(t *testing.T) {
	vm := &ccFakeVM{uuid: ccTestUUID}
	s := newSessionServer(t, vm)
	s.redialDelay = 20 * time.Millisecond
	path := filepath.Join(socketDir(t), "serial")

	if err := s.DialSerial(path, ccTestUUID); err != nil {
		t.Fatalf("DialSerial: %v", err)
	}
	// A VM that quit can stay down for a long time. The monitor must not
	// give up.
	time.Sleep(25 * s.redialDelay)

	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })

	m := Message{Type: MESSAGE_CLIENT, Version: "v1", Client: &Client{Hostname: "guest"}}
	p := startPeer(t, acceptSerial(t, ln), "", m)
	if reply := p.waitReply(t); reply.UUID != ccTestUUID {
		t.Fatalf("handshake reply = %+v, want the VM UUID %v", reply, ccTestUUID)
	}

	s.UnregisterVM(vm)
	p.conn.Close()
	polltest.Until(t, "the serial connection to close", func() bool {
		s.connsLock.Lock()
		defer s.connsLock.Unlock()

		_, ok := s.conns[path]
		return !ok
	})
}

// DialSerial stops trying when the VM goes away.
func TestDialSerialStopsAfterUnregister(t *testing.T) {
	vm := &ccFakeVM{uuid: ccTestUUID}
	s := newSessionServer(t, vm)
	s.redialDelay = 20 * time.Millisecond
	path := filepath.Join(socketDir(t), "serial")

	ignore := goleak.IgnoreCurrent()

	if err := s.DialSerial(path, ccTestUUID); err != nil {
		t.Fatalf("DialSerial: %v", err)
	}
	time.Sleep(100 * time.Millisecond)

	s.UnregisterVM(vm)
	goleak.VerifyNone(t, ignore)
}

// A later DialSerial replaces the monitor of a path, so a path has one monitor.
func TestDialSerialOneMonitorPerPath(t *testing.T) {
	vm := &ccFakeVM{uuid: ccTestUUID}
	s := newSessionServer(t, vm)
	s.redialDelay = 20 * time.Millisecond
	path := filepath.Join(socketDir(t), "serial")

	for i := 0; i < 2; i++ {
		if err := s.DialSerial(path, ccTestUUID); err != nil {
			t.Fatalf("DialSerial: %v", err)
		}
	}

	s.connsLock.Lock()
	n := len(s.serials)
	s.connsLock.Unlock()
	if n != 1 {
		t.Fatalf("monitors = %d, want 1", n)
	}

	monitors := func() int {
		s.connsLock.Lock()
		defer s.connsLock.Unlock()
		return len(s.serials)
	}

	// the monitor runs until the VM goes, and a later DialSerial then works
	s.UnregisterVM(vm)
	polltest.Until(t, "the monitor to stop", func() bool { return monitors() == 0 })

	s.RegisterVM(vm)
	if err := s.DialSerial(path, ccTestUUID); err != nil {
		t.Fatalf("DialSerial after the monitor stopped: %v", err)
	}
	if n := monitors(); n != 1 {
		t.Fatalf("monitors after a new DialSerial = %d, want 1", n)
	}

	s.UnregisterVM(vm)
	polltest.Until(t, "the new monitor to stop", func() bool { return monitors() == 0 })
}

// The monitor also stops when the server is destroyed.
func TestDialSerialStopsAfterDestroy(t *testing.T) {
	vm := &ccFakeVM{uuid: ccTestUUID}
	s := newSessionServer(t, vm)
	s.redialDelay = 20 * time.Millisecond
	path := filepath.Join(socketDir(t), "serial")
	t.Cleanup(func() { s.UnregisterVM(vm) })

	if err := s.DialSerial(path, ccTestUUID); err != nil {
		t.Fatalf("DialSerial: %v", err)
	}

	atomic.StoreUint64(&s.isdestroyed, 1)
	polltest.Until(t, "the monitor to stop", func() bool {
		s.connsLock.Lock()
		defer s.connsLock.Unlock()
		return len(s.serials) == 0
	})
}

// A VM that quit has no serial port, and the monitor dials again and again.
// Only the first dial error in a row is logged as an error.
func TestDialSerialLogsFirstDialError(t *testing.T) {
	var buf lockedBuffer
	log.AddLogger("ron-dial-test", &buf, log.DEBUG, false)
	t.Cleanup(func() { log.DelLogger("ron-dial-test") })

	vm := &ccFakeVM{uuid: ccTestUUID}
	s := newSessionServer(t, vm)
	s.redialDelay = 20 * time.Millisecond
	path := filepath.Join(socketDir(t), "serial")
	t.Cleanup(func() { s.UnregisterVM(vm) })

	// failed counts the dial errors that were logged at level.
	failed := func(level string) int {
		var n int
		for _, line := range strings.Split(buf.String(), "\n") {
			if strings.Contains(line, level+" ") && strings.Contains(line, "dialing serial port "+path) {
				n++
			}
		}
		return n
	}

	if err := s.DialSerial(path, ccTestUUID); err != nil {
		t.Fatalf("DialSerial: %v", err)
	}
	polltest.Until(t, "more dial errors", func() bool { return failed("DEBUG") >= 3 })
	if n := failed("ERROR"); n != 1 {
		t.Fatalf("dial errors logged as errors = %d, want 1", n)
	}

	// after a good connection, the next dial error is an error again
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	p := startPeer(t, acceptSerial(t, ln), "", clientHello(ccTestUUID))
	p.waitReply(t)
	before := failed("DEBUG")

	ln.Close()
	p.conn.Close()
	polltest.Until(t, "more dial errors after the connection", func() bool { return failed("DEBUG") >= before+3 })
	if n := failed("ERROR"); n != 2 {
		t.Fatalf("dial errors logged as errors = %d, want 2", n)
	}
}

// A handshake that ends after Destroy started must not add a client, because
// Destroy waits for the clients to go.
func TestHandshakeOnDestroyedServer(t *testing.T) {
	s := newCCTestServer(&ccFakeVM{uuid: ccTestUUID})
	atomic.StoreUint64(&s.isdestroyed, 1)

	serverConn, peer := net.Pipe()
	t.Cleanup(func() { serverConn.Close(); peer.Close() })

	go func() {
		io.WriteString(peer, "RON")
		io.ReadFull(peer, make([]byte, 3))
		m := clientHello(ccTestUUID)
		gob.NewEncoder(peer).Encode(&m)
		io.Copy(io.Discard, peer)
	}()

	if _, err := s.handshake(serverConn, ""); err == nil {
		t.Fatal("handshake on a destroyed server succeeded")
	}
	if s.HasClient(ccTestUUID) {
		t.Fatal("destroyed server has a new client")
	}
}

type lockedBuffer struct {
	sync.Mutex
	bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.Lock()
	defer b.Unlock()
	return b.Buffer.Write(p)
}

func (b *lockedBuffer) String() string {
	b.Lock()
	defer b.Unlock()
	return b.Buffer.String()
}

// A client that connects and leaves before it sends anything is not an error.
func TestHandshakeEOFIsNotLogged(t *testing.T) {
	var buf lockedBuffer
	log.AddLogger("ron-test", &buf, log.ERROR, false)
	t.Cleanup(func() { log.DelLogger("ron-test") })

	s := newSessionServer(t)
	path := filepath.Join(socketDir(t), "cc")
	if err := s.ListenUnix(path, ""); err != nil {
		t.Fatalf("ListenUnix: %v", err)
	}

	conn, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()

	// give the handshake goroutine time to see the EOF
	time.Sleep(300 * time.Millisecond)
	if out := buf.String(); strings.Contains(out, "handshake failed") {
		t.Fatalf("server logged an error for a client that left: %q", out)
	}
}

// A peer that sends its hello and then stops reading must not hold the
// handshake for longer than the handshake limit, not the longer send limit.
func TestHandshakeSendUsesHandshakeLimit(t *testing.T) {
	s := newCCTestServer(&ccFakeVM{uuid: ccTestUUID})
	s.handshakeTimeout = 100 * time.Millisecond

	serverConn, peer := net.Pipe()
	t.Cleanup(func() { serverConn.Close(); peer.Close() })

	go func() {
		io.WriteString(peer, "RON")
		io.ReadFull(peer, make([]byte, 3))
		m := clientHello(ccTestUUID)
		gob.NewEncoder(peer).Encode(&m)
		// never read the reply
	}()

	done := make(chan error, 1)
	go func() {
		_, err := s.handshake(serverConn, "")
		done <- err
	}()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("handshake with a peer that does not read succeeded")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("handshake did not stop at the handshake limit")
	}
}

// listenSerial returns a unix listener at path. Its accepted connections arrive
// on the returned channel.
func listenSerial(t *testing.T, path string) <-chan net.Conn {
	t.Helper()

	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}

	accepted := make(chan net.Conn, 4)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { conn.Close() })
			accepted <- conn
		}
	}()
	t.Cleanup(func() { ln.Close() })

	return accepted
}

// A monitor that passed its destroyed check must not dial after Destroy closed
// the connections.
func TestDialSerialDoesNotDialAfterDestroy(t *testing.T) {
	// The test must take connsLock after the monitor checked and before it
	// dials. It cannot make sure of this, so it tries again if the monitor was
	// first.
	for try := 0; try < 50; try++ {
		if destroyBetweenCheckAndDial(t) {
			return
		}
	}
	t.Skip("the monitor dialed first in every try")
}

// destroyBetweenCheckAndDial runs the test of
// TestDialSerialDoesNotDialAfterDestroy once. It returns false if the monitor
// dialed before the test could set the destroyed flag.
func destroyBetweenCheckAndDial(t *testing.T) bool {
	vm := &ccFakeVM{uuid: ccTestUUID}
	s := newSessionServer(t, vm)
	s.redialDelay = 20 * time.Millisecond
	path := filepath.Join(socketDir(t), "serial")
	accepted := listenSerial(t, path)
	t.Cleanup(func() { s.UnregisterVM(vm) })

	// the monitor waits for clientLock while it holds connsLock
	s.clientLock.Lock()
	if err := s.DialSerial(path, ccTestUUID); err != nil {
		t.Fatalf("DialSerial: %v", err)
	}
	for s.connsLock.TryLock() {
		s.connsLock.Unlock()
		time.Sleep(time.Millisecond)
	}
	s.clientLock.Unlock()

	for !s.connsLock.TryLock() {
	}
	_, dialed := s.conns[path]
	atomic.StoreUint64(&s.isdestroyed, 1)
	if dialed {
		// what Destroy does
		for _, c := range s.conns {
			c.Close()
		}
	}
	s.connsLock.Unlock()

	polltest.Until(t, "the monitor to stop", func() bool {
		s.connsLock.Lock()
		defer s.connsLock.Unlock()
		return len(s.serials) == 0
	})

	if dialed {
		return false
	}

	select {
	case <-accepted:
		t.Fatal("the monitor dialed after Destroy")
	case <-time.After(100 * time.Millisecond):
	}

	return true
}

// A client that is too old ends the monitor, and its connection must close.
func TestDialSerialClosesConnOfOldClient(t *testing.T) {
	vm := &ccFakeVM{uuid: ccTestUUID}
	s := newSessionServer(t, vm)
	s.redialDelay = 20 * time.Millisecond
	path := filepath.Join(socketDir(t), "serial")
	accepted := listenSerial(t, path)

	if err := s.DialSerial(path, ccTestUUID); err != nil {
		t.Fatalf("DialSerial: %v", err)
	}

	m := clientHello(ccTestUUID)
	m.Version = ""
	p := startPeer(t, <-accepted, "", m)

	polltest.Until(t, "the monitor to stop", func() bool {
		s.connsLock.Lock()
		defer s.connsLock.Unlock()
		return len(s.serials) == 0
	})

	s.connsLock.Lock()
	_, open := s.conns[path]
	s.connsLock.Unlock()
	if open {
		t.Fatal("the connection of the old client is still in the server")
	}

	select {
	case <-p.done:
	case <-time.After(5 * time.Second):
		t.Fatal("the server did not close the connection of the old client")
	}
}

// A mangled UUID and the UUID it maps to are the same client, on a listener and
// on the serial port of the VM.
func TestHandshakeMangledDuplicate(t *testing.T) {
	for name, expectedUUID := range map[string]string{"listener": "", "serial": ccTestUUID} {
		for _, uuid := range []string{ccTestUUID, unmangle(ccTestUUID)} {
			t.Run(name+" "+uuid, func(t *testing.T) {
				s := newCCTestServer(&ccFakeVM{uuid: ccTestUUID})

				first, _, err := handshakePipe(t, s, "", clientHello(uuid), "")
				if err != nil {
					t.Fatalf("first handshake: %v", err)
				}

				_, _, err = handshakePipe(t, s, "", clientHello(unmangle(ccTestUUID)), expectedUUID)
				if err == nil || !strings.Contains(err.Error(), "already exists") {
					t.Fatalf("second handshake error = %v, want already exists", err)
				}

				s.clientLock.Lock()
				got := s.clients[ccTestUUID]
				s.clientLock.Unlock()
				if got != first {
					t.Fatal("the first client is no longer registered")
				}
			})
		}
	}
}

// A VM killed and started again gets a new serial monitor. The old one, if it
// was waiting to retry a handshake, must not dial the new QEMU and close the
// connection of the new monitor.
func TestDialSerialReplacesOldMonitor(t *testing.T) {
	vm := &ccFakeVM{uuid: ccTestUUID}
	s := newSessionServer(t, vm)
	// the new monitor redials after the test closes the serial port, until
	// the VM goes
	s.redialDelay = 20 * time.Millisecond
	t.Cleanup(func() { s.UnregisterVM(vm) })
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

// flakyFails is the number of Accept calls of a flakyListener that fail before
// the good one.
const flakyFails = 7

// flakyListener is a net.Listener whose first flakyFails Accept calls fail. The
// next one returns conn, the next one fails, and each later one blocks until
// Close.
type flakyListener struct {
	conn    net.Conn
	accepts []time.Time // the start of each Accept, read it after serve returns
	closed  chan struct{}
	once    sync.Once
}

func (l *flakyListener) Accept() (net.Conn, error) {
	l.accepts = append(l.accepts, time.Now())
	switch n := len(l.accepts); {
	case n == flakyFails+1:
		return l.conn, nil
	case n <= flakyFails+2:
		return nil, errors.New("too many open files")
	}

	<-l.closed
	return nil, &net.OpError{Op: "accept", Net: "tcp", Err: net.ErrClosed}
}

func (l *flakyListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *flakyListener) Addr() net.Addr { return &net.TCPAddr{} }

func TestIntervalDefaults(t *testing.T) {
	s := &Server{}

	for name, tc := range map[string]struct{ got, want time.Duration }{
		"redialInterval":      {s.redialInterval(), CLIENT_RECONNECT_RATE * time.Second},
		"heartbeatInterval":   {s.heartbeatInterval(), HEARTBEAT_RATE * time.Second},
		"handshakeReadLimit":  {s.handshakeReadLimit(), CLIENT_EXPIRED * time.Second},
		"handshakeWriteLimit": {s.handshakeWriteLimit(), HEARTBEAT_RATE * time.Second},
	} {
		if tc.got != tc.want {
			t.Errorf("%v() = %v, want %v", name, tc.got, tc.want)
		}
	}
}

// The wait between two tries of Accept doubles up to one second.
func TestNextAcceptDelay(t *testing.T) {
	for last, want := range map[time.Duration]time.Duration{
		0:                      5 * time.Millisecond,
		5 * time.Millisecond:   10 * time.Millisecond,
		640 * time.Millisecond: time.Second,
		time.Second:            time.Second,
	} {
		if got := nextAcceptDelay(last); got != want {
			t.Errorf("nextAcceptDelay(%v) = %v, want %v", last, got, want)
		}
	}
}

// Bug: one failed Accept stopped the listener, and no later guest could connect.
func TestServeRetriesAccept(t *testing.T) {
	s := newSessionServer(t, newSessionVM(sessionUUID))

	serverConn, clientConn := net.Pipe()
	t.Cleanup(func() { serverConn.Close() })
	ln := &flakyListener{conn: serverConn, closed: make(chan struct{})}
	t.Cleanup(func() { ln.Close() })

	served := make(chan struct{})
	go func() {
		defer close(served)
		s.serve("flaky", "", ln)
	}()

	startPeer(t, clientConn, "", clientHello(sessionUUID)).waitReply(t)

	ln.Close()
	select {
	case <-served:
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not return after the listener closed")
	}

	if len(ln.accepts) != flakyFails+3 {
		t.Fatalf("got %v Accept calls, want %v", len(ln.accepts), flakyFails+3)
	}
	delay := 5 * time.Millisecond
	for i := range flakyFails {
		if got := ln.accepts[i+1].Sub(ln.accepts[i]); got < delay {
			t.Errorf("retry %v came after %v, want %v or more", i+1, got, delay)
		}
		delay *= 2
	}
	// a good Accept resets the delay, which is 640ms here without the reset
	if got := ln.accepts[flakyFails+2].Sub(ln.accepts[flakyFails+1]); got >= delay {
		t.Errorf("the retry after a good Accept came after %v, want less than %v", got, delay)
	}
}

func TestListenErrors(t *testing.T) {
	s := newSessionServer(t)

	ln, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	if err := s.Listen(ln.Addr().(*net.TCPAddr).Port); !errors.Is(err, syscall.EADDRINUSE) {
		t.Errorf("Listen on a port in use: error = %v, want %v", err, syscall.EADDRINUSE)
	}
	if err := s.ListenUnix(filepath.Join(socketDir(t), "missing", "cc"), ""); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("ListenUnix in a missing folder: error = %v, want %v", err, os.ErrNotExist)
	}

	s.listenersLock.Lock()
	defer s.listenersLock.Unlock()
	if len(s.listeners) != 0 {
		t.Errorf("listeners = %v, want none", s.listeners)
	}

	file := writeStaged(t, t.TempDir(), "file", "data")
	if _, err := NewServer(file, "", nil); !errors.Is(err, syscall.ENOTDIR) {
		t.Errorf("NewServer with a file as the folder: error = %v, want %v", err, syscall.ENOTDIR)
	}
}
