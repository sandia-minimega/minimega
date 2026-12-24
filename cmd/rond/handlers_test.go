// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"encoding/gob"
	"io"
	"maps"
	"net"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/internal/ron"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
)

// newRond starts a ron server for the commands, as main does. It returns the
// socket for the clients.
func newRond(t testing.TB) string {
	t.Helper()

	oldPath, oldRond := *f_path, rond
	*f_path = t.TempDir()
	t.Cleanup(func() {
		*f_path, rond = oldPath, oldRond
		filter.Store(nil)
	})

	s, err := ron.NewServer(*f_path, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	s.UseVMs = false
	t.Cleanup(s.Destroy)

	socket := filepath.Join(t.TempDir(), "cc")
	if err := s.ListenUnix(socket, ""); err != nil {
		t.Fatal(err)
	}
	rond = s

	return socket
}

// guest plays miniccc.
type guest struct {
	client ron.Client
	answer func(*ron.Command) *ron.Response // nil: no response

	conn net.Conn
	enc  *gob.Encoder

	mu   sync.Mutex
	cmds []*ron.Command
}

// connect connects a client to the ron server at socket until the test ends.
func connect(t *testing.T, socket string, g *guest) *guest {
	t.Helper()

	conn, err := net.Dial("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	g.conn, g.enc = conn, gob.NewEncoder(conn)
	dec := gob.NewDecoder(conn)

	if _, err := io.WriteString(conn, "RON"); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(conn, make([]byte, len("RON"))); err != nil {
		t.Fatal(err)
	}
	g.report(t)
	if err := dec.Decode(&ron.Message{}); err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		g.serve(t, dec)
	}()
	t.Cleanup(func() {
		g.leave(t)
		<-done
	})
	polltest.Until(t, "the client is there", func() bool { return rond.HasClient(g.client.UUID) })

	return g
}

// leave ends the connection. Without it, the server waits 5 s for the client.
func (g *guest) leave(t *testing.T) {
	g.conn.Close()
	polltest.Until(t, "the client is gone", func() bool { return !rond.HasClient(g.client.UUID) })
}

// report sends a heartbeat with the responses.
func (g *guest) report(t *testing.T, resps ...*ron.Response) {
	c := g.client
	c.Responses = resps
	if err := g.enc.Encode(&ron.Message{Type: ron.MESSAGE_CLIENT, UUID: c.UUID, Version: "v1", Client: &c}); err != nil {
		t.Logf("heartbeat: %v", err)
	}
}

func (g *guest) serve(t *testing.T, dec *gob.Decoder) {
	for {
		var m ron.Message
		if err := dec.Decode(&m); err != nil {
			return
		}

		// the server sends the commands with an ID that is new
		for _, id := range slices.Sorted(maps.Keys(m.Commands)) {
			c := m.Commands[id]

			g.mu.Lock()
			seen := slices.ContainsFunc(g.cmds, func(o *ron.Command) bool { return o.Serial == c.Serial })
			if !seen {
				g.cmds = append(g.cmds, c)
			}
			g.mu.Unlock()

			if !seen && g.answer != nil {
				if r := g.answer(c); r != nil {
					r.ID = c.ID
					g.report(t, r)
				}
			}
		}
	}
}

func (g *guest) got() []*ron.Command {
	g.mu.Lock()
	defer g.mu.Unlock()

	return slices.Clone(g.cmds)
}

// runCLI runs a rond command and returns its only response.
func runCLI(t testing.TB, line string) *minicli.Response {
	t.Helper()

	resps, err := minicli.ProcessString(line, false)
	if err != nil {
		t.Fatalf("%v: %v", line, err)
	}
	var res *minicli.Response
	for resp := range resps {
		if res != nil || len(resp) != 1 {
			t.Fatalf("%v: more than one response", line)
		}
		res = resp[0]
	}
	if res == nil {
		t.Fatalf("%v: no response", line)
	}

	return res
}

// runCLIOK is runCLI for a command that has no error.
func runCLIOK(t testing.TB, line string) *minicli.Response {
	t.Helper()

	resp := runCLI(t, line)
	if resp.Error != "" {
		t.Fatalf("%v: %v", line, resp.Error)
	}
	return resp
}

// The filter had no lock for the clients of the command socket.
func TestFilterRace(t *testing.T) {
	newRond(t)

	var wg sync.WaitGroup
	for _, line := range []string{"filter os=linux", "clear filter", "exec true", "bg-once true", "recv a", "kill 1", "killall a", "filter"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 20 {
				if resp := runCLI(t, line); resp.Error != "" {
					t.Errorf("%v: %v", line, resp.Error)
				}
			}
		}()
	}
	wg.Wait()
}

// startCheckpoint runs checkpoint with a short interval.
func startCheckpoint(t *testing.T) <-chan string {
	t.Helper()

	old := checkpointInterval
	checkpointInterval = 10 * time.Millisecond
	t.Cleanup(func() { checkpointInterval = old })

	done := make(chan string, 1)
	go func() { done <- runCLI(t, "checkpoint").Error }()

	return done
}

func waitCheckpoint(t *testing.T, done <-chan string, want string) {
	t.Helper()

	polltest.Within(t, "checkpoint", func() {
		if got := <-done; got != want {
			t.Errorf("checkpoint: error = %q, want %q", got, want)
		}
	})
}

// checkpoint did not end when the number of clients changed, or when another
// user cleared the commands.
func TestCheckpointChanges(t *testing.T) {
	quiet := func(uuid string) *guest { return &guest{client: ron.Client{UUID: uuid}} }
	echo := func(uuid string) *guest {
		g := quiet(uuid)
		g.answer = func(*ron.Command) *ron.Response { return &ron.Response{} }
		return g
	}

	for _, tc := range []struct {
		name   string
		client func(string) *guest
		change func(t *testing.T, socket string, g *guest)
		want   string
	}{
		{"a client joins", quiet, func(t *testing.T, socket string, g *guest) {
			connect(t, socket, echo("u2"))
			polltest.Until(t, "the check-in of the new client", func() bool { return len(rond.GetCommand(1).CheckedIn) == 1 })
			g.report(t, &ron.Response{ID: 1})
		}, ""},
		{"a client leaves", quiet, func(t *testing.T, _ string, g *guest) { g.leave(t) }, "clients left and did not check in: u1"},
		{"clear commands", quiet, func(t *testing.T, _ string, _ *guest) {
			runCLIOK(t, "clear commands")
			// the new command has the same ID
			runCLIOK(t, "exec a")
		}, "command 1 is gone, it was cleared"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			socket := newRond(t)
			g := connect(t, socket, tc.client("u1"))

			done := startCheckpoint(t)
			polltest.Until(t, "the client has the command", func() bool { return len(g.got()) == 1 })
			tc.change(t, socket, g)
			waitCheckpoint(t, done, tc.want)
		})
	}
}
