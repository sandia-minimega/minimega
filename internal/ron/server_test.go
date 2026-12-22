// Copyright 2015-2023 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package ron

import (
	"encoding/gob"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/miniplumber"
	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/internal/testenv"
	"go.uber.org/goleak"
)

func TestBindClientUUIDUsesSerialIdentity(t *testing.T) {
	want := "3b440429-067f-5b75-a0c3-f436519f8ccb"
	m := &Message{Client: &Client{}}
	if err := bindClientUUID(m, want); err != nil {
		t.Fatal(err)
	}
	if m.Client.UUID != want || m.UUID != want {
		t.Fatalf("serial identity was not adopted: %#v", m)
	}
}

func TestBindClientUUIDPreservesGuestIdentity(t *testing.T) {
	bound := "a5ba6920-5bcf-4022-b8cf-015425f7b05c"

	// qemu can mangle the UUID that the guest reports
	for _, want := range []string{bound, "2069baa5-cf5b-2240-b8cf-015425f7b05c"} {
		m := &Message{Client: &Client{UUID: want}}
		if err := bindClientUUID(m, bound); err != nil {
			t.Fatal(err)
		}
		if m.Client.UUID != want {
			t.Fatalf("guest identity changed: %q", m.Client.UUID)
		}
	}

	// a connection without a serial binding has no identity to compare
	m := &Message{Client: &Client{UUID: bound}}
	if err := bindClientUUID(m, ""); err != nil {
		t.Fatal(err)
	}
}

func TestBindClientUUIDRejectsUnboundIdentity(t *testing.T) {
	for name, m := range map[string]*Message{
		"missing client": {},
		"missing UUID":   {Client: &Client{}},
	} {
		t.Run(name, func(t *testing.T) {
			if err := bindClientUUID(m, ""); err == nil {
				t.Fatal("expected an unbound client identity error")
			}
		})
	}
}

func TestSendCommandsTracksIssuedCommands(t *testing.T) {
	serverConn, clientConn := net.Pipe()
	defer serverConn.Close()
	defer clientConn.Close()

	dec := gob.NewDecoder(clientConn)
	s := &Server{
		commands: map[int]*Command{
			1: {ID: 1, Command: []string{"echo", "hello"}},
		},
		clients: map[string]*client{
			"client": {
				Client: &Client{UUID: "client"},
				conn:   serverConn,
				enc:    gob.NewEncoder(serverConn),
			},
		},
	}

	readCommand := func() {
		t.Helper()

		m := new(Message)
		if err := dec.Decode(m); err != nil {
			t.Fatal(err)
		}
		if len(m.Commands) != 1 {
			t.Fatalf("received %d commands, want 1", len(m.Commands))
		}
	}

	sendAndRead := func() {
		done := make(chan struct{})
		go func() {
			defer close(done)
			readCommand()
		}()
		s.sendCommands("")
		<-done
	}

	sendAndRead()

	if got := s.GetCommand(1).Issued; got != 1 {
		t.Fatalf("issued after first send = %d, want 1", got)
	}

	s.clients["client"].maxCommandID = 0
	sendAndRead()

	if got := s.GetCommand(1).Issued; got != 2 {
		t.Fatalf("issued after reconnect = %d, want 2", got)
	}
}

func TestOnceCommandReachesLateClient(t *testing.T) {
	s := &Server{commands: map[int]*Command{
		1: {ID: 1, Command: []string{"once"}, Once: true},
		2: {ID: 2, Command: []string{"always"}},
	}}

	// posted with no client connected
	s.sendCommands("")

	c, dec := testClient(t, s, "client")
	done := make(chan map[int]*Command)
	go func() { done <- readCommands(dec) }()
	s.sendCommands("client")
	if got := <-done; len(got) != 2 {
		t.Fatalf("client got %v when it connected, want commands 1 and 2", got)
	}

	// the client reconnects and must not run the once command again
	c.maxCommandID = 0
	go func() { done <- readCommands(dec) }()
	s.sendCommands("client")
	if got := <-done; len(got) != 1 || got[2] == nil {
		t.Fatalf("client got %v after a reconnect, want only command 2", got)
	}
}

func TestDestroyStopsServerGoroutines(t *testing.T) {
	ignore := goleak.IgnoreCurrent()

	s := newTestServer(t, t.TempDir(), "ns")
	// let clientReaper reach its wait, so that Destroy must interrupt it
	time.Sleep(10 * time.Millisecond)
	s.Destroy()

	goleak.VerifyNone(t, ignore)
}

func TestDestroyReapsSilentTCPClient(t *testing.T) {
	s, err := newServer(t.TempDir(), "ns", nil, 10*time.Millisecond, 50*time.Millisecond)
	if err != nil {
		t.Fatalf("newServer: %v", err)
	}
	s.UseVMs = false

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()

	if err := s.Listen(port); err != nil {
		t.Fatalf("Listen(%d): %v", port, err)
	}

	conn, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })

	if _, err := io.WriteString(conn, "RON"); err != nil {
		t.Fatal(err)
	}
	var magic [3]byte
	if _, err := io.ReadFull(conn, magic[:]); err != nil || string(magic[:]) != "RON" {
		t.Fatalf("read magic bytes = %q, %v", magic, err)
	}

	m := &Message{
		Type:    MESSAGE_CLIENT,
		UUID:    "c6a2a0f4-5f0e-4b8e-9d5c-2f0b1c9e7a31",
		Client:  &Client{UUID: "c6a2a0f4-5f0e-4b8e-9d5c-2f0b1c9e7a31"},
		Version: "v1",
	}
	if err := gob.NewEncoder(conn).Encode(m); err != nil {
		t.Fatal(err)
	}

	polltest.Until(t, "one client", func() bool { return s.Clients() == 1 })

	done := make(chan struct{})
	go func() {
		defer close(done)
		s.Destroy()
	}()

	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("Destroy did not return while a silent TCP client was connected")
	}
}

// Bug: Destroy closed the response queue while the handler of a reaped client
// sent to it, and that stopped the process.
func TestDestroyDuringHeartbeat(t *testing.T) {
	s := newCCTestServer()
	s.UseVMs = false
	s.path = t.TempDir()
	// no response handler reads the queue, so the handler waits in the send
	s.responses = make(chan *Client)

	c, p, err := handshakePipe(t, s, "", clientHello(sessionUUID), "")
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}
	done := startSession(t, s, c)

	p.send(t, &Message{Type: MESSAGE_CLIENT, UUID: sessionUUID, Client: &Client{UUID: sessionUUID}})
	expire(s, c)
	s.reapClients()

	destroyed := make(chan struct{})
	go func() {
		defer close(destroyed)
		s.Destroy()
	}()

	// do not take the message before Destroy gets to the queue
	polltest.Until(t, "Destroy returns or waits for the send", func() bool {
		select {
		case <-destroyed:
			return true
		default:
		}
		if s.responsesLock.TryRLock() {
			s.responsesLock.RUnlock()
			return false
		}
		return true
	})

	polltest.Within(t, "Destroy", func() {
		// Destroy closes the queue
		for range s.responses {
		}
		<-destroyed
	})
	waitHandler(t, done)

	// the handler can also get to the queue after Destroy closed it
	s.queueResponse(&Client{UUID: sessionUUID})
}

// A client that sees a command's response count go up must be able to read
// that response from disk: cc users poll "cc commands" and then read the
// response files. A large stdout widens the window between the two.
func TestResponseCountedOnlyAfterFilesWritten(t *testing.T) {
	s := &Server{
		path:        t.TempDir(),
		commands:    map[int]*Command{1: {ID: 1}},
		clients:     map[string]*client{},
		responses:   make(chan *Client, 1),
		handlerDone: make(chan struct{}),
	}
	go s.responseHandler()
	defer func() {
		close(s.responses)
		<-s.handlerDone
	}()

	stdout := strings.Repeat("x", 64<<20)
	s.responses <- &Client{
		UUID:      "client",
		Responses: []*Response{{ID: 1, Stdout: stdout, Stderr: "oops", ExitCode: 3, RecordExitCode: true}},
	}

	// spin rather than sleep so the check runs as soon as the count moves
	deadline := time.Now().Add(10 * time.Second)
	for len(s.GetCommand(1).CheckedIn) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("response was never counted")
		}
	}

	dir := filepath.Join(s.responsePath(nil), "1", "client")
	code, err := os.ReadFile(filepath.Join(dir, "exitcode"))
	if err != nil || string(code) != "3" {
		t.Errorf("exitcode after check-in = %q, %v; want \"3\"", code, err)
	}
	out, err := os.ReadFile(filepath.Join(dir, "stdout"))
	if err != nil || len(out) != len(stdout) {
		t.Errorf("stdout after check-in has %d bytes, %v; want %d", len(out), err, len(stdout))
	}
	errOut, err := os.ReadFile(filepath.Join(dir, "stderr"))
	if err != nil || string(errOut) != "oops" {
		t.Errorf("stderr after check-in = %q, %v; want \"oops\"", errOut, err)
	}
}

// dialGuest connects to s over TCP the way miniccc does and completes the
// handshake.
func dialGuest(t *testing.T, s *Server, uuid string) (net.Conn, *gob.Encoder, *gob.Decoder) {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()

	if err := s.Listen(port); err != nil {
		t.Fatalf("Listen(%d): %v", port, err)
	}

	conn, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })

	if _, err := io.WriteString(conn, "RON"); err != nil {
		t.Fatal(err)
	}
	var magic [3]byte
	if _, err := io.ReadFull(conn, magic[:]); err != nil || string(magic[:]) != "RON" {
		t.Fatalf("read magic bytes = %q, %v", magic, err)
	}

	enc, dec := gob.NewEncoder(conn), gob.NewDecoder(conn)
	m := &Message{Type: MESSAGE_CLIENT, UUID: uuid, Client: &Client{UUID: uuid}, Version: "v1"}
	if err := enc.Encode(m); err != nil {
		t.Fatal(err)
	}

	polltest.Until(t, "one client", func() bool { return s.Clients() == 1 })

	return conn, enc, dec
}

// waitClosed waits for the server to drop the guest connection.
func waitClosed(conn net.Conn) {
	conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	io.Copy(io.Discard, conn)
}

// A guest must not be able to write outside the response folder by choosing
// the name of a file it uploads.
func TestGuestFileUploadCannotEscapeResponseDir(t *testing.T) {
	outer := t.TempDir()
	base := filepath.Join(outer, "base")
	if err := os.Mkdir(base, 0o755); err != nil {
		t.Fatal(err)
	}

	s := newTestServer(t, base, "ns")
	s.UseVMs = false
	defer s.Destroy()

	conn, enc, _ := dialGuest(t, s, "c6a2a0f4-5f0e-4b8e-9d5c-2f0b1c9e7a31")

	f := &File{ID: 1, Name: "../../../../../pwned", Perm: 0o644, Data: []byte("evil"), EOF: true}
	if err := enc.Encode(&Message{Type: MESSAGE_FILE, File: f}); err != nil {
		t.Fatal(err)
	}

	waitClosed(conn)
	mustNotExist(t, filepath.Join(outer, "pwned"))
}

// Bug: a name for the folder of the guest put a file in the place of that
// folder, or a temporary file next to the folders of the guests.
func TestRecvFileRejectsNameOfClientFolder(t *testing.T) {
	for _, name := range []string{".", "./", "x/.."} {
		for _, eof := range []bool{true, false} {
			s := newTestServer(t, t.TempDir(), "ns")
			t.Cleanup(s.Destroy)

			f := &File{ID: 1, Name: name, Perm: 0o644, Data: []byte("x"), EOF: eof}
			err := s.recvFile(sessionUUID, f, map[string]string{})
			if err == nil || !strings.Contains(err.Error(), "invalid file name") {
				t.Errorf("recvFile of %q with EOF %v: error = %v, want invalid file name", name, eof, err)
			}
			mustNotExist(t, filepath.Join(s.responsePath(nil), "1"))
		}
	}
}

// A guest must not be able to make the server read files outside its files
// folder by asking for a name containing "..".
func TestGuestFileRequestCannotEscapeFilesDir(t *testing.T) {
	outer := t.TempDir()
	base := filepath.Join(outer, "base")
	if err := os.Mkdir(base, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outer, "secret"), []byte("hunter2"), 0o600); err != nil {
		t.Fatal(err)
	}

	s := newTestServer(t, base, "ns")
	s.UseVMs = false
	defer s.Destroy()

	conn, enc, dec := dialGuest(t, s, "c6a2a0f4-5f0e-4b8e-9d5c-2f0b1c9e7a31")

	if err := enc.Encode(&Message{Type: MESSAGE_FILE, File: &File{Name: "../../secret"}}); err != nil {
		t.Fatal(err)
	}

	conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	for {
		var m Message
		if err := dec.Decode(&m); err != nil {
			return
		}
		if m.File != nil && strings.Contains(string(m.File.Data), "hunter2") {
			t.Fatalf("server sent a file from outside its files folder: %q", m.File.Name)
		}
	}
}

// A link in the files folder that points outside it must not let a guest read
// the target, but a link that stays inside still works.
func TestGuestFileRequestCannotFollowLinkOutOfFilesDir(t *testing.T) {
	outer := t.TempDir()
	base := filepath.Join(outer, "base")
	outside := filepath.Join(outer, "outside")
	for _, d := range []string{base, outside} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for p, data := range map[string]string{
		filepath.Join(outside, "secret"): "hunter2",
		filepath.Join(base, "real"):      "inside-data",
	} {
		if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for link, target := range map[string]string{"link": outside, "filelink": filepath.Join(outside, "secret"), "inlink": "real"} {
		if err := os.Symlink(target, filepath.Join(base, link)); err != nil {
			testenv.Skipf(t, "symlinks unsupported: %v", err)
		}
	}

	// the server drops a guest whose request fails, so ask on a fresh server
	// each time; "" means the request must not return any data
	for name, want := range map[string]string{"link/secret": "", "filelink": "", "inlink": "inside-data"} {
		func() {
			s := newTestServer(t, base, "ns")
			s.UseVMs = false
			defer s.Destroy()

			conn, enc, dec := dialGuest(t, s, "c6a2a0f4-5f0e-4b8e-9d5c-2f0b1c9e7a31")
			defer conn.Close()

			if err := enc.Encode(&Message{Type: MESSAGE_FILE, File: &File{Name: name}}); err != nil {
				t.Fatal(err)
			}

			conn.SetReadDeadline(time.Now().Add(2 * time.Second))
			var got string
			for {
				var m Message
				if err := dec.Decode(&m); err != nil {
					break
				}
				if m.File != nil {
					got += string(m.File.Data)
				}
			}
			if got != want {
				t.Errorf("request %q: got %q, want %q", name, got, want)
			}
		}()
	}
}

// A namespace's file command can name a file in the files folder above the
// namespace folder, such as "../shared". The guest asks for that name, and the
// server must still send it.
func TestGuestFileRequestInFilesDirOutsideSubpath(t *testing.T) {
	base := t.TempDir()
	if err := os.WriteFile(filepath.Join(base, "shared"), []byte("shared-data"), 0o644); err != nil {
		t.Fatal(err)
	}

	s := newTestServer(t, base, "ns")
	s.UseVMs = false
	defer s.Destroy()

	cmd, err := s.NewFilesSendCommand([]string{"../shared"})
	if err != nil || len(cmd.FilesSend) != 1 {
		t.Fatalf("NewFilesSendCommand = %v, %v", cmd, err)
	}

	conn, enc, dec := dialGuest(t, s, "0b8c5e0e-6f43-4d0e-a3a5-6a1f6c2f8d10")
	defer conn.Close() // runs before the deferred s.Destroy

	if err := enc.Encode(&Message{Type: MESSAGE_FILE, File: &File{Name: cmd.FilesSend[0]}}); err != nil {
		t.Fatal(err)
	}

	conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	for {
		var m Message
		if err := dec.Decode(&m); err != nil {
			t.Fatalf("server did not send %q: %v", cmd.FilesSend[0], err)
		}
		if m.File != nil && strings.Contains(string(m.File.Data), "shared-data") {
			return
		}
	}
}

// A guest that sends a message without the payload its type requires must
// only lose its own connection, not crash the server.
func TestGuestMessageWithoutPayloadDropsGuest(t *testing.T) {
	for _, typ := range []Type{MESSAGE_FILE, MESSAGE_CLIENT} {
		t.Run(typ.String(), func(t *testing.T) {
			s := newTestServer(t, t.TempDir(), "ns")
			s.UseVMs = false
			defer s.Destroy()

			conn, enc, _ := dialGuest(t, s, "c6a2a0f4-5f0e-4b8e-9d5c-2f0b1c9e7a31")

			if err := enc.Encode(&Message{Type: typ}); err != nil {
				t.Fatal(err)
			}

			waitClosed(conn)

			polltest.Until(t, "no clients", func() bool { return s.Clients() == 0 })
		})
	}
}

// GetExitCode is called from the cc exitcode command while clients connect
// and disconnect.
func TestGetExitCodeWhileClientsChange(t *testing.T) {
	s := newTestServer(t, t.TempDir(), "ns")
	defer s.Destroy()

	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}

			uuid := strconv.Itoa(i)
			s.clientLock.Lock()
			s.clients[uuid] = &client{Client: &Client{UUID: uuid, Hostname: "h" + uuid}}
			delete(s.clients, uuid)
			s.clientLock.Unlock()
		}
	}()

	for i := 0; i < 2000; i++ {
		s.GetExitCode(1, "nosuchhost")
	}

	close(stop)
	<-done
}

// drainConn returns the server end of a pipe whose peer reads and discards
// everything the server sends.
func drainConn(t *testing.T) net.Conn {
	t.Helper()

	a, b := net.Pipe()
	t.Cleanup(func() { a.Close(); b.Close() })
	go io.Copy(io.Discard, b)

	return a
}

func newGuestClient(uuid string, conn net.Conn) *client {
	return &client{
		Client:          &Client{UUID: uuid},
		conn:            conn,
		enc:             gob.NewEncoder(conn),
		dec:             gob.NewDecoder(conn),
		pipeReaders:     make(map[string]*miniplumber.Reader),
		pipeWriters:     make(map[string]chan<- string),
		cancelHeartbeat: make(chan struct{}),
	}
}

// A client that the reaper expires must release its plumber readers just as
// if it had disconnected.
func TestReaperReleasesExpiredClientPipes(t *testing.T) {
	s, err := newServer(t.TempDir(), "ns", nil, 10*time.Millisecond, 50*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	s.UseVMs = false
	defer s.Destroy()

	c := newGuestClient("c1", drainConn(t))
	r := &miniplumber.Reader{C: make(chan string), Done: make(chan struct{})}
	c.pipeReaders["foo"] = r

	s.clientLock.Lock()
	s.clients["c1"] = c
	s.clientLock.Unlock()

	select {
	case <-r.Done:
	case <-time.After(5 * time.Second):
		t.Fatal("expired client's plumber reader was not closed")
	}
}

// The handler of a dropped connection must not evict the client that has
// since reconnected under the same UUID.
func TestOldHandlerDoesNotEvictReconnectedClient(t *testing.T) {
	s := newTestServer(t, t.TempDir(), "ns")
	s.UseVMs = false
	defer s.Destroy()

	// the old connection was already reaped, so it is not in s.clients
	oldLocal, oldRemote := net.Pipe()
	go io.Copy(io.Discard, oldRemote)
	old := newGuestClient("c1", oldLocal)

	fresh := newGuestClient("c1", drainConn(t))
	s.clientLock.Lock()
	s.clients["c1"] = fresh
	s.clientLock.Unlock()
	defer s.removeClient(fresh)

	done := make(chan struct{})
	go func() {
		defer close(done)
		s.clientHandler(old)
	}()

	oldRemote.Close()
	<-done

	s.clientLock.Lock()
	got := s.clients["c1"]
	s.clientLock.Unlock()

	if got != fresh {
		t.Fatal("old handler removed the reconnected client")
	}
}

// A handler still dispatching pipe messages for a client the reaper dropped
// must not send to or close a writer the drop already closed.
func TestPipeMessagesAfterDropDoNotPanic(t *testing.T) {
	s := newTestServer(t, t.TempDir(), "ns")
	s.UseVMs = false
	defer s.Destroy()

	c := newGuestClient("c1", drainConn(t))
	c.pipeWriters["foo"] = make(chan string, 1)

	s.clientLock.Lock()
	s.clients["c1"] = c
	s.clientLock.Unlock()
	s.removeClient(c)

	p := miniplumber.New(nil)
	c.pipeHandler(p, &Message{Pipe: "foo", PipeMode: PIPE_DATA, PipeData: "x"})
	c.pipeHandler(p, &Message{Pipe: "foo", PipeMode: PIPE_CLOSE_WRITER})
}

// A pipe write stalled on a consumer that never reads must not block the
// reaper, and with it every client lookup, when the client expires.
func TestReaperNotBlockedByStalledPipeWrite(t *testing.T) {
	s, err := newServer(t.TempDir(), "ns", nil, 10*time.Millisecond, 50*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	s.UseVMs = false
	defer s.Destroy()

	c := newGuestClient("c1", drainConn(t))
	c.pipeWriters["foo"] = make(chan string) // never read

	s.clientLock.Lock()
	s.clients["c1"] = c
	s.clientLock.Unlock()

	sent := make(chan struct{})
	go func() {
		defer close(sent)
		c.pipeHandler(miniplumber.New(nil), &Message{Pipe: "foo", PipeMode: PIPE_DATA, PipeData: "x"})
	}()

	reaped := make(chan struct{})
	go func() {
		defer close(reaped)
		for s.Clients() != 0 {
			time.Sleep(time.Millisecond)
		}
	}()

	for _, ch := range []chan struct{}{reaped, sent} {
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Fatal("reaper blocked by a stalled pipe write")
		}
	}
}

// Consecutive guest commands reuse a stdin pipe: the guest closes its reader
// and immediately opens a new one. The server must register the new reader
// and must not tell the guest to close it.
func TestPipeReaderReopenedAfterClose(t *testing.T) {
	local, remote := net.Pipe()
	defer local.Close()
	defer remote.Close()

	msgs := make(chan *Message, 16)
	go func() {
		dec := gob.NewDecoder(remote)
		for {
			var m Message
			if err := dec.Decode(&m); err != nil {
				return
			}
			msgs <- &m
		}
	}()

	c := newGuestClient("c1", local)
	defer c.closePipes()
	p := miniplumber.New(nil)

	c.pipeHandler(p, &Message{Pipe: "foo", PipeMode: PIPE_NEW_READER})
	c.pipeHandler(p, &Message{Pipe: "foo", PipeMode: PIPE_CLOSE_READER})
	c.pipeHandler(p, &Message{Pipe: "foo", PipeMode: PIPE_NEW_READER})

	timeout := time.After(200 * time.Millisecond)
	for done := false; !done; {
		select {
		case m := <-msgs:
			if m.PipeMode == PIPE_CLOSE_READER {
				t.Fatal("server closed the guest's reopened reader")
			}
		case <-timeout:
			done = true
		}
	}

	c.pipeLock.Lock()
	r, ok := c.pipeReaders["foo"]
	c.pipeLock.Unlock()
	if !ok {
		t.Fatal("reopened reader was not registered")
	}
	select {
	case <-r.Done:
		t.Fatal("reopened reader is closed")
	default:
	}
}

// Bug: when the host deleted a pipe during a write to the guest, the guest got
// empty values from the closed channel of the reader.
func TestDeletedPipeSendsNoEmptyValue(t *testing.T) {
	// one reader selects between two ready channels, so it can hide the bug
	const pipes = 40

	local, remote := net.Pipe()
	t.Cleanup(func() { local.Close(); remote.Close() })

	c := newGuestClient("c1", local)
	t.Cleanup(c.closePipes)
	p := miniplumber.New(nil)

	for i := range pipes {
		name := strconv.Itoa(i)
		c.pipeHandler(p, &Message{Pipe: name, PipeMode: PIPE_NEW_READER})
		p.Write(name, "value")
	}
	all := p.Pipes()

	polltest.Until(t, "each reader waits in sendMessage", func() bool {
		return goroutinesIn("(*client).sendMessage") == pipes
	})

	for _, pipe := range all {
		if err := p.PipeDelete(pipe.Name()); err != nil {
			t.Fatal(err)
		}
	}
	polltest.Until(t, "each pipe has no reader", func() bool {
		return !slices.ContainsFunc(all, func(pipe *miniplumber.Pipe) bool { return pipe.NumReaders() != 0 })
	})

	remote.SetReadDeadline(time.Now().Add(5 * time.Second))
	dec := gob.NewDecoder(remote)
	for closed := 0; closed < pipes; {
		var m Message
		if err := dec.Decode(&m); err != nil {
			t.Fatalf("read after %d closed pipes: %v", closed, err)
		}

		switch {
		case m.PipeMode == PIPE_CLOSE_READER:
			closed++
		case m.PipeData == "":
			t.Fatalf("the guest got an empty value for pipe %v", m.Pipe)
		}
	}
}

// A link that does not resolve must not pass the files folder check: its
// target could appear between the check and the open. A missing name with no
// link in it still passes, so SendFile can report it.
func TestInFilesDirRejectsDanglingLinks(t *testing.T) {
	outer := t.TempDir()
	dir := filepath.Join(outer, "files")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "real"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	for link, target := range map[string]string{
		"dangling":    filepath.Join(outer, "not-yet"),
		"danglingdir": filepath.Join(outer, "no-dir-yet"),
		"inlink":      "real",
	} {
		if err := os.Symlink(target, filepath.Join(dir, link)); err != nil {
			testenv.Skipf(t, "symlinks unsupported: %v", err)
		}
	}
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}

	for name, want := range map[string]bool{
		"real":             true,
		"inlink":           true,
		"missing":          true,
		"sub/missing":      true,
		"dangling":         false,
		"danglingdir/file": false,
		"../outside":       false,
	} {
		if got := inFilesDir(dir, root, filepath.Join(dir, name)); got != want {
			t.Errorf("inFilesDir(%q) = %v, want %v", name, got, want)
		}
	}
}

// A write to a client that does not read must time out and close the
// connection, so the handler can drop the client.
func TestSendMessageTimesOutOnStuckClient(t *testing.T) {
	a, b := net.Pipe()
	t.Cleanup(func() { a.Close(); b.Close() })
	c := newGuestClient("stuck", a)
	c.writeTimeout = 100 * time.Millisecond

	done := make(chan error, 1)
	go func() { done <- c.sendMessage(&Message{Type: MESSAGE_HEARTBEAT}) }()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("sendMessage to a stuck client succeeded")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("sendMessage to a stuck client did not return")
	}

	b.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := b.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("peer read = %v, want EOF after the connection closed", err)
	}
}

// One stuck client must not hold clientLock for longer than the write limit.
func TestRouteStuckClientReleasesLock(t *testing.T) {
	s := newCCTestServer()
	a, b := net.Pipe()
	t.Cleanup(func() { a.Close(); b.Close() })
	c := newGuestClient("stuck", a)
	c.writeTimeout = 100 * time.Millisecond
	c.maxCommandID = -1 // route skips clients that are up to date
	s.clients["stuck"] = c

	done := make(chan struct{})
	go func() {
		s.route(&Message{Type: MESSAGE_HEARTBEAT, UUID: "stuck"})()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("route did not return for a stuck client")
	}
}

// checkStuckWriteKeepsLockFree runs blocked, waits until it holds the write of
// the stuck client, and checks that the client list stays usable. Then it closes the
// connection and checks that blocked returns.
func checkStuckWriteKeepsLockFree(t *testing.T, s *Server, c *client, peer net.Conn, blocked func()) {
	t.Helper()

	done := make(chan struct{})
	go func() {
		blocked()
		close(done)
	}()

	// the write is stuck when writeMu stays locked
	polltest.Until(t, "the write to start", func() bool {
		if c.writeMu.TryLock() {
			c.writeMu.Unlock()
			return false
		}
		return true
	})

	ok := make(chan struct{})
	go func() {
		s.HasClient("stuck")
		s.AutoUpdate()
		close(ok)
	}()

	select {
	case <-ok:
	case <-time.After(2 * time.Second):
		t.Fatal("the client list is blocked by a write to a stuck client")
	}

	peer.Close()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the send did not end after the connection closed")
	}
}

// A write to a stuck client must not hold clientLock, even before the write
// limit.
func TestRouteStuckClientDoesNotHoldLock(t *testing.T) {
	s := newCCTestServer()
	a, b := net.Pipe()
	t.Cleanup(func() { a.Close(); b.Close() })
	c := newGuestClient("stuck", a)
	c.maxCommandID = -1 // route skips clients that are up to date
	s.clients["stuck"] = c

	// no UUID, so route sends to all clients
	checkStuckWriteKeepsLockFree(t, s, c, b, func() {
		s.route(&Message{Type: MESSAGE_HEARTBEAT})()
	})
}

// ListenUFS sends UFS_OPEN to the client, and that must not hold clientLock.
func TestListenUFSStuckClientDoesNotHoldLock(t *testing.T) {
	s := newCCTestServer()
	a, b := net.Pipe()
	t.Cleanup(func() { a.Close(); b.Close() })
	c := newGuestClient("stuck", a)
	s.clients["stuck"] = c

	checkStuckWriteKeepsLockFree(t, s, c, b, func() {
		s.ListenUFS("stuck")
	})
}

// A write to a stuck client must not hold commandLock, even before the write
// limit. Command users for the other clients must not wait for it.
func TestSendCommandsStuckClientDoesNotHoldCommandLock(t *testing.T) {
	s := newCCTestServer()
	s.UseVMs = false
	a, b := net.Pipe()
	t.Cleanup(func() { a.Close(); b.Close() })
	stuck := newGuestClient("stuck", a)
	s.clients["stuck"] = stuck
	s.clients["other"] = newGuestClient("other", drainConn(t))
	id := s.NewCommand(&Command{Command: []string{"true"}})

	// NewCommand started a sendCommands. It is stuck on the first write.
	polltest.Until(t, "the write to start", func() bool {
		if stuck.writeMu.TryLock() {
			stuck.writeMu.Unlock()
			return false
		}
		return true
	})

	ok := make(chan struct{})
	go func() {
		s.commandCheckIn(id, "other")
		s.NewCommand(&Command{Command: []string{"false"}})
		s.GetCommand(id)
		s.DeleteCommand(id)
		close(ok)
	}()

	select {
	case <-ok:
	case <-time.After(2 * time.Second):
		t.Fatal("the command list is blocked by a write to a stuck client")
	}
}

// A command that clients delete during a write must not stop the server.
func TestSendCommandsDeleteDuringWrite(t *testing.T) {
	s := newCCTestServer()
	s.UseVMs = false
	a, b := net.Pipe()
	t.Cleanup(func() { a.Close(); b.Close() })
	c := newGuestClient("slow", a)
	s.clients["slow"] = c
	id := s.NewCommand(&Command{Command: []string{"true"}})

	polltest.Until(t, "the write to start", func() bool {
		if c.writeMu.TryLock() {
			c.writeMu.Unlock()
			return false
		}
		return true
	})

	s.DeleteCommand(id)

	// let the write finish, then wait for it
	go io.Copy(io.Discard, b)
	s.routeLock.Lock()
	s.routeLock.Unlock()
}

// cc clear commands sets the ID counter back, so a new command can get the ID
// of a command that is on the wire. The write must not count for the new one.
func TestSendCommandsNewCommandWithSameIDDuringWrite(t *testing.T) {
	s := newCCTestServer()
	s.UseVMs = false
	a, b := net.Pipe()
	t.Cleanup(func() { a.Close(); b.Close() })
	c := newGuestClient("slow", a)
	s.clients["slow"] = c
	id := s.NewCommand(&Command{Command: []string{"true"}})

	polltest.Until(t, "the write to start", func() bool {
		if c.writeMu.TryLock() {
			c.writeMu.Unlock()
			return false
		}
		return true
	})

	s.commandLock.Lock()
	next := &Command{ID: id, Serial: s.commands[id].Serial + 1}
	s.commands[id] = next
	s.commandLock.Unlock()

	// let the write finish, then wait for it
	go io.Copy(io.Discard, b)
	s.routeLock.Lock()
	s.routeLock.Unlock()

	s.commandLock.Lock()
	defer s.commandLock.Unlock()
	if next.Issued != 0 {
		t.Fatalf("write of the old command counted for the new one: Issued = %v", next.Issued)
	}
}
