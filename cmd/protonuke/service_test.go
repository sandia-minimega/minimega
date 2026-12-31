// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/internal/testenv"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// polltestLong is the wait for events that a slow machine brings about slowly.
const polltestLong = 30 * time.Second

type service func(ctx context.Context, protocol string)

// start runs a client or a server. It returns a function that stops it and
// waits for its end, which also runs when the test ends.
func start(t *testing.T, s service) func() {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		s(ctx, "tcp")
	}()

	stop := func() {
		t.Helper()
		cancel()
		polltest.Within(t, "the stop of the service", func() { <-done })
	}
	t.Cleanup(stop)

	return stop
}

// targets sets the hosts of the clients.
func targets(t *testing.T, names ...string) {
	t.Helper()

	set(t, &keys, names)
	set(t, &hosts, make(map[string]string))
	for _, name := range names {
		hosts[name] = name
	}
}

// startServer runs a server on a free port of the loopback interface and
// returns the port and the function that stops it.
func startServer(t *testing.T, s service) (port string, stop func()) {
	t.Helper()

	addrs := make(chan net.Addr, 1)
	set(t, &listen, func(string, string) (net.Listener, error) {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err == nil {
			addrs <- l.Addr()
		}
		return l, err
	})
	set(t, &listenPacket, func(string, string) (net.PacketConn, error) {
		c, err := net.ListenPacket("udp", "127.0.0.1:0")
		if err == nil {
			addrs <- c.LocalAddr()
		}
		return c, err
	})

	stop = start(t, s)

	select {
	case addr := <-addrs:
		_, port, _ = net.SplitHostPort(addr.String())
	case <-time.After(10 * time.Second):
		t.Fatal("the server does not listen")
	}

	return port, stop
}

var freePorts atomic.Int32

// freePort returns a port for a server that cannot listen on port 0. It is
// below the ephemeral range and depends on the pid, so that another process is
// unlikely to take it before the server listens.
func freePort(t *testing.T) int {
	t.Helper()

	for range 100 {
		port := 20000 + 100*(os.Getpid()%100) + int(freePorts.Add(1)%100)
		if l, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port))); err == nil {
			l.Close()
			return port
		}
	}
	t.Fatal("no free port")

	return 0
}

// startFTPServer is startServer for the FTP library, which cannot listen on
// port 0.
func startFTPServer(t *testing.T, s service) (stop func()) {
	t.Helper()

	return startFTPServerOn(t, s, "127.0.0.1")
}

func startFTPServerOn(t *testing.T, s service, host string) (stop func()) {
	t.Helper()

	set(t, &ftpHost, host)
	set(t, &ftpPort, freePort(t))
	stop = start(t, s)
	dialUp(t, strconv.Itoa(ftpPort))

	return stop
}

// dialUp waits until a server accepts a connection on port, and closes it.
func dialUp(t *testing.T, port string) {
	t.Helper()

	polltest.UntilWithin(t, "the server listens", 10*time.Second, func() bool {
		c, err := net.Dial("tcp", "127.0.0.1:"+port)
		if err == nil {
			c.Close()
		}
		return err == nil
	})
}

// closedPort waits until port refuses a connection.
func closedPort(t *testing.T, port string) {
	t.Helper()

	polltest.Until(t, "the port is closed", func() bool {
		c, err := net.Dial("tcp", "127.0.0.1:"+port)
		if err == nil {
			c.Close()
		}
		return err != nil
	})
}

// logOutput returns the log of all levels from now to the end of the test.
func logOutput(t *testing.T) *syncBuffer {
	t.Helper()

	out := new(syncBuffer)
	log.AddLogger("test", out, log.DEBUG, false)
	t.Cleanup(func() { log.DelLogger("test") })

	return out
}

// waitLog waits until out has each text.
func waitLog(t *testing.T, out *syncBuffer, texts ...string) {
	t.Helper()

	for _, text := range texts {
		polltest.UntilWithin(t, "the log has "+strconv.Quote(text), polltestLong, func() bool {
			return strings.Contains(out.String(), text)
		})
	}
}

// requireIPv6 skips the test on a host without ::1.
func requireIPv6(t *testing.T) {
	t.Helper()

	l, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		testenv.Skipf(t, "no IPv6 loopback: %v", err)
	}
	l.Close()
}

// No service had a stop. Each server must give its port back, and close the
// connections of its clients. goleak checks the goroutines.
func TestServersStop(t *testing.T) {
	for name, s := range map[string]service{
		"http":  httpServer,
		"https": httpTLSServer,
		"irc":   ircServer,
		"smtp":  smtpServer,
		"ssh":   sshServer,
	} {
		t.Run(name, func(t *testing.T) {
			port, stop := startServer(t, s)

			// a client that sends nothing
			conn, err := net.Dial("tcp", "127.0.0.1:"+port)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()

			stop()

			conn.SetReadDeadline(time.Now().Add(5 * time.Second))
			for {
				_, err = conn.Read(make([]byte, 512))
				if err != nil {
					break
				}
			}
			if e, ok := err.(net.Error); ok && e.Timeout() {
				t.Error("the connection is still open")
			}
			closedPort(t, port)
		})
	}

	t.Run("dns", func(t *testing.T) {
		port, stop := startServer(t, dnsServer)
		stop()

		// the close of the socket can end after the server
		polltest.Until(t, "the port is free", func() bool {
			c, err := net.ListenPacket("udp", "127.0.0.1:"+port)
			if err == nil {
				c.Close()
			}
			return err == nil
		})
	})

	for _, host := range []string{"127.0.0.1", ""} {
		t.Run("ftp_"+host, func(t *testing.T) {
			stop := startFTPServerOn(t, ftpServer, host)
			stop()

			closedPort(t, strconv.Itoa(ftpPort))
		})
	}

	// in some of the runs, the stop comes before the server listens
	t.Run("ftps at its start", func(t *testing.T) {
		t.Setenv("TMPDIR", t.TempDir())
		set(t, &ftpHost, "127.0.0.1")
		set(t, &ftpPort, freePort(t))
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		for range 40 {
			polltest.Within(t, "the end of the server", func() { ftpsServer(ctx, "tcp") })
		}
	})
}

// countedListener counts the connections that it accepted and that are open.
type countedListener struct {
	net.Listener
	accepted, open atomic.Int32
	conns          sync.Map // the open connections
}

type countedConn struct {
	net.Conn
	l    *countedListener
	once sync.Once
}

func (l *countedListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	conn := &countedConn{Conn: c, l: l}
	l.accepted.Add(1)
	l.open.Add(1)
	l.conns.Store(conn, nil)
	return conn, nil
}

func (c *countedConn) Close() error {
	c.once.Do(func() {
		c.l.conns.Delete(c)
		c.l.open.Add(-1)
	})
	return c.Conn.Close()
}

// closeConns closes the open connections.
func (l *countedListener) closeConns() {
	l.conns.Range(func(c, _ any) bool {
		c.(net.Conn).Close()
		return true
	})
}

// startCounted is startServer with a listener that counts its connections.
func startCounted(t *testing.T, s service) (port string, l *countedListener) {
	t.Helper()

	tcp, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	l = &countedListener{Listener: tcp}
	listening := make(chan struct{})
	set(t, &listen, func(string, string) (net.Listener, error) {
		close(listening)
		return l, nil
	})
	start(t, s)
	<-listening

	return strconv.Itoa(tcp.Addr().(*net.TCPAddr).Port), l
}

// silentServer accepts connections and sends nothing.
func silentServer(t *testing.T) (port string, l *countedListener) {
	t.Helper()

	return startCounted(t, func(ctx context.Context, _ string) {
		l, _ := listen("tcp", "")
		serveConns(ctx, l, func(c net.Conn) { io.Copy(io.Discard, c) })
	})
}

// tcpClients returns the clients that can stop at any time, and makes port of
// the loopback interface their target.
func tcpClients(t *testing.T, port string) map[string]service {
	t.Helper()

	set(t, &smtpPort, ":"+port)
	set(t, &PORT, ":"+port)
	set(t, f_ircport, port)

	return map[string]service{
		"http":  httpClient,
		"https": httpTLSClient,
		"irc":   ircClient,
		"smtp":  smtpClient,
		"ssh":   sshClient,
	}
}

// startClient starts a client of tcpClients.
func startClient(t *testing.T, name string, s service, port string) (stop func()) {
	t.Helper()

	host := "127.0.0.1"
	if name == "http" || name == "https" {
		host += ":" + port
	}
	targets(t, host)

	return start(t, s)
}

// A client must stop also when it waits for a server that sends nothing.
func TestClientsStop(t *testing.T) {
	port, l := silentServer(t)
	for name, s := range tcpClients(t, port) {
		t.Run(name, func(t *testing.T) {
			stop := startClient(t, name, s, port)
			polltest.Until(t, "the client connects", func() bool { return l.open.Load() > 0 })
			stop()
			polltest.Until(t, "the client closes its connections", func() bool { return l.open.Load() == 0 })
		})
	}
}

// A server that accepts a connection and sends nothing stopped a client
// forever. The library of the IRC client has its own timeout.
func TestClientsIdle(t *testing.T) {
	set(t, &idleTimeout, 10*time.Millisecond)

	port, l := silentServer(t)
	for name, s := range tcpClients(t, port) {
		if name == "irc" {
			continue
		}
		t.Run(name, func(t *testing.T) {
			before := l.accepted.Load()
			startClient(t, name, s, port)
			polltest.Until(t, "the client connects again", func() bool { return l.accepted.Load() >= before+3 })
		})
	}
}

// failListener fails the first 3 calls of Accept.
type failListener struct {
	net.Listener
	calls atomic.Int32
}

func (l *failListener) Accept() (net.Conn, error) {
	if l.calls.Add(1) <= 3 {
		return nil, errors.New("too many open files")
	}
	return l.Listener.Accept()
}

// An error that is not the stop must not end a server. The server waits before it
// tries again.
func TestServeConnsAcceptError(t *testing.T) {
	out := logOutput(t)
	before := time.Now()
	port, _ := startServer(t, func(ctx context.Context, _ string) {
		l, _ := listen("tcp", "")
		serveConns(ctx, &failListener{Listener: l}, func(c net.Conn) { fmt.Fprint(c, "hello") })
	})

	conn, err := net.Dial("tcp", "127.0.0.1:"+port)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if b, err := io.ReadAll(conn); err != nil || string(b) != "hello" {
		t.Errorf("the server sends %q, %v", b, err)
	}
	if d := time.Since(before); d < 300*time.Millisecond {
		t.Errorf("the server accepts after 3 errors in %v", d)
	}
	waitLog(t, out, "too many open files")
}

// A server ends after the work for its last client.
func TestServeConnsWaits(t *testing.T) {
	var ended atomic.Bool
	port, stop := startServer(t, func(ctx context.Context, _ string) {
		l, _ := listen("tcp", "")
		serveConns(ctx, l, func(c net.Conn) {
			fmt.Fprint(c, "x")
			io.Copy(io.Discard, c)
			time.Sleep(50 * time.Millisecond)
			ended.Store(true)
		})
	})

	conn, err := net.Dial("tcp", "127.0.0.1:"+port)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Read(make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	stop()
	if !ended.Load() {
		t.Error("the server ends before the work for its client")
	}
}

// A write to a server that does not read never ended.
func TestIdleConnWrite(t *testing.T) {
	conn, peer := net.Pipe()
	defer conn.Close()
	defer peer.Close()

	polltest.Within(t, "the write", func() {
		if _, err := (idleConn{conn, 10 * time.Millisecond}).Write([]byte("x")); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Errorf("error = %v, want a timeout", err)
		}
	})
}

// A client goes on after a server that refuses the connection.
func TestClientsRefused(t *testing.T) {
	set(t, &ircWait, time.Millisecond)
	set(t, &ftpPort, freePort(t))

	port := strconv.Itoa(ftpPort)
	clients := tcpClients(t, port)
	clients["ftp"] = ftpClient
	for name, s := range clients {
		t.Run(name, func(t *testing.T) {
			out := logOutput(t)
			startClient(t, name, s, port)
			polltest.UntilWithin(t, "the client tries again", polltestLong, func() bool {
				return strings.Count(out.String(), "connection refused") >= 3
			})
		})
	}
}

// Each client puts an IPv6 address in brackets.
func TestClientsIPv6(t *testing.T) {
	requireIPv6(t)

	l, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Fatal(err)
	}
	counted := &countedListener{Listener: l}
	set(t, &listen, func(string, string) (net.Listener, error) { return counted, nil })
	start(t, func(ctx context.Context, _ string) {
		serveConns(ctx, counted, func(c net.Conn) { io.Copy(io.Discard, c) })
	})

	port := strconv.Itoa(l.Addr().(*net.TCPAddr).Port)
	for name, s := range tcpClients(t, port) {
		if name == "http" || name == "https" {
			continue // the port is a part of their host
		}
		t.Run(name, func(t *testing.T) {
			before := counted.accepted.Load()
			targets(t, "::1")
			start(t, s)
			polltest.Until(t, "the client connects", func() bool { return counted.accepted.Load() > before })
		})
	}
}
