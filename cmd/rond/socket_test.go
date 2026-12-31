// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// flakyListener fails the first accept, and checks the pause before the next one.
type flakyListener struct {
	net.Listener
	t      *testing.T
	failed time.Time
}

func (l *flakyListener) Accept() (net.Conn, error) {
	if l.failed.IsZero() {
		l.failed = time.Now()
		return nil, errors.New("too many open files")
	}
	if d := time.Since(l.failed); d < acceptRetryDelay {
		l.t.Errorf("accept again after %v, want a pause of %v", d, acceptRetryDelay)
	}
	return l.Listener.Accept()
}

// serveSocket serves the command socket until the test ends, and returns a
// client.
func serveSocket(t *testing.T) *Conn {
	t.Helper()
	newRond(t)

	old := acceptRetryDelay
	acceptRetryDelay = 10 * time.Millisecond
	t.Cleanup(func() { acceptRetryDelay = old })

	path := filepath.Join(t.TempDir(), "rond")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		// an error of accept ended rond with a panic
		commandSocketAccept(&flakyListener{Listener: l, t: t})
	}()
	t.Cleanup(func() {
		l.Close()
		<-done
	})

	c, err := Dial(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.conn.Close() })

	return c
}

// run returns the text and the errors of the responses to a command.
func run(t *testing.T, c *Conn, cmd string) (texts, errs []string) {
	t.Helper()

	polltest.Within(t, cmd, func() {
		for resp := range c.Run(cmd) {
			texts = append(texts, resp.Rendered)
			errs = append(errs, resp.Resp.Error())
		}
	})
	return texts, errs
}

// Bug: rond did not start when an older rond had left its socket.
func TestCommandSocketListen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rond")
	listen := func() (net.Listener, error) { return commandSocketListen(path) }

	l, err := listen()
	if err != nil {
		t.Fatal(err)
	}

	// a rond that runs keeps its socket
	if _, err := listen(); !errors.Is(err, syscall.EADDRINUSE) {
		t.Errorf("listen on the socket of a rond that runs = %v, want in use", err)
	}
	if c, err := net.Dial("unix", path); err != nil {
		t.Errorf("the first socket is gone: %v", err)
	} else {
		c.Close()
	}

	// a process that ends does not remove its socket
	l.(*net.UnixListener).SetUnlinkOnClose(false)
	l.Close()
	if l, err = listen(); err != nil {
		t.Fatalf("listen on an old socket: %v", err)
	}
	l.Close()

	// a file that is not a socket refuses connections too
	if err := os.WriteFile(path, []byte("data"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := listen(); !errors.Is(err, syscall.EADDRINUSE) {
		t.Errorf("listen on a file = %v, want in use", err)
	}
	if data, err := os.ReadFile(path); string(data) != "data" {
		t.Errorf("the file after listen = %q, %v", data, err)
	}
}

func TestCommandSocket(t *testing.T) {
	c := serveSocket(t)

	for _, tc := range []struct{ cmd, text, err string }{
		{"filter", "h: (*ron.Filter)(nil)", ""},
		{"clear filter", "", ""},
		{"filter x", "", "Error (h): malformed id=value pair: x"},
		// a command that does not parse ended the connection with no error
		{"nosuch", "", "Error (h): invalid command: `nosuch`"},
		{"# comment", "", ""},
		{"filter", "h: (*ron.Filter)(nil)", ""},
	} {
		texts, errs := run(t, c, tc.cmd)
		if !slices.Equal(texts, []string{tc.text}) || !slices.Equal(errs, []string{tc.err}) {
			t.Errorf("%v = %q, errors %q, want %q, %q", tc.cmd, texts, errs, tc.text, tc.err)
		}
	}

	if texts, _ := run(t, c, "test-two"); !slices.Equal(texts, []string{"h: one", "h: two"}) {
		t.Errorf("test-two = %q, want one and two", texts)
	}
	if texts, _ := run(t, c, ""); texts != nil {
		t.Errorf("an empty command has the responses %q", texts)
	}
}

// Bug: rond logged the normal end of each client as an error.
func TestCommandSocketEndLog(t *testing.T) {
	for data, want := range map[string]string{
		"":                         " DEBUG ",
		`{"Command":"# a"}` + "\n": " DEBUG ",
		`{"Command":`:              " ERROR ",
	} {
		ring := log.NewRing(16)
		log.AddLogRing(t.Name(), ring, log.DEBUG)

		server, client := net.Pipe()
		done := make(chan struct{})
		go func() {
			defer close(done)
			commandSocketHandle(server)
		}()
		client.Write([]byte(data))
		if strings.HasSuffix(data, "\n") {
			client.Read(make([]byte, 64))
		}
		client.Close()
		polltest.Within(t, "the end of the handler", func() { <-done })
		log.DelLogger(t.Name())

		logged := ring.Dump()
		if len(logged) == 0 || !strings.Contains(logged[len(logged)-1], want) || !strings.Contains(logged[len(logged)-1], "EOF") {
			t.Errorf("log after %q = %q, want EOF with%v", data, logged, want)
		}
	}
}

// After an error of the connection, Run logs it and the next Run does not wait.
func TestRunDisconnected(t *testing.T) {
	ring := log.NewRing(16)
	log.AddLogRing(t.Name(), ring, log.WARN)
	t.Cleanup(func() { log.DelLogger(t.Name()) })

	for _, tc := range []struct {
		name, reply, want string
	}{
		{"disconnect", "", "server disconnected"},
		{"bad reply", "x\n", "local command decode: invalid character"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "rond")
			l, err := net.Listen("unix", path)
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()
			go func() {
				conn, err := l.Accept()
				if err != nil {
					return
				}
				defer conn.Close()
				conn.Read(make([]byte, 64))
				conn.Write([]byte(tc.reply))
			}()

			c, err := Dial(path)
			if err != nil {
				t.Fatal(err)
			}
			defer c.conn.Close()

			if texts, _ := run(t, c, "filter"); texts != nil {
				t.Errorf("responses = %q, want none", texts)
			}
			if got := strings.Join(ring.Dump(), ""); !strings.Contains(got, tc.want) {
				t.Errorf("log = %q, want %q", got, tc.want)
			}

			// a send error kept the lock, so the second of these did not return
			c.conn.Close()
			for range 2 {
				run(t, c, "filter")
			}
			if got := strings.Join(ring.Dump(), ""); !strings.Contains(got, "local command encode: ") {
				t.Errorf("log = %q, want the encode error", got)
			}
		})
	}
}
