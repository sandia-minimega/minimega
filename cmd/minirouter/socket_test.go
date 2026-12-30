// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
)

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
	closed := make(chan struct{}, 1)
	l.results <- acceptResult{conn: countConn{server, closed}}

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
	polltest.Within(t, "the connection", func() { <-closed })
}

// serve starts the minirouter command socket. closed gets a value each time
// minirouter closes a connection, after it ran the connection's commands.
func serve(t *testing.T) (path string, closed chan struct{}) {
	t.Helper()

	path = filepath.Join(t.TempDir(), "minirouter")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	closed, ended := make(chan struct{}, 10), make(chan struct{})
	go func() {
		defer close(ended)
		commandSocketServe(countListener{l, closed})
	}()
	t.Cleanup(func() {
		l.Close()
		<-ended
	})

	return path, closed
}

// sendConfig sends a config to the command socket, as "minirouter -u" does.
func sendConfig(t *testing.T, path, config string) {
	t.Helper()

	file := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(file, []byte(config), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := update(path, file); err != nil {
		t.Fatal(err)
	}
}

// countListener reports each connection that the server closes.
type countListener struct {
	net.Listener
	closed chan struct{}
}

type countConn struct {
	net.Conn
	closed chan struct{}
}

func (l countListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	return countConn{c, l.closed}, err
}

func (c countConn) Close() error {
	defer func() { c.closed <- struct{}{} }()
	return c.Conn.Close()
}

// The daemon runs the lines of the file that "minirouter -u" gets.
func TestUpdate(t *testing.T) {
	logs := newGuest(t)
	path, closed := serve(t)

	file := filepath.Join(t.TempDir(), "config")
	// a line that minirouter does not know does not stop the lines after it, but
	// a line that is too long does
	config := "# a comment\n\ndnsmasq upstream 8.8.8.8\nnosuch\ndnsmasq dns 10.0.0.5 h\n" + strings.Repeat("x", 1<<16) + "\ndnsmasq upstream 9.9.9.9\n"
	if err := os.WriteFile(file, []byte(config), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := update(path, file); err != nil && !errors.Is(err, os.ErrClosed) {
		t.Fatal(err)
	}
	polltest.Within(t, "the commit", func() { <-closed })

	if d := cmp.Diff("8.8.8.8", dnsmasqData.Upstream); d != "" {
		t.Errorf("upstream (-want +got):\n%s", d)
	}
	if d := cmp.Diff(map[string][]string{"h": {"10.0.0.5"}}, dnsmasqData.DNS); d != "" {
		t.Errorf("DNS (-want +got):\n%s", d)
	}
	got := logs.String()
	for _, want := range []string{"invalid command: `nosuch`", "bufio.Scanner: token too long"} {
		if !strings.Contains(got, want) {
			t.Errorf("log = %q, want %q", got, want)
		}
	}
}

// Bug: update did not return the error of the copy.
func TestUpdateErrors(t *testing.T) {
	newGuest(t)
	path, closed := serve(t)

	var slept time.Duration
	setVar(t, &updateSleep, func(d time.Duration) { slept += d })

	dir := t.TempDir()
	for _, tc := range []struct {
		path, file, want string
		connects         bool
		wait             time.Duration
	}{
		{filepath.Join(dir, "gone"), dir, "connect: no such file or directory", false, 10 * time.Second},
		{path, filepath.Join(dir, "gone"), "open " + dir + "/gone: no such file or directory", false, 0},
		{path, dir, "read " + dir + ": is a directory", true, 0},
	} {
		slept = 0
		if err := update(tc.path, tc.file); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("update(%q, %q) = %v, want %q", tc.path, tc.file, err, tc.want)
		}
		if slept != tc.wait {
			t.Errorf("update(%q, %q) waited %v, want %v", tc.path, tc.file, slept, tc.wait)
		}
		if tc.connects {
			polltest.Within(t, "the connection", func() { <-closed })
		}
	}
}

// Bug: the config was lost when "minirouter -u" ran before the daemon listened.
func TestUpdateWaits(t *testing.T) {
	logs := newGuest(t)

	// a daemon that was killed left its socket
	path := filepath.Join(t.TempDir(), "minirouter")
	old, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	old.(*net.UnixListener).SetUnlinkOnClose(false)
	old.Close()

	// the next daemon removes it, and then listens
	var l net.Listener
	steps := []func(){
		func() { os.Remove(path) },
		func() {
			if l, err = net.Listen("unix", path); err != nil {
				t.Fatal(err)
			}
		},
	}
	setVar(t, &updateSleep, func(time.Duration) {
		steps[0]()
		steps = steps[1:]
	})

	sendConfig(t, path, "dnsmasq upstream 8.8.8.8\n")
	defer l.Close()
	conn, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	commandSocketHandle(conn)
	if got := dnsmasqData.Upstream; got != "8.8.8.8" {
		t.Errorf("upstream = %q, want 8.8.8.8", got)
	}
	wantLog(t, logs, "")
}

// Bug: the commands of two connections ran at the same time. When the first
// commit waited for a DHCP lease, its old config later replaced the new one.
func TestCommitsInOrder(t *testing.T) {
	logs := newGuest(t)
	path, closed := serve(t)

	dir := t.TempDir()
	started, lease := filepath.Join(dir, "started"), filepath.Join(dir, "lease")
	tool(t, "ip", "exit 0")
	tool(t, "dhclient", "echo > "+started+"; while [ ! -e "+lease+" ]; do sleep 0.01; done")

	// a client that sends nothing blocks no commit
	idle, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}

	sendConfig(t, path, "ip add 0 dhcp\ndnsmasq flush\ndnsmasq upstream 1.1.1.1\n")
	polltest.Until(t, "the first commit waits for its lease", func() bool {
		_, err := os.Stat(started)
		return err == nil
	})
	sendConfig(t, path, "dnsmasq flush\ndnsmasq upstream 2.2.2.2\n")
	open := 2
	select {
	case <-closed:
		t.Error("the second commit ended before the first one")
		open--
	case <-time.After(100 * time.Millisecond):
	}

	if err := os.WriteFile(lease, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	polltest.Within(t, "the commits", func() {
		for range open {
			<-closed
		}
	})
	if got := dnsmasqData.Upstream; got != "2.2.2.2" {
		t.Errorf("upstream after the two commits = %q, want 2.2.2.2", got)
	}

	idle.Close()
	polltest.Within(t, "the idle client", func() { <-closed })
	wantLog(t, logs, "")
}

// No stream of commands stops the daemon, and the next commit still writes its
// config files. PATH has no programs, so a command cannot change the host.
func FuzzCommandSocket(f *testing.F) {
	for _, s := range []string{
		"log level debug\nip flush\nip add 0 10.0.0.1/24\nip add lo dhcp\nroute add default gw 10.0.0.254\n",
		"dnsmasq flush\ndnsmasq dhcp range a b c\ndnsmasq dhcp static a b c\ndnsmasq dns a b\ndnsmasq custom \"a\\nb\"\ndnsmasq commit\n",
		"bird static a 10.0.0.1 b\nbird ospf 0 1 c d\nbird ospf 0 filter a/b\nbird bgp b local a 1\nbird bgp b filter all\nbird commit\n",
		"fw flush\nfw default drop\nfw accept in 0 a:1 b\nfw chain c action drop a:1 b:2 tcp\nfw chain c apply in lo\n",
	} {
		f.Add([]byte(s))
	}
	f.Setenv("PATH", f.TempDir())

	f.Fuzz(func(t *testing.T, stream []byte) {
		logs := newGuest(t)

		client, server := net.Pipe()
		go func() {
			client.Write(stream)
			client.Close()
		}()
		polltest.Within(t, "the commands", func() { commandSocketHandle(server) })

		// the stream can set the log level fatal
		command(t, "log level error")
		logs.take()
		commands(t, "bird flush\nbird static 10.6.0.0/24 10.0.0.7 null\ndnsmasq flush\ndnsmasq upstream 8.8.8.8")
		birdConfig()
		dnsmasqConfig()
		wantLog(t, logs, "")
		if got := configLines(t, BIRD_CONFIG); !slices.Contains(got, "route 10.6.0.0/24 via 10.0.0.7;") {
			t.Errorf("bird.conf = %q", got)
		}
		if got := configLines(t, DNSMASQ_CONFIG); !slices.Contains(got, "server=8.8.8.8") {
			t.Errorf("dnsmasq.conf = %q", got)
		}
	})
}
