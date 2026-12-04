// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package ron

import (
	"encoding/gob"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The tests in this file act as a guest that does not run miniccc, but that
// speaks the ron protocol to send the server values that miniccc never sends.

// guest is the guest end of a ron connection.
type guest struct {
	t    *testing.T
	conn net.Conn
	enc  *gob.Encoder
	dec  *gob.Decoder

	// done is closed when the client handler of the server returns
	done chan struct{}
}

// guestHandshake connects to the server, sends the handshake of a guest with
// the given UUID, and returns the client that the server made for it.
func guestHandshake(t *testing.T, s *Server, uuid string) (*client, *guest, error) {
	t.Helper()

	return serialHandshake(t, s, uuid, "")
}

// serialHandshake is guestHandshake on a connection that the server bound to
// the VM with the UUID bound, as for a serial port.
func serialHandshake(t *testing.T, s *Server, uuid, bound string) (*client, *guest, error) {
	t.Helper()

	serverConn, guestConn := net.Pipe()
	t.Cleanup(func() {
		serverConn.Close()
		guestConn.Close()
	})

	g := &guest{
		t:    t,
		conn: guestConn,
		enc:  gob.NewEncoder(guestConn),
		dec:  gob.NewDecoder(guestConn),
		done: make(chan struct{}),
	}
	replied := make(chan struct{})

	go func() {
		defer close(replied)

		io.WriteString(guestConn, "RON")
		io.ReadFull(guestConn, make([]byte, 3))
		m := Message{Type: MESSAGE_CLIENT, UUID: uuid, Client: &Client{UUID: uuid}, Version: "v1"}
		g.enc.Encode(&m)

		// read the handshake reply, so that the server is not blocked
		g.dec.Decode(&m)
	}()

	type result struct {
		c   *client
		err error
	}
	res := make(chan result, 1)

	go func() {
		defer func() {
			if r := recover(); r != nil {
				res <- result{err: fmt.Errorf("handshake panic: %v", r)}
			}
		}()

		c, err := s.handshake(serverConn, bound)
		res <- result{c, err}
	}()

	select {
	case r := <-res:
		if r.err != nil {
			return nil, nil, r.err
		}

		<-replied
		t.Cleanup(func() { s.removeClient(r.c) })

		return r.c, g, nil
	case <-time.After(5 * time.Second):
		t.Fatal("handshake did not return")
	}

	return nil, nil, nil
}

// connectGuest connects a guest with the given UUID to the server and starts
// the client handler of the server for it.
func connectGuest(t *testing.T, s *Server, uuid string) *guest {
	t.Helper()

	c, g, err := guestHandshake(t, s, uuid)
	if err != nil {
		t.Fatalf("handshake for %v: %v", uuid, err)
	}

	// read every message from the server, so that the server is not blocked
	go func() {
		for {
			if err := g.dec.Decode(new(Message)); err != nil {
				return
			}
		}
	}()

	go func() {
		defer close(g.done)
		defer func() {
			if r := recover(); r != nil {
				t.Errorf("client handler panic: %v", r)
			}
		}()

		s.clientHandler(c)
	}()

	return g
}

// send sends a message to the server.
func (g *guest) send(m *Message) {
	g.t.Helper()

	g.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if err := g.enc.Encode(m); err != nil {
		g.t.Fatalf("send to the server: %v", err)
	}
}

// disconnect closes the connection and waits until the server handled all
// messages from the guest.
func (g *guest) disconnect() {
	g.t.Helper()

	g.conn.Close()

	select {
	case <-g.done:
	case <-time.After(5 * time.Second):
		g.t.Fatal("client handler did not return")
	}
}

// newGuestServer returns a server that accepts guests without registered VMs.
// It returns the directory that the server serves files from.
func newGuestServer(t *testing.T) (*Server, string) {
	t.Helper()

	// keep the files directory below the temporary directory, so that a path
	// that escapes the files directory stays in the temporary directory
	base := filepath.Join(t.TempDir(), "files")

	s := newTestServer(t, base, "ns")
	s.UseVMs = false
	t.Cleanup(s.Destroy)

	return s, base
}

func TestGuestHeartbeatCannotNameOtherUUID(t *testing.T) {
	for name, uuid := range map[string]string{
		// <base>/ns/miniccc_responses/1/<uuid>/stdout
		"outside the files directory": "../../../../escaped",
		"other client":                "other",
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := newGuestServer(t)

			id := s.NewCommand(&Command{Command: []string{"true"}})

			g := connectGuest(t, s, "guest")
			g.send(&Message{Type: MESSAGE_CLIENT, UUID: uuid, Client: &Client{
				UUID:      uuid,
				Responses: []*Response{{ID: id, Stdout: "from the guest"}},
			}})
			g.disconnect()

			// Destroy returns after the server recorded all responses
			s.Destroy()

			target := filepath.Join(s.responsePath(&id), uuid, "stdout")
			if data, err := os.ReadFile(target); err == nil {
				t.Errorf("guest wrote %q to %v", data, target)
			}

			own := filepath.Join(s.responsePath(&id), "guest", "stdout")
			if data, err := os.ReadFile(own); err != nil || string(data) != "from the guest" {
				t.Errorf("read %v = %q, %v; want the response of the guest", own, data, err)
			}

			if got := s.GetCommand(id).CheckedIn; len(got) != 1 || got[0] != "guest" {
				t.Errorf("clients that responded = %v, want [guest]", got)
			}
		})
	}
}

func TestGuestHeartbeatCannotChangeOtherVM(t *testing.T) {
	s, _ := newGuestServer(t)
	s.UseVMs = true

	vms := map[string]*fakeVM{}
	for _, uuid := range []string{"guest", "victim"} {
		vms[uuid] = &fakeVM{uuid: uuid, tags: map[string]string{}}
		s.RegisterVM(vms[uuid])
	}

	victim := connectGuest(t, s, "victim")
	victim.send(&Message{Type: MESSAGE_CLIENT, UUID: "victim", Client: &Client{UUID: "victim", Hostname: "victim-host"}})

	g := connectGuest(t, s, "guest")
	g.send(&Message{Type: MESSAGE_CLIENT, UUID: "victim", Client: &Client{
		UUID:     "victim",
		Hostname: "guest-host",
		Tags:     map[string]string{"owner": "guest"},
	}})

	// find the client that the heartbeat of the guest changed
	var changed string
	for deadline := time.Now().Add(5 * time.Second); changed == ""; {
		if time.Now().After(deadline) {
			t.Fatal("server did not handle the heartbeat of the guest")
		}

		for uuid, c := range s.GetClients() {
			if c.Hostname == "guest-host" {
				changed = uuid
			}
		}

		time.Sleep(time.Millisecond)
	}
	if changed != "guest" {
		t.Errorf("heartbeat of the guest changed the client %q", changed)
	}

	victim.disconnect()
	g.disconnect()
	s.Destroy()

	if len(vms["victim"].tags) != 0 {
		t.Errorf("guest set tags on the other VM: %v", vms["victim"].tags)
	}
	if vms["guest"].tags["owner"] != "guest" {
		t.Errorf("tags of the VM of the guest = %v, want owner=guest", vms["guest"].tags)
	}
}

func TestGuestPipeMessageWithoutPlumberDoesNotPanic(t *testing.T) {
	s, _ := newGuestServer(t)

	g := connectGuest(t, s, "guest")
	g.send(&Message{Type: MESSAGE_PIPE, Pipe: "pipe", PipeMode: PIPE_NEW_READER})
	g.disconnect()

	// Destroy returns after the server handled all responses
	s.Destroy()
}

func TestGuestPipeMessagesWithoutPlumberWarnOncePerConnection(t *testing.T) {
	s, _ := newGuestServer(t)
	warnings := captureWarnings(t)

	noPlumber := func(uuid string) (n int) {
		for _, w := range warnings() {
			if strings.Contains(w, "no plumber") && strings.Contains(w, uuid) {
				n++
			}
		}
		return n
	}

	g := connectGuest(t, s, "guest")
	g.send(&Message{Type: MESSAGE_PIPE, Pipe: "pipe", PipeMode: PIPE_NEW_WRITER})
	g.send(&Message{Type: MESSAGE_PIPE, Pipe: "pipe", PipeMode: PIPE_DATA, PipeData: "data"})
	g.disconnect()

	if n := noPlumber("guest"); n != 1 {
		t.Errorf("got %d warnings for two pipe messages on one connection, want 1: %q", n, warnings())
	}

	// a new connection gets its own warning
	g = connectGuest(t, s, "other")
	g.send(&Message{Type: MESSAGE_PIPE, Pipe: "pipe", PipeMode: PIPE_NEW_WRITER})
	g.disconnect()

	if n := noPlumber("other"); n != 1 {
		t.Errorf("got %d warnings for the second connection, want 1: %q", n, warnings())
	}
}

func TestHandshakeRejectsUUIDThatIsNotAFileName(t *testing.T) {
	for _, uuid := range []string{"..", ".", "/", "../../../../escaped", "a/b", "/etc"} {
		s, _ := newGuestServer(t)

		if _, _, err := guestHandshake(t, s, uuid); err == nil {
			t.Errorf("handshake accepted the UUID %q", uuid)
		}
	}
}

func TestHandshakeWithUnknownUUIDDoesNotPanic(t *testing.T) {
	// a VM is registered, but not for any of these UUIDs
	for _, uuid := range []string{"x", "not-a-uuid", "0c1a8f1e-3f7e-4a52-9d2e-6b0f6d1c2a77"} {
		s, _ := newGuestServer(t)
		s.UseVMs = true
		s.RegisterVM(&fakeVM{uuid: "3b440429-067f-5b75-a0c3-f436519f8ccb", tags: map[string]string{}})

		_, _, err := guestHandshake(t, s, uuid)
		if err == nil || !strings.Contains(err.Error(), "unregistered client") {
			t.Errorf("handshake with the UUID %q: error = %v, want unregistered client", uuid, err)
		}
	}
}

func TestUnmangleKeepsStringThatIsNotAUUID(t *testing.T) {
	for _, tt := range []struct{ in, want string }{
		{"3b440429-067f-5b75-a0c3-f436519f8ccb", "2904443b-7f06-755b-a0c3-f436519f8ccb"},
		{"not-a-uuid", "not-a-uuid"},
		// miniccc does not set the UUID of each message
		{"", ""},
	} {
		if got := unmangle(tt.in); got != tt.want {
			t.Errorf("unmangle(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestBindClientUUIDRejectsOtherVMOnSerial(t *testing.T) {
	bound := "3b440429-067f-5b75-a0c3-f436519f8ccb"
	other := "a5ba6920-5bcf-4022-b8cf-015425f7b05c"

	m := &Message{Client: &Client{UUID: other}}
	if err := bindClientUUID(m, bound); err == nil {
		t.Fatalf("guest on the serial port of %v connected as %v", bound, m.Client.UUID)
	}
}

func TestSerialHandshakeKeepsBoundVMForAliasUUID(t *testing.T) {
	bound := "3b440429-067f-5b75-a0c3-f436519f8ccb"
	alias := unmangle(bound)

	for _, reported := range []string{bound, alias} {
		s, _ := newGuestServer(t)
		s.UseVMs = true
		for _, uuid := range []string{bound, alias} {
			s.RegisterVM(&fakeVM{uuid: uuid, tags: map[string]string{}})
		}

		c, _, err := serialHandshake(t, s, reported, bound)
		if err != nil {
			t.Fatalf("handshake on the serial port of %v as %v: %v", bound, reported, err)
		}
		if c.UUID != bound {
			t.Errorf("guest on the serial port of %v reported %v and connected as %v", bound, reported, c.UUID)
		}
		if _, ok := s.GetClients()[alias]; ok {
			t.Errorf("guest on the serial port of %v connected as the VM %v", bound, alias)
		}
	}
}

func TestHandshakeRejectsMangledUUIDOfConnectedClient(t *testing.T) {
	bound := "3b440429-067f-5b75-a0c3-f436519f8ccb"

	for name, expected := range map[string]string{"serial": bound, "listener": ""} {
		t.Run(name, func(t *testing.T) {
			s, _ := newGuestServer(t)
			s.UseVMs = true
			s.RegisterVM(&fakeVM{uuid: bound, tags: map[string]string{}})

			first, _, err := guestHandshake(t, s, bound)
			if err != nil {
				t.Fatal(err)
			}

			if _, _, err := serialHandshake(t, s, unmangle(bound), expected); err == nil {
				t.Error("second client with the mangled UUID connected")
			}
			s.clientLock.Lock()
			defer s.clientLock.Unlock()
			if s.clients[bound] != first {
				t.Error("second client replaced the connected client")
			}
		})
	}
}

// heartbeat returns a heartbeat that sets the host name of the client, so
// that a test can see when the server handled it.
func heartbeat(uuid, hostname string) *Message {
	return &Message{Type: MESSAGE_CLIENT, UUID: uuid, Client: &Client{UUID: uuid, Hostname: hostname}}
}

// waitHostname waits until the server handled the heartbeat that set hostname.
func waitHostname(t *testing.T, s *Server, uuid, hostname string) {
	t.Helper()

	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		if c, ok := s.GetClients()[uuid]; ok && c.Hostname == hostname {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("server did not handle the heartbeat %q of %v", hostname, uuid)
		}
	}
}

// waitUFSConn waits until the UFS connection of c is set or, if !set, cleared.
func waitUFSConn(t *testing.T, c *client, set bool) {
	t.Helper()

	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		c.Lock()
		conn := c.ufsConn
		c.Unlock()

		if (conn != nil) == set {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("UFS connection set = %v, want %v", conn != nil, set)
		}
	}
}

// The tests below fail under -race if a goroutine of the client reads c.UUID
// while updateClient replaces c.Client for a heartbeat.

func TestClientHandlerStartDoesNotRaceHeartbeat(t *testing.T) {
	s, _ := newGuestServer(t)

	c := newGuestClient("guest", drainConn(t))
	c.uuid = "guest"
	s.clientLock.Lock()
	s.clients["guest"] = c
	s.clientLock.Unlock()

	// a heartbeat that an earlier connection with this UUID queued
	s.responses <- heartbeat("guest", "queued").Client

	done := make(chan struct{})
	go func() {
		defer close(done)
		s.clientHandler(c)
	}()

	waitHostname(t, s, "guest", "queued")
	c.conn.Close()
	<-done
}

func TestSendFileDoesNotRaceHeartbeat(t *testing.T) {
	s, base := newGuestServer(t)
	writeStaged(t, base, "file", "data")

	// do not wait for each heartbeat: the wait orders it before the read
	g := connectGuest(t, s, "guest")
	for i := range 5 {
		g.send(heartbeat("guest", fmt.Sprint(i)))
		g.send(&Message{Type: MESSAGE_FILE, File: &File{Name: "file"}})
	}
	g.disconnect()

	// Destroy returns after the server handled all heartbeats
	s.Destroy()
}

func TestUFSMessageDoesNotRaceHeartbeat(t *testing.T) {
	s, _ := newGuestServer(t)

	// the guest has no UFS session, so the server drops the data
	g := connectGuest(t, s, "guest")
	for i := range 5 {
		g.send(heartbeat("guest", fmt.Sprint(i)))
		g.send(&Message{Type: MESSAGE_UFS, UfsMode: UFS_DATA, Tunnel: []byte("data")})
	}
	g.disconnect()

	// Destroy returns after the server handled all heartbeats
	s.Destroy()
}

func TestListenUFSDoesNotRaceHeartbeat(t *testing.T) {
	s, _ := newGuestServer(t)

	g := connectGuest(t, s, "guest")
	s.clientLock.Lock()
	c := s.clients["guest"]
	s.clientLock.Unlock()

	port, err := s.ListenUFS("guest")
	if err != nil {
		t.Fatal(err)
	}
	conn, err := net.Dial("tcp4", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	waitUFSConn(t, c, true)
	g.send(heartbeat("guest", "during ufs"))
	waitHostname(t, s, "guest", "during ufs")

	// the server clears the connection after its trunk returns
	conn.Close()
	waitUFSConn(t, c, false)

	if err := s.DisconnectUFS("guest"); err != nil {
		t.Fatal(err)
	}
	g.disconnect()
}
