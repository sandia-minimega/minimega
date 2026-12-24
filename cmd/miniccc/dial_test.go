package main

import (
	"bytes"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"go.uber.org/goleak"
)

// After a timeout the worker must still be able to finish.
func TestTimeoutDoesNotLeakWorker(t *testing.T) {
	// goroutines of earlier tests do not count
	others := goleak.IgnoreCurrent()
	release := make(chan struct{})

	err := timeout(10*time.Millisecond, func() error {
		<-release
		return nil
	})
	if !errors.Is(err, errTimeout) {
		t.Fatalf("unexpected error: %v", err)
	}

	close(release)

	goleak.VerifyNone(t, others)
}

type fakeConn struct{ closed chan struct{} }

func (fakeConn) Read([]byte) (int, error)    { return 0, io.EOF }
func (fakeConn) Write(p []byte) (int, error) { return len(p), nil }
func (c fakeConn) Close() error              { close(c.closed); return nil }

// A connection that arrives after the timeout has no owner, so dialWithin
// must close it. An open serial device is busy for the next try.
func TestDialWithinClosesLateConn(t *testing.T) {
	conn := fakeConn{make(chan struct{})}
	release := make(chan struct{})

	got, err := dialWithin(10*time.Millisecond, func() (io.ReadWriteCloser, error) {
		<-release
		return conn, nil
	})
	if !errors.Is(err, errTimeout) || got != nil {
		t.Fatalf("got %v, %v", got, err)
	}

	close(release)

	select {
	case <-conn.closed:
	case <-time.After(time.Second):
		t.Fatal("late connection not closed")
	}
}

func TestDialWithinReturnsConn(t *testing.T) {
	conn := fakeConn{make(chan struct{})}

	got, err := dialWithin(time.Second, func() (io.ReadWriteCloser, error) { return conn, nil })
	if err != nil || got != conn {
		t.Fatalf("got %v, %v", got, err)
	}

	want := errors.New("no device")
	if _, err := dialWithin(time.Second, func() (io.ReadWriteCloser, error) { return nil, want }); err != want {
		t.Fatalf("got %v", err)
	}
}

// A server that closes right after the dial must not get an instant redial.
func TestBackoffIfRejected(t *testing.T) {
	old := reconnectBackoff
	reconnectBackoff = 100 * time.Millisecond
	defer func() { reconnectBackoff = old }()

	start := time.Now()
	backoffIfRejected(true)
	if d := time.Since(start); d > 50*time.Millisecond {
		t.Fatalf("waited %v after an ack", d)
	}

	start = time.Now()
	backoffIfRejected(false)
	if d := time.Since(start); d < 100*time.Millisecond {
		t.Fatalf("waited only %v without an ack", d)
	}
}

// waitToRedial ends the session before it waits, so the heartbeat of the
// session cannot send on the failed connection during the wait. After an ack,
// it still waits before the redial.
func TestWaitToRedialEndsSessionFirst(t *testing.T) {
	old := reconnectWait
	reconnectWait = 300 * time.Millisecond
	defer func() { reconnectWait = old }()

	s := newSession(nil)
	returned := make(chan struct{})
	go func() {
		waitToRedial(s, true)
		close(returned)
	}()

	select {
	case <-s.done:
	case <-time.After(100 * time.Millisecond):
		t.Fatal("the session did not end before the wait")
	}

	select {
	case <-returned:
		t.Fatal("waitToRedial did not wait after an ack")
	case <-time.After(100 * time.Millisecond):
	}

	<-returned
}

// A server that does not read must not block the magic bytes forever.
func TestExchangeMagicServerDoesNotRead(t *testing.T) {
	server, conn := net.Pipe()
	defer server.Close()
	defer conn.Close()

	res := make(chan error, 1)
	go func() { res <- exchangeMagic(conn, 50*time.Millisecond) }()

	select {
	case err := <-res:
		if !errors.Is(err, errTimeout) {
			t.Fatalf("unexpected error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("exchangeMagic did not give up")
	}
}

func TestExchangeMagic(t *testing.T) {
	server, conn := net.Pipe()
	defer server.Close()
	defer conn.Close()

	// the server reads the magic bytes and answers with noise before its own
	go func() {
		var buf [3]byte
		io.ReadFull(server, buf[:])
		io.WriteString(server, "xR"+string(buf[:]))
	}()

	if err := exchangeMagic(conn, 3*time.Second); err != nil {
		t.Fatal(err)
	}
}

func TestExchangeMagicErrors(t *testing.T) {
	server, conn := net.Pipe()
	conn.Close()

	err := exchangeMagic(conn, 3*time.Second)
	if err == nil || !strings.Contains(err.Error(), "writing magic bytes") {
		t.Fatalf("write to a closed connection: %v", err)
	}

	server, conn = net.Pipe()
	defer conn.Close()
	go func() {
		var buf [3]byte
		io.ReadFull(server, buf[:])
		server.Close()
	}()

	err = exchangeMagic(conn, 3*time.Second)
	if err == nil || !strings.Contains(err.Error(), "reading magic bytes") {
		t.Fatalf("server closed after the magic bytes: %v", err)
	}
}

// dial tries again after an error, and closes the connection of a server that
// does not answer the magic bytes.
func TestDialTCPRetries(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	served := make(chan error, 1)
	go func() {
		first, err := l.Accept()
		if err != nil {
			served <- err
			return
		}
		io.WriteString(first, "no")
		first.(*net.TCPConn).CloseWrite()
		_, err = io.Copy(io.Discard, first) // until the client closes it
		first.Close()
		second, err2 := l.Accept()
		if err := errors.Join(err, err2); err != nil {
			served <- err
			return
		}
		io.CopyN(second, second, 3)
		served <- second.Close()
	}()

	setVar(t, f_family, "tcp")
	setVar(t, f_parent, "127.0.0.1")
	setVar(t, f_port, l.Addr().(*net.TCPAddr).Port)
	setVar(t, &RetryInterval, time.Millisecond)
	setVar(t, &Retries, 2)
	t.Cleanup(func() {
		setEncoder(nil)
		client.conn, client.dec = nil, nil
	})
	if err := dial(); err != nil {
		t.Fatal(err)
	}
	client.conn.Close()
	if err := <-served; err != nil {
		t.Error(err)
	}
}

func FuzzExchangeMagic(f *testing.F) {
	for _, s := range []string{"RON", "xRORON", "RO", ""} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		err := exchangeMagic(readWriter{bytes.NewReader(data), io.Discard}, 5*time.Second)
		if ok := bytes.Contains(data, []byte("RON")); (err == nil) != ok {
			t.Errorf("exchangeMagic(%q) = %v", data, err)
		}
	})
}

type readWriter struct {
	io.Reader
	io.Writer
}
