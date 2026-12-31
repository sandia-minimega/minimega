// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

//go:build unix

package minitunnel

import (
	"net"
	"syscall"
	"testing"
	"time"
)

// A connection with a large send buffer that sends slowly looks stalled, see
// writeBuffer.
func TestTunnelWriteBuffer(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	conns := make(chan *net.TCPConn, 1)
	p := newPeer(t, func(string) (net.Conn, error) {
		conn, err := net.Dial("tcp", l.Addr().String())
		if err == nil {
			conns <- conn.(*net.TCPConn)
		}
		return conn, err
	})

	p.send(tunnelMessage{Type: CONNECT, TID: 1, Host: "h", Port: 80})
	p.send(tunnelMessage{Type: DATA, TID: 1, Data: []byte("x")})
	dest, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer dest.Close()
	dest.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := dest.Read(make([]byte, 1)); err != nil {
		t.Fatal(err)
	}

	raw, err := (<-conns).SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var size int
	raw.Control(func(fd uintptr) { size, err = syscall.GetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_SNDBUF) })
	if err != nil || size != writeBuffer && size != 2*writeBuffer { // Linux doubles it
		t.Errorf("send buffer = %v, %v, want %v", size, err, writeBuffer)
	}
}
