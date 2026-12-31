// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"context"
	"net"
	"sync"
	"time"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// listen and listenPacket open the server sockets. Tests replace them to get
// a free loopback port.
var (
	listen       = net.Listen
	listenPacket = net.ListenPacket
)

// dialer opens the connections of the HTTP, HTTPS, SMTP, and SSH clients. The
// DNS, FTP, and IRC libraries open their own.
var dialer = &net.Dialer{
	Timeout:   30 * time.Second,
	KeepAlive: 30 * time.Second,
}

// idleTimeout closes a connection of the HTTP, HTTPS, and SMTP clients when
// the server is silent for this long. It also limits an SSH login and write.
var idleTimeout = 2 * time.Minute

// idleConn is a connection whose reads and writes fail after timeout.
type idleConn struct {
	net.Conn
	timeout time.Duration
}

func (c idleConn) Read(p []byte) (int, error) {
	c.SetReadDeadline(time.Now().Add(c.timeout))

	return c.Conn.Read(p)
}

func (c idleConn) Write(p []byte) (int, error) {
	c.SetWriteDeadline(time.Now().Add(c.timeout))

	return c.Conn.Write(p)
}

// dial opens a client connection that fails once the server is silent for
// idle.
func dial(ctx context.Context, network, addr string, idle time.Duration) (net.Conn, error) {
	conn, err := dialer.DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}

	return idleConn{conn, idle}, nil
}

// sleep waits for d or until ctx is done, and returns false if ctx is done.
func sleep(ctx context.Context, d time.Duration) bool {
	if d > 0 {
		select {
		case <-ctx.Done():
		case <-time.After(d):
		}
	}

	return ctx.Err() == nil
}

// serveConns runs handle on its own goroutine for each connection of l. When
// ctx is done, it closes l and them, and returns after the last handle.
func serveConns(ctx context.Context, l net.Listener, handle func(net.Conn)) {
	defer context.AfterFunc(ctx, func() { l.Close() })()

	var conns sync.WaitGroup
	defer conns.Wait()

	for {
		conn, err := l.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			log.Errorln(err)
			sleep(ctx, 100*time.Millisecond)
			continue
		}

		conns.Add(1)
		go func() {
			defer conns.Done()
			defer conn.Close()
			defer context.AfterFunc(ctx, func() { conn.Close() })()

			handle(conn)
		}()
	}
}
