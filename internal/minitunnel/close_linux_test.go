// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package minitunnel

import (
	"net"
	"syscall"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
)

// silentPort returns a port on 127.0.0.1 that does not answer a new
// connection: its accept queue is full.
func silentPort(t *testing.T) int {
	t.Helper()

	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { syscall.Close(fd) })

	if err := syscall.Bind(fd, &syscall.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Listen(fd, 0); err != nil {
		t.Fatal(err)
	}
	sa, err := syscall.Getsockname(fd)
	if err != nil {
		t.Fatal(err)
	}
	addr := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: sa.(*syscall.SockaddrInet4).Port}

	for i := 0; i < 8; i++ {
		conn, err := net.DialTimeout("tcp", addr.String(), 50*time.Millisecond)
		if err != nil {
			return addr.Port
		}
		t.Cleanup(func() { conn.Close() })
	}
	t.Fatal("the accept queue does not fill")

	return 0
}

// Close must also end a mux that waits for a destination that does not answer.
func TestCloseEndsDial(t *testing.T) {
	port := silentPort(t)
	ignore := goleak.IgnoreCurrent()

	tun, r := startPolicyTunnel(t, Policy{})
	r.allow(t, tun, port)
	r.send(t, &tunnelMessage{Type: CONNECT, TID: 1, Host: "127.0.0.1", Port: port})
	polltest.Until(t, "the mux dials", func() bool {
		tun.chans.Lock()
		defer tun.chans.Unlock()
		return len(tun.chans.chans) == 1
	})

	tun.Close()
	goleak.VerifyNone(t, ignore)
}
