// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"
	"fmt"
	"net"
	"testing"
	"time"
)

func TestCommandSocketSkipsInvalidCommand(t *testing.T) {
	defer func() {
		dnsmasqData = &Dnsmasq{DHCP: map[string]*Dhcp{}, DNS: map[string][]string{}, RAD: map[string]bool{}}
	}()

	client, server := net.Pipe()
	done := make(chan struct{})
	go func() {
		commandSocketHandle(server)
		close(done)
	}()

	client.SetDeadline(time.Now().Add(5 * time.Second))

	// a command this minirouter does not know must not stop the ones after it
	for _, cmd := range []string{"dnsmasq flush", "no such command", `dnsmasq custom "x=1"`} {
		if _, err := fmt.Fprintln(client, cmd); err != nil {
			t.Fatalf("write %q: %v", cmd, err)
		}
	}
	client.Close()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("command socket handler blocked after an invalid command")
	}
	if len(dnsmasqData.Custom) != 1 || dnsmasqData.Custom[0] != "x=1" {
		t.Errorf("command after the invalid one not applied: %q", dnsmasqData.Custom)
	}
}

// fakeListener returns the queued Accept results in order.
type fakeListener struct {
	results chan acceptResult
}

type acceptResult struct {
	conn net.Conn
	err  error
}

func (f *fakeListener) Accept() (net.Conn, error) {
	r := <-f.results
	return r.conn, r.err
}
func (f *fakeListener) Close() error   { return nil }
func (f *fakeListener) Addr() net.Addr { return nil }

// A failed Accept must not crash the server or stop it serving later clients.
func TestCommandSocketServeAcceptError(t *testing.T) {
	l := &fakeListener{results: make(chan acceptResult, 3)}
	server, client := net.Pipe()
	l.results <- acceptResult{err: errors.New("accept: too many open files")}
	l.results <- acceptResult{conn: server}

	done := make(chan struct{})
	go func() {
		commandSocketServe(l)
		close(done)
	}()

	// net.Pipe writes block until the other end reads, so a completed write
	// shows the connection accepted after the error is being served.
	client.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := fmt.Fprintln(client, "no such command"); err != nil {
		t.Fatalf("connection after the accept error not served: %v", err)
	}
	client.Close()

	select {
	case <-done:
		t.Fatal("server stopped before its listener closed")
	default:
	}

	l.results <- acceptResult{err: net.ErrClosed}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("server did not stop on closed listener")
	}
}
