// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/terminal"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
)

// startSSH starts sshServer, and makes it the target of the client.
func startSSH(t *testing.T) *countedListener {
	t.Helper()

	port, l := startCounted(t, sshServer)
	set(t, &PORT, ":"+port)
	targets(t, "127.0.0.1")

	return l
}

// The client had no HostKeyCallback, so no connection worked. With one target,
// it must keep one connection.
func TestSSHClient(t *testing.T) {
	l := startSSH(t)
	before := sshReportBytes.Load()
	stop := start(t, sshClient)

	// a disconnect and a second connection each have a chance of 1 in 10 for each event
	var open int32
	polltest.UntilWithin(t, "the client connected 8 times", polltestLong, func() bool {
		open = max(open, l.open.Load())
		return l.accepted.Load() >= 8
	})
	stop()

	if open != 1 {
		t.Errorf("%v connections at the same time, want 1", open)
	}
	if sshReportBytes.Load() == before {
		t.Error("no bytes in the report")
	}
	polltest.Until(t, "the connections end", func() bool { return l.open.Load() == 0 })
}

// connectSSH opens one connection of the client.
func connectSSH(t *testing.T) (ctx context.Context) {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		for len(sshConns) > 0 {
			sshClientDisconnect(0)
		}
	})
	sshClientConnect(ctx, "127.0.0.1", "tcp")

	return ctx
}

// The client kept a connection that the server closed.
func TestSSHClientDropsDeadConn(t *testing.T) {
	l := startSSH(t)
	ctx := connectSSH(t)
	if len(sshConns) != 1 {
		t.Fatal("no connection")
	}

	l.closeConns()
	// before the client sees the end, a write succeeds and waits 1 s for its echo
	sshConns[0].Client.Wait()
	sshClientActivity(ctx, 0)
	if len(sshConns) != 0 {
		t.Error("the client keeps the connection")
	}
}

// The client drops a connection when the server does not read.
func TestSSHClientDropsBlockedConn(t *testing.T) {
	startSSH(t)
	ctx := connectSSH(t)
	if len(sshConns) != 1 {
		t.Fatal("no connection")
	}

	conn, peer := net.Pipe()
	defer peer.Close()
	defer sshConns[0].conn.Close()
	sshConns[0].conn, sshConns[0].Stdin = conn, conn
	set(t, &idleTimeout, 10*time.Millisecond)

	polltest.Within(t, "the write", func() { sshClientActivity(ctx, 0) })
	if len(sshConns) != 0 {
		t.Error("the client keeps the connection")
	}
}

// The client kept the connection to a server that refuses the session.
func TestSSHClientNoSession(t *testing.T) {
	key, err := ssh.ParsePrivateKey([]byte(id_rsa))
	if err != nil {
		t.Fatal(err)
	}
	config := &ssh.ServerConfig{NoClientAuth: true}
	config.AddHostKey(key)

	refused := make(chan struct{}, 1)
	port, l := startCounted(t, func(ctx context.Context, _ string) {
		l, _ := listen("tcp", "")
		serveConns(ctx, l, func(conn net.Conn) {
			_, chans, reqs, err := ssh.NewServerConn(conn, config)
			if err != nil {
				t.Error(err)
				return
			}
			go ssh.DiscardRequests(reqs)
			for c := range chans {
				c.Reject(ssh.Prohibited, "no sessions")
				refused <- struct{}{}
			}
		})
	})
	set(t, &PORT, ":"+port)

	connectSSH(t)
	<-refused
	polltest.Until(t, "the client closes the connection", func() bool { return l.open.Load() == 0 })
	if len(sshConns) != 0 {
		t.Error("the client keeps the connection")
	}
}

// The client waited 1 s for each line: it did not find the reply of the server,
// because the terminal changes the ends of the lines and breaks long lines.
func TestSSHEchoed(t *testing.T) {
	for n := range 200 {
		data := strings.Repeat("x", n)
		var out lockedBuffer
		if n == base64.StdEncoding.EncodedLen(127) {
			// the buffer is full before the longest line of the client
			out.Write(make([]byte, 2*maxOutput))
		}
		term := terminal.NewTerminal(struct {
			io.Reader
			io.Writer
		}{strings.NewReader(data + "\r\n"), &out}, "> ")

		// as sshHandleChannel does
		line, err := term.ReadLine()
		if err != nil {
			t.Fatal(err)
		}
		term.Write([]byte(line))
		if n > 0 && sshEchoed(out.String(), data) {
			t.Fatalf("%v bytes: echoed before the prompt: %q", n, out.String())
		}
		term.Write([]byte{'\r', '\n'})
		term.ReadLine() // writes the prompt

		// only the first line has a prompt before it
		for _, got := range []string{out.String(), strings.TrimPrefix(out.String(), "> ")} {
			if !sshEchoed(got, data) {
				t.Fatalf("%v bytes: not echoed: %q", n, got)
			}
		}
	}
}

// A server that sent output all the time filled the memory of the client.
func TestLockedBuffer(t *testing.T) {
	var b lockedBuffer
	var all []byte
	for i := range 200 {
		p := bytes.Repeat([]byte{byte(i)}, 5000)
		if n, err := b.Write(p); n != len(p) || err != nil {
			t.Fatalf("Write = %v, %v", n, err)
		}
		all = append(all, p...)
		if got, want := b.String(), string(all[max(0, len(all)-maxOutput):]); got != want {
			t.Fatalf("after %v bytes: %v bytes that are not the last %v", len(all), len(got), len(want))
		}
	}
	if got := b.buf.Cap(); got > 4*maxOutput {
		t.Errorf("the buffer takes %v bytes", got)
	}
}

// The server only runs a shell for the user protonuke.
func TestSSHServerRefuses(t *testing.T) {
	startSSH(t)
	dial := func(user, password string) (*ssh.Client, error) {
		return ssh.Dial("tcp", "127.0.0.1"+PORT, &ssh.ClientConfig{
			User:            user,
			Auth:            []ssh.AuthMethod{ssh.Password(password)},
			HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		})
	}

	for _, tt := range [][2]string{{"root", "password"}, {"protonuke", "x"}} {
		if c, err := dial(tt[0], tt[1]); err == nil {
			c.Close()
			t.Errorf("login of %v succeeds", tt)
		}
	}

	c, err := dial("protonuke", "password")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	if _, _, err := c.OpenChannel("direct-tcpip", nil); err == nil || !strings.Contains(err.Error(), "unknown channel type") {
		t.Errorf("OpenChannel = %v", err)
	}

	s, err := c.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.RequestPty("xterm", 24, 80, nil); err != nil {
		t.Errorf("RequestPty = %v", err)
	}
	if err := s.Start("id"); err == nil {
		t.Error("the server runs a command")
	}
	if ok, err := s.SendRequest("shell", true, []byte("id")); ok || err != nil {
		t.Errorf("shell with a command = %v, %v", ok, err)
	}
}

// One client that sent nothing kept all other clients out, forever.
func TestSSHServerSilentClient(t *testing.T) {
	l := startSSH(t)
	silent, err := net.Dial("tcp", "127.0.0.1"+PORT)
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()

	connectSSH(t)
	if len(sshConns) != 1 || l.open.Load() != 2 {
		t.Fatalf("%v sessions and %v connections, want 1 and 2", len(sshConns), l.open.Load())
	}
}

// The server ends a login that makes no progress, but not an idle session.
func TestSSHServerIdle(t *testing.T) {
	set(t, &idleTimeout, 500*time.Millisecond)
	l := startSSH(t)
	ctx := connectSSH(t)

	silent, err := net.Dial("tcp", "127.0.0.1"+PORT)
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	polltest.Until(t, "the server accepts", func() bool { return l.accepted.Load() == 2 })
	polltest.Until(t, "the server closes the silent connection", func() bool { return l.open.Load() == 1 })

	before := sshReportBytes.Load()
	for sshReportBytes.Load() == before && len(sshConns) == 1 {
		sshClientActivity(ctx, 0)
	}
	if len(sshConns) != 1 {
		t.Error("the session ended")
	}
}

// With two hosts, the client has up to two connections, and closes them at the
// stop.
func TestSSHClientTwoHosts(t *testing.T) {
	l := startSSH(t)
	targets(t, "127.0.0.1", "localhost")
	out := logOutput(t)
	stop := start(t, sshClient)

	waitLog(t, out, "ssh received: ", "ssh activity on localhost", "ssh activity on 127.0.0.1", "ssh disconnect on localhost")
	polltest.UntilWithin(t, "both hosts have a session", polltestLong, func() bool {
		text := out.String()
		return l.open.Load() == 2 && strings.LastIndex(text, "ssh activity") > strings.LastIndex(text, "ssh host")
	})
	stop()
	polltest.Until(t, "the connections end", func() bool { return l.open.Load() == 0 })
}
