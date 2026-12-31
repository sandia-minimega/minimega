package main

import (
	"bytes"
	"errors"
	"io"
	"math"
	"net"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"go.uber.org/goleak"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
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
	setVar(t, &dialLimit, 2)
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

// Bug: an IPv6 address without brackets failed with "too many colons in address".
func TestDialParentAddress(t *testing.T) {
	setVar(t, f_family, "tcp")
	setVar(t, f_port, 9002)
	setVar(t, &dialLimit, 1)

	for parent, want := range map[string]string{
		"::1":           "[::1]:9002",
		"[::1]":         "[::1]:9002",
		"fe80::1%eth0":  "[fe80::1%eth0]:9002",
		"10.0.0.1":      "10.0.0.1:9002",
		"head.example":  "head.example:9002",
		"head.example:": "head.example::9002", // not an address, the dial fails
	} {
		setVar(t, f_parent, parent)
		var got string
		setVar(t, &netDial, func(_, addr string) (net.Conn, error) {
			got = addr
			return nil, io.EOF
		})
		dial()
		if got != want {
			t.Errorf("-parent %v dials %q, want %q", parent, got, want)
		}
	}
}

// Bug: the agent ended after 480 tries, and nothing starts it again in many guests.
// It must go on, at a slower rate, and without a log line for each try.
func TestDialHasNoLimit(t *testing.T) {
	setVar(t, f_family, "tcp")
	setVar(t, f_parent, "h")
	setVar(t, &Retries, 3)
	setVar(t, &RetryInterval, time.Microsecond)
	setVar(t, &longRetryInterval, time.Millisecond)
	var logs safeBuffer
	log.AddLogger("test-dial", &logs, log.ERROR, false)
	defer log.DelLogger("test-dial")
	t.Cleanup(func() {
		setEncoder(nil)
		client.conn, client.dec = nil, nil
	})

	const failures = 130
	tries := 0
	setVar(t, &netDial, func(string, string) (net.Conn, error) {
		if tries++; tries <= failures {
			return nil, errors.New("no server")
		}
		conn, server := net.Pipe()
		go func() {
			io.CopyN(server, server, 3)
			server.Close()
		}()
		return conn, nil
	})

	start := time.Now()
	if err := dial(); err != nil {
		t.Fatalf("dial = %v after %d tries", err, tries)
	}
	client.conn.Close()
	if d, want := time.Since(start), (failures-3)*time.Millisecond; d < want {
		t.Errorf("%d tries took %v, want the longer wait after 3 tries, at least %v", tries, d, want)
	}

	var logged []string
	for _, line := range strings.Split(logs.String(), "\n") {
		if _, try, ok := strings.Cut(line, "no server, try = "); ok {
			logged = append(logged, try)
		}
	}
	if diff := cmp.Diff([]string{"1", "2", "3", "63", "123"}, logged); diff != "" {
		t.Errorf("logged tries (-want +got):\n%s", diff)
	}
}

// Bug: dial kept the client lock while it waited for a server, so each "-tag" of
// the guest stayed open until then.
func TestDialReleasesLockDuringWait(t *testing.T) {
	setVar(t, f_family, "tcp")
	setVar(t, f_parent, "h")
	setVar(t, &Retries, math.MaxInt)
	setVar(t, &RetryInterval, time.Millisecond)
	setVar(t, &client.Tags, map[string]string{})

	var stop atomic.Bool
	setVar(t, &netDial, func(string, string) (net.Conn, error) {
		if stop.Load() {
			runtime.Goexit()
		}
		return nil, errors.New("no server")
	})
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		dial()
	}()
	t.Cleanup(func() {
		stop.Store(true)
		<-ended
	})

	polltest.Within(t, "the tag", func() { addTag("k", "v") })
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
