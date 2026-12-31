// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package ron

import (
	"bytes"
	"crypto/sha256"
	"encoding/gob"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/miniplumber"
	"github.com/sandia-minimega/minimega/v2/internal/polltest"
)

const sessionUUID = "0b8a5a3e-6f2d-4c1b-9e7a-3d5f1c2b4a69"

// sessionVM is a ron.VM with a namespace, tags, and info fields. It records
// each SetCCActive and SetTag call.
type sessionVM struct {
	ccFakeVM

	namespace string
	info      map[string]string

	tagMu sync.Mutex
	tags  map[string]string
	set   map[string]string
}

func newSessionVM(uuid string) *sessionVM {
	return &sessionVM{
		ccFakeVM: ccFakeVM{uuid: uuid},
		info:     map[string]string{},
		tags:     map[string]string{},
		set:      map[string]string{},
	}
}

func (vm *sessionVM) GetNamespace() string { return vm.namespace }

func (vm *sessionVM) GetTags() map[string]string {
	vm.tagMu.Lock()
	defer vm.tagMu.Unlock()

	res := map[string]string{}
	for k, v := range vm.tags {
		res[k] = v
	}
	return res
}

func (vm *sessionVM) SetTag(k, v string) {
	vm.tagMu.Lock()
	defer vm.tagMu.Unlock()

	vm.set[k] = v
}

func (vm *sessionVM) Info(k string) (string, error) {
	if v, ok := vm.info[k]; ok {
		return v, nil
	}
	return "", fmt.Errorf("invalid info field: %v", k)
}

// setTags returns the tags that the server set with SetTag.
func (vm *sessionVM) setTags() map[string]string {
	vm.tagMu.Lock()
	defer vm.tagMu.Unlock()

	res := map[string]string{}
	for k, v := range vm.set {
		res[k] = v
	}
	return res
}

// ccCalls returns a copy of the SetCCActive calls that vm recorded.
func ccCalls(vm *ccFakeVM) []bool {
	vm.mu.Lock()
	defer vm.mu.Unlock()

	return append([]bool(nil), vm.calls...)
}

// waitCCCalls waits until the SetCCActive calls of vm are want.
func waitCCCalls(t *testing.T, vm *ccFakeVM, want ...bool) {
	t.Helper()

	var got []bool
	defer func() {
		if t.Failed() {
			t.Logf("SetCCActive calls = %v, want %v", got, want)
		}
	}()
	polltest.Until(t, fmt.Sprintf("SetCCActive calls %v", want), func() bool {
		got = ccCalls(vm)
		return reflect.DeepEqual(got, want)
	})
}

// newSessionServer returns a server for tests that run client handlers. It has
// a response handler but no client reaper. Cleanup closes the listeners and
// stops the response handler.
func newSessionServer(t *testing.T, vms ...VM) *Server {
	t.Helper()

	s := newCCTestServer(vms...)
	s.path = t.TempDir()
	s.conns = map[string]net.Conn{}
	s.serials = map[string]uint64{}
	s.listeners = map[string]net.Listener{}
	s.handlerDone = make(chan struct{})

	go s.responseHandler()

	t.Cleanup(func() {
		s.listenersLock.Lock()
		for _, ln := range s.listeners {
			ln.Close()
		}
		s.listenersLock.Unlock()

		polltest.Until(t, "the listeners to close", func() bool {
			s.listenersLock.Lock()
			defer s.listenersLock.Unlock()
			return len(s.listeners) == 0
		})

		close(s.responses)
		<-s.handlerDone
	})

	return s
}

// clientHello returns the first message that miniccc sends.
func clientHello(uuid string) Message {
	return Message{
		Type:    MESSAGE_CLIENT,
		UUID:    uuid,
		Version: "v1",
		Client:  &Client{UUID: uuid, Hostname: "guest"},
	}
}

// cccPeer plays miniccc on one end of a connection.
type cccPeer struct {
	conn net.Conn
	enc  *gob.Encoder

	// hello is the handshake reply, set by handshakePipe
	hello *Message

	reply chan *Message // the handshake reply, closed when the peer stops
	msgs  chan *Message // later messages except TUNNEL and HEARTBEAT
	// heartbeats gets a value for a HEARTBEAT when it is empty
	heartbeats chan struct{}

	stop chan struct{}
	done chan struct{}
}

// startPeer writes prefix, the magic bytes, and m to conn, reads the
// handshake reply, and then reads messages until conn closes. Cleanup closes
// conn and waits for the peer to stop.
func startPeer(t *testing.T, conn net.Conn, prefix string, m Message) *cccPeer {
	t.Helper()

	p := &cccPeer{
		conn:       conn,
		enc:        gob.NewEncoder(conn),
		reply:      make(chan *Message, 1),
		msgs:       make(chan *Message, 256),
		heartbeats: make(chan struct{}, 1),
		stop:       make(chan struct{}),
		done:       make(chan struct{}),
	}

	t.Cleanup(func() {
		conn.Close()
		close(p.stop)
		<-p.done
	})

	go func() {
		defer close(p.done)
		defer close(p.msgs)
		defer close(p.reply)

		if _, err := io.WriteString(conn, prefix+"RON"); err != nil {
			return
		}

		var magic [3]byte
		if _, err := io.ReadFull(conn, magic[:]); err != nil || string(magic[:]) != "RON" {
			return
		}

		if err := p.enc.Encode(&m); err != nil {
			return
		}

		dec := gob.NewDecoder(conn)

		var r Message
		if err := dec.Decode(&r); err != nil {
			return
		}
		p.reply <- &r

		for {
			var m Message
			if err := dec.Decode(&m); err != nil {
				return
			}
			if m.Type == MESSAGE_HEARTBEAT {
				select {
				case p.heartbeats <- struct{}{}:
				default:
				}
			}
			if m.Type == MESSAGE_TUNNEL || m.Type == MESSAGE_HEARTBEAT {
				continue
			}

			select {
			case p.msgs <- &m:
			case <-p.stop:
				return
			}
		}
	}()

	return p
}

// waitReply returns the handshake reply.
func (p *cccPeer) waitReply(t *testing.T) *Message {
	t.Helper()

	select {
	case m, ok := <-p.reply:
		if !ok {
			t.Fatal("peer got no handshake reply")
		}
		return m
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the handshake reply")
	}

	return nil
}

func (p *cccPeer) send(t *testing.T, m *Message) {
	t.Helper()

	if err := p.enc.Encode(m); err != nil {
		t.Fatalf("send %v: %v", m.Type, err)
	}
}

// next returns the next message from the server.
func (p *cccPeer) next(t *testing.T) *Message {
	t.Helper()

	select {
	case m, ok := <-p.msgs:
		if !ok {
			t.Fatal("connection closed")
		}
		return m
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for a message")
	}

	return nil
}

// nextOf returns the next message of type typ, skipping other messages.
func (p *cccPeer) nextOf(t *testing.T, typ Type) *Message {
	t.Helper()

	for {
		if m := p.next(t); m.Type == typ {
			return m
		}
	}
}

// noCommands fails the test if a command message arrives within d.
func (p *cccPeer) noCommands(t *testing.T, d time.Duration) {
	t.Helper()

	timeout := time.After(d)
	for {
		select {
		case m, ok := <-p.msgs:
			if ok && m.Type == MESSAGE_COMMAND {
				t.Fatalf("got commands %v, want none", commandIDs(m.Commands))
			}
		case <-timeout:
			return
		}
	}
}

// recvFile reads file messages up to the last chunk of a file or a file error.
func (p *cccPeer) recvFile(t *testing.T) []*Message {
	t.Helper()

	var res []*Message
	for {
		m := p.nextOf(t, MESSAGE_FILE)
		res = append(res, m)
		if m.Error != "" || m.File.EOF {
			return res
		}
	}
}

func commandIDs(cmds map[int]*Command) []int {
	var ids []int
	for id := range cmds {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

// handshakePipe runs s.handshake with expectedUUID against a peer that writes
// prefix, the magic bytes, and m. The handshake fails when it does not complete
// in 5 seconds. When the handshake succeeds, it waits for the reply and removes
// the client on cleanup.
func handshakePipe(t *testing.T, s *Server, prefix string, m Message, expectedUUID string) (*client, *cccPeer, error) {
	t.Helper()

	serverConn, clientConn := net.Pipe()
	t.Cleanup(func() { serverConn.Close() })

	p := startPeer(t, clientConn, prefix, m)

	if err := serverConn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}

	c, err := s.handshake(serverConn, expectedUUID)
	if err != nil {
		serverConn.Close()
		if errors.Is(err, os.ErrDeadlineExceeded) {
			err = fmt.Errorf("handshake did not complete in 5s: %w", err)
		}
		return nil, p, err
	}
	t.Cleanup(func() { s.removeClient(c) })

	if err := serverConn.SetDeadline(time.Time{}); err != nil {
		t.Fatal(err)
	}

	p.hello = p.waitReply(t)

	return c, p, nil
}

// startSession runs clientHandler for c. Cleanup closes the connection and
// waits for the handler to return.
func startSession(t *testing.T, s *Server, c *client) <-chan struct{} {
	t.Helper()

	done := startClientHandler(s, c)
	t.Cleanup(func() {
		c.conn.Close()
		waitHandler(t, done)
	})

	return done
}

func mustReadFile(t *testing.T, path string) string {
	t.Helper()

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestHandshakeSkipsBytesBeforeMagic(t *testing.T) {
	vm := newSessionVM(sessionUUID)
	s := newCCTestServer(vm)

	_, p, err := handshakePipe(t, s, "\x00noiseRO", clientHello(sessionUUID), "")
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}

	if p.hello.Type != MESSAGE_CLIENT || p.hello.Client == nil || p.hello.Client.UUID != sessionUUID {
		t.Fatalf("handshake reply = %+v, want a CLIENT message for %v", p.hello, sessionUUID)
	}
	if !s.HasClient(sessionUUID) {
		t.Fatal("client was not added")
	}
	vm.wantCalls(t, true)
}

func TestHandshakeRejectsClientWithoutVersion(t *testing.T) {
	vm := newSessionVM(sessionUUID)
	s := newCCTestServer(vm)

	m := clientHello(sessionUUID)
	m.Version = ""

	_, _, err := handshakePipe(t, s, "", m, "")
	if !errors.Is(err, errClientTooOld) {
		t.Fatalf("handshake error = %v, want errClientTooOld", err)
	}
	if s.HasClient(sessionUUID) {
		t.Fatal("old client was added")
	}
	vm.wantCalls(t)
}

func TestHandshakeRejectsDuplicateUUID(t *testing.T) {
	vm := newSessionVM(sessionUUID)
	s := newCCTestServer(vm)

	first, _, err := handshakePipe(t, s, "", clientHello(sessionUUID), "")
	if err != nil {
		t.Fatalf("first handshake: %v", err)
	}

	if _, _, err := handshakePipe(t, s, "", clientHello(sessionUUID), ""); err == nil {
		t.Fatal("second handshake with the same UUID succeeded")
	}

	s.clientLock.Lock()
	got := s.clients[sessionUUID]
	s.clientLock.Unlock()
	if got != first {
		t.Fatal("second handshake replaced the first client")
	}
	vm.wantCalls(t, true)
}

func TestHandshakeUnregisteredVM(t *testing.T) {
	t.Run("UseVMs", func(t *testing.T) {
		s := newCCTestServer()

		_, _, err := handshakePipe(t, s, "", clientHello(sessionUUID), "")
		if err == nil || !strings.Contains(err.Error(), "unregistered client") {
			t.Fatalf("handshake error = %v, want unregistered client", err)
		}
		if s.HasClient(sessionUUID) {
			t.Fatal("unregistered client was added")
		}
	})

	t.Run("no VMs", func(t *testing.T) {
		s := newCCTestServer()
		s.UseVMs = false

		if _, _, err := handshakePipe(t, s, "", clientHello(sessionUUID), ""); err != nil {
			t.Fatalf("handshake: %v", err)
		}
		if !s.HasClient(sessionUUID) {
			t.Fatal("client was not added")
		}
	})
}

// The server unmangles a UUID that no VM has, so a guest picks what it parses.
func TestHandshakeShortUUID(t *testing.T) {
	s := newCCTestServer()

	_, _, err := handshakePipe(t, s, "", clientHello("x"), "")
	if err == nil || !strings.Contains(err.Error(), "unregistered client") {
		t.Fatalf("handshake error = %v, want unregistered client", err)
	}
}

// Every later message of a mangled client is unmangled too. A UUID that cannot
// be ends the session before the response is recorded.
func TestMangledClientSendsBadUUID(t *testing.T) {
	for _, bad := range []string{"x", "", "../../escaped"} {
		t.Run(bad, func(t *testing.T) {
			s := newSessionServer(t, newSessionVM(unmangle(sessionUUID)))
			s.commands[1] = &Command{ID: 1}

			c, p, err := handshakePipe(t, s, "", clientHello(sessionUUID), "")
			if err != nil {
				t.Fatalf("handshake: %v", err)
			}
			done := startSession(t, s, c)

			client := &Client{UUID: bad, Responses: []*Response{{ID: 1, Stdout: "x"}}}
			p.send(t, &Message{Type: MESSAGE_CLIENT, UUID: bad, Client: client})
			waitHandler(t, done)

			if got := s.GetCommand(1).CheckedIn; len(got) != 0 {
				t.Errorf("check-ins = %q, want none", got)
			}
			if _, err := os.Stat(s.responsePath(nil)); !os.IsNotExist(err) {
				t.Errorf("a response was recorded: %v", err)
			}
		})
	}
}

func TestHandshakeSetsNamespace(t *testing.T) {
	vm := newSessionVM(sessionUUID)
	vm.namespace = "exp1"
	s := newCCTestServer(vm)

	c, _, err := handshakePipe(t, s, "", clientHello(sessionUUID), "")
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}
	if c.Namespace != "exp1" {
		t.Fatalf("client namespace = %q, want exp1", c.Namespace)
	}
}

func TestHandshakeBindsExpectedUUID(t *testing.T) {
	vm := newSessionVM(sessionUUID)
	s := newCCTestServer(vm)

	m := Message{Type: MESSAGE_CLIENT, Version: "v1", Client: &Client{Hostname: "guest"}}

	c, p, err := handshakePipe(t, s, "", m, sessionUUID)
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}
	if c.UUID != sessionUUID {
		t.Fatalf("client UUID = %q, want %v", c.UUID, sessionUUID)
	}
	if p.hello.UUID != sessionUUID || p.hello.Client.UUID != sessionUUID {
		t.Fatalf("handshake reply UUIDs = %q, %q; want %v", p.hello.UUID, p.hello.Client.UUID, sessionUUID)
	}
	if !s.HasClient(sessionUUID) {
		t.Fatal("client was not added")
	}
	vm.wantCalls(t, true)
}

func TestClientHandlerRecordsHeartbeat(t *testing.T) {
	vm := newSessionVM(sessionUUID)
	s := newSessionServer(t, vm)
	s.subpath = "ns"
	s.commands[1] = &Command{ID: 1, Command: []string{"hostname"}}
	s.commandCounter = 1

	c, p, err := handshakePipe(t, s, "", clientHello(sessionUUID), "")
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}
	startSession(t, s, c)
	expire(s, c)

	p.send(t, &Message{
		Type:    MESSAGE_CLIENT,
		UUID:    sessionUUID,
		Version: "v1",
		Client: &Client{
			UUID:     sessionUUID,
			Hostname: "renamed",
			IPs:      []string{"10.0.0.5"},
			Tags:     map[string]string{"role": "web"},
			Responses: []*Response{
				{ID: 1, Stdout: "out\n", Stderr: "err\n", ExitCode: 3, RecordExitCode: true},
			},
		},
	})

	polltest.Until(t, "the check-in of command 1", func() bool {
		return slices.Contains(s.GetCommand(1).CheckedIn, sessionUUID)
	})

	dir := filepath.Join(s.path, "ns", RESPONSE_PATH, "1", sessionUUID)
	for name, want := range map[string]string{"stdout": "out\n", "stderr": "err\n", "exitcode": "3"} {
		if got := mustReadFile(t, filepath.Join(dir, name)); got != want {
			t.Errorf("%v = %q, want %q", name, got, want)
		}
	}

	got := s.GetClients()[sessionUUID]
	if got == nil || got.Hostname != "renamed" || !reflect.DeepEqual(got.IPs, []string{"10.0.0.5"}) {
		t.Errorf("client after heartbeat = %+v, want hostname renamed and IP 10.0.0.5", got)
	}

	if tags := vm.setTags(); !reflect.DeepEqual(tags, map[string]string{"role": "web"}) {
		t.Errorf("VM tags = %v, want role=web", tags)
	}

	s.reapClients()
	if !s.HasClient(sessionUUID) {
		t.Fatal("reaper removed a client that sent a heartbeat")
	}
}

func TestClientHandlerSkipsEmptyResponseFiles(t *testing.T) {
	vm := newSessionVM(sessionUUID)
	s := newSessionServer(t, vm)
	s.commands[1] = &Command{ID: 1, Command: []string{"true"}}
	s.commandCounter = 1

	c, p, err := handshakePipe(t, s, "", clientHello(sessionUUID), "")
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}
	startSession(t, s, c)

	p.send(t, &Message{
		Type:    MESSAGE_CLIENT,
		UUID:    sessionUUID,
		Version: "v1",
		Client: &Client{
			UUID:      sessionUUID,
			Responses: []*Response{{ID: 1, Stderr: "err", ExitCode: 1}},
		},
	})

	polltest.Until(t, "the check-in of command 1", func() bool {
		return slices.Contains(s.GetCommand(1).CheckedIn, sessionUUID)
	})

	dir := filepath.Join(s.responsePath(nil), "1", sessionUUID)
	if got := mustReadFile(t, filepath.Join(dir, "stderr")); got != "err" {
		t.Errorf("stderr = %q, want err", got)
	}
	mustNotExist(t, filepath.Join(dir, "stdout"))
	mustNotExist(t, filepath.Join(dir, "exitcode"))
}

func TestClientHandlerReceivesFiles(t *testing.T) {
	vm := newSessionVM(sessionUUID)
	s := newSessionServer(t, vm)
	s.subpath = "ns"

	c, p, err := handshakePipe(t, s, "", clientHello(sessionUUID), "")
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}
	done := startSession(t, s, c)

	dir := filepath.Join(s.path, "ns", RESPONSE_PATH, "4", sessionUUID)

	t.Run("chunks", func(t *testing.T) {
		path := filepath.Join(dir, "tmp", "out.bin")

		var offset int64
		for i, part := range []string{"first-", "middle-", "last"} {
			p.send(t, &Message{Type: MESSAGE_FILE, UUID: sessionUUID, File: &File{
				ID: 4, Name: "tmp/out.bin", Perm: 0o700, Data: []byte(part), Offset: offset, EOF: i == 2,
			}})
			offset += int64(len(part))

			if i == 0 {
				polltest.Until(t, "a temporary file", func() bool {
					m := partials(t, filepath.Dir(path))
					if len(m) != 1 {
						return false
					}
					data, err := os.ReadFile(m[0])
					return err == nil && string(data) == "first-"
				})
				mustNotExist(t, path)
			}
		}

		polltest.Until(t, path, func() bool {
			data, err := os.ReadFile(path)
			return err == nil && string(data) == "first-middle-last"
		})
		if m := partials(t, filepath.Dir(path)); len(m) != 0 {
			t.Fatalf("temporary files remain: %v", m)
		}
		mustHaveMode(t, path, 0o700)
	})

	t.Run("one chunk", func(t *testing.T) {
		p.send(t, &Message{Type: MESSAGE_FILE, UUID: sessionUUID, File: &File{
			ID: 4, Name: "single.txt", Perm: 0o700, Data: []byte("whole"), EOF: true,
		}})

		path := filepath.Join(dir, "single.txt")
		polltest.Until(t, path, func() bool {
			data, err := os.ReadFile(path)
			return err == nil && string(data) == "whole"
		})
		mustNotExist(t, path+".partial")
		mustHaveMode(t, path, 0o700)
	})

	// Bug: the server took the only chunk of an empty file as a request.
	t.Run("empty file", func(t *testing.T) {
		p.send(t, &Message{Type: MESSAGE_FILE, UUID: sessionUUID, File: &File{
			ID: 4, Name: "empty.txt", Perm: 0o700, Data: []byte{}, EOF: true,
		}})

		// the first file message must be the answer to this request
		p.send(t, &Message{Type: MESSAGE_FILE, UUID: sessionUUID, File: &File{Name: "missing"}})
		if m := p.nextOf(t, MESSAGE_FILE); m.File.Name != "missing" {
			t.Fatalf("the server answered the upload with %+v and error %q", m.File, m.Error)
		}

		path := filepath.Join(dir, "empty.txt")
		if got := mustReadFile(t, path); got != "" {
			t.Errorf("empty file = %q", got)
		}
		mustHaveMode(t, path, 0o700)
	})

	// this ends the session, so it is the last case
	t.Run("parent is a file", func(t *testing.T) {
		p.send(t, &Message{Type: MESSAGE_FILE, UUID: sessionUUID, File: &File{
			ID: 4, Name: "unfinished", Perm: 0o700, Data: []byte("part"),
		}})
		polltest.Until(t, "a temporary file", func() bool { return len(partials(t, dir)) == 1 })

		p.send(t, &Message{Type: MESSAGE_FILE, UUID: sessionUUID, File: &File{
			ID: 4, Name: "single.txt/x", Perm: 0o700, Data: []byte("x"), EOF: true,
		}})
		waitHandler(t, done)

		if m := partials(t, dir); len(m) != 0 {
			t.Errorf("temporary files remain: %v", m)
		}
		if got := mustReadFile(t, filepath.Join(dir, "single.txt")); got != "whole" {
			t.Errorf("single.txt = %q, want whole", got)
		}
	})
}

func mustHaveMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()

	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode().Perm(); got != want {
		t.Errorf("%v mode = %v, want %v", path, got, want)
	}
}

func TestClientHandlerServesFileRequests(t *testing.T) {
	vm := newSessionVM(sessionUUID)
	s := newSessionServer(t, vm)
	s.subpath = "ns"

	big := bytes.Repeat([]byte("0123456789"), (2*PART_SIZE+100)/10)
	writeStaged(t, filepath.Join(s.path, "ns"), "both.txt", "from subpath")
	writeStaged(t, s.path, "both.txt", "from base")
	writeStaged(t, s.path, "base.txt", "base only")
	writeStaged(t, s.path, "big.bin", string(big))

	c, p, err := handshakePipe(t, s, "", clientHello(sessionUUID), "")
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}
	startSession(t, s, c)

	request := func(name string) []*Message {
		t.Helper()

		p.send(t, &Message{Type: MESSAGE_FILE, UUID: sessionUUID, File: &File{Name: name}})
		return p.recvFile(t)
	}

	// join checks the name, offset, and EOF of each chunk and returns the data.
	join := func(name string, chunks []*Message) []byte {
		t.Helper()

		var data []byte
		for i, m := range chunks {
			if m.Error != "" || m.File.Name != name {
				t.Fatalf("%v chunk %d: name %v, error %q", name, i, m.File.Name, m.Error)
			}
			if m.File.Offset != int64(len(data)) {
				t.Errorf("%v chunk %d: offset %d, want %d", name, i, m.File.Offset, len(data))
			}
			if m.File.EOF != (i == len(chunks)-1) {
				t.Errorf("%v chunk %d of %d: EOF = %v", name, i, len(chunks), m.File.EOF)
			}
			data = append(data, m.File.Data...)
		}
		return data
	}

	for name, want := range map[string]string{"both.txt": "from subpath", "base.txt": "base only"} {
		if got := join(name, request(name)); string(got) != want {
			t.Errorf("request %v = %q, want %q", name, got, want)
		}
	}

	got := request("missing.txt")
	if len(got) != 1 || got[0].Error == "" || got[0].File.Name != "missing.txt" {
		t.Fatalf("request for a missing file = %+v with error %q, want a file error", got[0].File, got[0].Error)
	}

	got = request("ns")
	if len(got) != 1 || got[0].Error != "cannot send directory" {
		t.Fatalf("request for a folder = %+v with error %q, want cannot send directory", got[0].File, got[0].Error)
	}

	got = request("big.bin")
	if n := len(got); n < 3 {
		t.Fatalf("big file arrived in %d chunks, want more than two", n)
	}
	if data := join("big.bin", got); !bytes.Equal(data, big) {
		t.Fatalf("big file has %d bytes after the join, want %d equal bytes", len(data), len(big))
	}
}

func TestClientHandlerEndsOnBadMessage(t *testing.T) {
	for name, tc := range map[string]struct {
		m       *Message
		wantLog string
	}{
		"unknown type":   {&Message{Type: Type(99)}, "unknown message type: UNKNOWN"},
		"file missing":   {&Message{Type: MESSAGE_FILE}, "file message from " + sessionUUID + " without a file"},
		"client missing": {&Message{Type: MESSAGE_CLIENT}, "client message from " + sessionUUID + " without a client"},
	} {
		t.Run(name, func(t *testing.T) {
			vm := newSessionVM(sessionUUID)
			s := newSessionServer(t, vm)
			warnings := captureWarnings(t)

			c, p, err := handshakePipe(t, s, "", clientHello(sessionUUID), "")
			if err != nil {
				t.Fatalf("handshake: %v", err)
			}
			done := startSession(t, s, c)

			p.send(t, tc.m)
			waitHandler(t, done)

			if s.HasClient(sessionUUID) {
				t.Error("client is still in the client list")
			}
			vm.wantCalls(t, true, false)
			if w := strings.Join(warnings(), "\n"); !strings.Contains(w, tc.wantLog) {
				t.Errorf("log = %q, want %q", w, tc.wantLog)
			}
		})
	}
}

// A connection that ends is not an error, also when it ends with a reset or
// when the server closes it.
func TestClientHandlerClosedConnIsNotLogged(t *testing.T) {
	for name, end := range map[string]func(s *Server, c *client, peer *net.TCPConn){
		"reset": func(_ *Server, _ *client, peer *net.TCPConn) {
			peer.SetLinger(0)
			peer.Close()
		},
		"reaped": func(s *Server, c *client, _ *net.TCPConn) {
			expire(s, c)
			s.reapClients()
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSessionServer(t, newSessionVM(sessionUUID))

			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			peer, err := net.Dial("tcp", ln.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			conn, err := ln.Accept()
			if err != nil {
				t.Fatal(err)
			}

			p := startPeer(t, peer, "", clientHello(sessionUUID))
			c, err := s.handshake(conn, "")
			if err != nil {
				t.Fatalf("handshake: %v", err)
			}
			p.waitReply(t)

			warnings := captureWarnings(t)
			done := startSession(t, s, c)
			end(s, c, peer.(*net.TCPConn))
			waitHandler(t, done)

			for _, w := range warnings() {
				// a send of the trunk can fail at the same time
				if strings.Contains(w, "trunk failed") {
					continue
				}
				if strings.Contains(w, "connection reset") || strings.Contains(w, "closed network connection") {
					t.Errorf("the server logged %q", w)
				}
			}
		})
	}
}

func TestClientHandlerFileError(t *testing.T) {
	s := newSessionServer(t, newSessionVM(sessionUUID))
	warnings := captureWarnings(t)

	c, p, err := handshakePipe(t, s, "", clientHello(sessionUUID), "")
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}
	startSession(t, s, c)

	p.send(t, &Message{Type: MESSAGE_FILE, UUID: sessionUUID, Error: "no such file on the guest"})
	p.send(t, &Message{Type: MESSAGE_FILE, UUID: sessionUUID, File: &File{Name: "missing"}})

	// the answer to the second message shows that the session goes on
	if m := p.nextOf(t, MESSAGE_FILE); m.File.Name != "missing" {
		t.Fatalf("answer = %+v, want one for missing", m.File)
	}
	if w := strings.Join(warnings(), "\n"); !strings.Contains(w, "file error from "+sessionUUID+": no such file on the guest") {
		t.Errorf("log = %q, want the error of the guest", w)
	}
}

func TestHeartbeatOfUnregisteredVM(t *testing.T) {
	vm := newSessionVM(sessionUUID)
	s := newSessionServer(t, vm)

	c, p, err := handshakePipe(t, s, "", clientHello(sessionUUID), "")
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}
	startSession(t, s, c)
	s.UnregisterVM(vm)

	p.send(t, &Message{Type: MESSAGE_CLIENT, UUID: sessionUUID, Client: &Client{
		UUID:     sessionUUID,
		Hostname: "renamed",
		Tags:     map[string]string{"role": "web"},
	}})

	// updateClient sets the client and the tags in one step
	polltest.Until(t, "the client has the new host name", func() bool {
		c := s.GetClients()[sessionUUID]
		return c != nil && c.Hostname == "renamed"
	})
	if tags := vm.setTags(); len(tags) != 0 {
		t.Errorf("tags of the unregistered VM = %v, want none", tags)
	}
}

// A peer that closes the connection before it reads the magic bytes of the
// server is not a client.
func TestHandshakeWriteError(t *testing.T) {
	s := newCCTestServer(newSessionVM(sessionUUID))

	serverConn, peer := net.Pipe()
	t.Cleanup(func() { serverConn.Close() })
	go func() {
		io.WriteString(peer, "RON")
		peer.Close()
	}()

	if _, err := s.handshake(serverConn, ""); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("handshake error = %v, want %v", err, io.ErrClosedPipe)
	}
	if n := s.Clients(); n != 0 {
		t.Fatalf("clients = %d, want 0", n)
	}
}

func TestPipeMessages(t *testing.T) {
	vm := newSessionVM(sessionUUID)
	vm.namespace = "exp1"
	s := newSessionServer(t, vm)
	s.plumber = miniplumber.New(nil)
	warnings := captureWarnings(t)

	c, p, err := handshakePipe(t, s, "", clientHello(sessionUUID), "")
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}
	startSession(t, s, c)

	send := func(pipe string, mode int, data string) {
		t.Helper()
		p.send(t, &Message{Type: MESSAGE_PIPE, UUID: sessionUUID, Pipe: pipe, PipeMode: mode, PipeData: data})
	}

	// the rest of the test shows that the session goes on after these errors
	send("unknown", PIPE_DATA, "lost")
	send("p", 99, "")

	host := s.plumber.NewReader("exp1//p")
	t.Cleanup(host.Close)
	pipe := s.plumber.Pipes()[0]

	send("p", PIPE_NEW_WRITER, "")
	send("p", PIPE_NEW_WRITER, "")
	send("p", PIPE_DATA, "from the guest")
	select {
	case v := <-host.C:
		if v != "from the guest\n" {
			t.Fatalf("host reader got %q", v)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("host reader got no value")
	}
	if n := pipe.NumWriters(); n != 1 {
		t.Errorf("writers after two PIPE_NEW_WRITER = %d, want 1", n)
	}
	for _, want := range []string{"no such pipe: exp1//unknown", "unknown message type: 99"} {
		if w := strings.Join(warnings(), "\n"); !strings.Contains(w, want) {
			t.Errorf("log = %q, want %q", w, want)
		}
	}

	send("p", PIPE_CLOSE_WRITER, "")
	polltest.Until(t, "the pipe has no writer", func() bool { return pipe.NumWriters() == 0 })

	host.Close()
	polltest.Until(t, "the pipe has no reader", func() bool { return pipe.NumReaders() == 0 })
	send("p", PIPE_NEW_READER, "")
	polltest.Until(t, "the guest reads the pipe", func() bool { return pipe.NumReaders() == 1 })

	s.plumber.Write("exp1//p", "from the host")
	if m := p.nextOf(t, MESSAGE_PIPE); m.Pipe != "p" || m.PipeMode != PIPE_DATA || m.PipeData != "from the host\n" {
		t.Fatalf("guest got pipe %q, mode %d, data %q", m.Pipe, m.PipeMode, m.PipeData)
	}

	send("p", PIPE_CLOSE_READER, "")
	polltest.Until(t, "the guest closed its reader", func() bool { return pipe.NumReaders() == 0 })
}

func TestClientHandlerIgnoresCommandMessages(t *testing.T) {
	vm := newSessionVM(sessionUUID)
	s := newSessionServer(t, vm)
	writeStaged(t, s.path, "base.txt", "base only")

	c, p, err := handshakePipe(t, s, "", clientHello(sessionUUID), "")
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}
	startSession(t, s, c)

	p.send(t, &Message{
		Type:     MESSAGE_COMMAND,
		UUID:     sessionUUID,
		Commands: map[int]*Command{1: {ID: 1, Command: []string{"hostname"}}},
	})

	p.send(t, &Message{Type: MESSAGE_FILE, UUID: sessionUUID, File: &File{Name: "base.txt"}})
	if got := p.recvFile(t); string(got[0].File.Data) != "base only" {
		t.Fatalf("file after a client command message = %q, want base only", got[0].File.Data)
	}

	if !s.HasClient(sessionUUID) {
		t.Fatal("client was removed after it sent a command message")
	}
	if cmds := s.GetCommands(); len(cmds) != 0 {
		t.Fatalf("server stored client commands %v", commandIDs(cmds))
	}
}

func TestClientHandlerSendsExistingCommands(t *testing.T) {
	vm := newSessionVM(sessionUUID)
	s := newSessionServer(t, vm)
	s.commands[1] = &Command{ID: 1, Command: []string{"hostname"}}
	s.commandCounter = 1

	c, p, err := handshakePipe(t, s, "", clientHello(sessionUUID), "")
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}
	startSession(t, s, c)

	if got := p.nextOf(t, MESSAGE_COMMAND).Commands; len(got) != 1 || got[1] == nil {
		t.Fatalf("got commands %v, want command 1", commandIDs(got))
	}
}

func TestRouteSkipsFilteredCommand(t *testing.T) {
	vm := newSessionVM(sessionUUID)
	s := newSessionServer(t, vm)

	c, p, err := handshakePipe(t, s, "", clientHello(sessionUUID), "")
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}
	startSession(t, s, c)

	other := s.NewCommand(&Command{Command: []string{"other"}, Filter: &Filter{Hostname: "other"}})
	match := s.NewCommand(&Command{Command: []string{"guest"}, Filter: &Filter{Hostname: "guest"}})

	got := p.nextOf(t, MESSAGE_COMMAND).Commands
	if len(got) != 1 || got[match] == nil {
		t.Fatalf("got commands %v, want only command %d", commandIDs(got), match)
	}
	p.noCommands(t, 100*time.Millisecond)

	if n := s.GetCommand(other).Issued; n != 0 {
		t.Fatalf("filtered command was issued %d times", n)
	}
}

func TestRouteMatchesVMTagsAndInfo(t *testing.T) {
	vm := newSessionVM(sessionUUID)
	vm.tags["role"] = "web"
	vm.info["name"] = "vm-a"
	s := newSessionServer(t, vm)

	for id, tags := range map[int]map[string]string{
		1: {"role": "db"},
		2: {"role": "web"},
		3: {"name": "vm-a"},
		4: {"name": "vm-b"},
	} {
		s.commands[id] = &Command{ID: id, Command: []string{"hostname"}, Filter: &Filter{Tags: tags}}
	}
	s.commandCounter = 4

	c, p, err := handshakePipe(t, s, "", clientHello(sessionUUID), "")
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}
	startSession(t, s, c)

	if got := commandIDs(p.nextOf(t, MESSAGE_COMMAND).Commands); !reflect.DeepEqual(got, []int{2, 3}) {
		t.Fatalf("got commands %v, want [2 3]", got)
	}
}

// Bug: a filter on the key of a tag matched each VM when "vm info" has a field
// with that name, also when only the filter of another command used the field.
func TestRouteTagKeyIsNotInfoField(t *testing.T) {
	tagKey := &Filter{Tags: map[string]string{"type": ""}, HasTags: map[string]bool{"type": true}}
	field := &Filter{Tags: map[string]string{"type": "kvm"}}

	for _, tc := range []struct {
		name    string
		tags    map[string]string
		filters []*Filter
		want    []int
	}{
		{"no tag, key first", nil, []*Filter{tagKey, field}, []int{2}},
		{"no tag, key last", nil, []*Filter{field, tagKey}, []int{1}},
		{"tag, key first", map[string]string{"type": "router"}, []*Filter{tagKey, field}, []int{1, 2}},
		{"tag, key last", map[string]string{"type": "router"}, []*Filter{field, tagKey}, []int{1, 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vm := newSessionVM(sessionUUID)
			vm.tags = tc.tags
			vm.info["type"] = "kvm"
			s := newSessionServer(t, vm)
			for i, f := range tc.filters {
				s.commands[i+1] = &Command{ID: i + 1, Command: []string{"hostname"}, Filter: f}
			}
			s.commandCounter = len(tc.filters)

			c, p, err := handshakePipe(t, s, "", clientHello(sessionUUID), "")
			if err != nil {
				t.Fatalf("handshake: %v", err)
			}
			startSession(t, s, c)

			if got := commandIDs(p.nextOf(t, MESSAGE_COMMAND).Commands); !slices.Equal(got, tc.want) {
				t.Errorf("got commands %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRouteSendsOnlyNewCommands(t *testing.T) {
	vm := newSessionVM(sessionUUID)
	s := newSessionServer(t, vm)

	c, p, err := handshakePipe(t, s, "", clientHello(sessionUUID), "")
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}
	startSession(t, s, c)

	for _, args := range [][]string{{"first", "-a"}, {"second", "-b"}} {
		id := s.NewCommand(&Command{Command: args})

		got := p.nextOf(t, MESSAGE_COMMAND).Commands
		if len(got) != 1 || got[id] == nil || !slices.Equal(got[id].Command, args) {
			t.Fatalf("got commands %v, want only command %d with the arguments %q", commandIDs(got), id, args)
		}
	}
}

func TestRouteSkipsUnregisteredVM(t *testing.T) {
	vm := newSessionVM(sessionUUID)
	s := newSessionServer(t, vm)

	c, p, err := handshakePipe(t, s, "", clientHello(sessionUUID), "")
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}
	startSession(t, s, c)

	s.UnregisterVM(vm)

	s.commandLock.Lock()
	s.commandCounter = 1
	s.commands[1] = &Command{ID: 1, Command: []string{"hostname"}}
	s.commandLock.Unlock()

	s.sendCommands("")

	if n := s.GetCommand(1).Issued; n != 0 {
		t.Fatalf("command for an unregistered VM was issued %d times", n)
	}
	p.noCommands(t, 100*time.Millisecond)
}

// A request with the size and hash of the client copy gets one Unchanged
// message when the server copy matches. Otherwise the server sends the file.
func TestClientHandlerFileRequestWithHash(t *testing.T) {
	vm := newSessionVM(sessionUUID)
	s := newSessionServer(t, vm)

	writeStaged(t, s.path, "f.txt", "hello")

	c, p, err := handshakePipe(t, s, "", clientHello(sessionUUID), "")
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}
	startSession(t, s, c)

	sum := func(d string) string { h := sha256.Sum256([]byte(d)); return hex.EncodeToString(h[:]) }
	request := func(size int64, hash string) []*Message {
		t.Helper()
		p.send(t, &Message{Type: MESSAGE_FILE, UUID: sessionUUID, File: &File{Name: "f.txt", Size: size, Hash: hash}})
		return p.recvFile(t)
	}

	got := request(5, sum("hello"))
	if len(got) == 1 && got[0].File.ID != 0 {
		t.Errorf("same file: ID %d, want 0", got[0].File.ID)
	}
	if len(got) != 1 || !got[0].File.Unchanged || !got[0].File.EOF || len(got[0].File.Data) != 0 || got[0].File.Name != "f.txt" {
		t.Fatalf("same file: got %d messages, first %+v", len(got), got[0].File)
	}

	for name, req := range map[string]*File{
		"other size": {Size: 4, Hash: sum("hell")},
		"other hash": {Size: 5, Hash: sum("world")},
		"no hash":    {Size: 5},
	} {
		got := request(req.Size, req.Hash)
		var data string
		for _, m := range got {
			if m.File.ID != 0 {
				t.Errorf("%v: ID %d, want 0", name, m.File.ID)
			}
			if m.File.Unchanged {
				t.Errorf("%v: got Unchanged", name)
			}
			data += string(m.File.Data)
		}
		if data != "hello" {
			t.Errorf("%v: got %q", name, data)
		}
	}
}

func TestSameFile(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "f")
	os.WriteFile(f, []byte("hello"), 0o644)
	h := sha256.Sum256([]byte("hello"))
	sum := hex.EncodeToString(h[:])
	fi, _ := os.Stat(dir)
	e := sha256.Sum256(nil) // hash of what a failed read of a directory gives
	empty := hex.EncodeToString(e[:])

	for name, tc := range map[string]struct {
		path string
		size int64
		hash string
		want bool
	}{
		"same":       {f, 5, sum, true},
		"size":       {f, 4, sum, false},
		"hash":       {f, 5, "00", false},
		"missing":    {filepath.Join(dir, "x"), 5, sum, false},
		"directory":  {dir, fi.Size(), empty, false},
		"empty hash": {f, 5, "", false},
	} {
		if got := sameFile(tc.path, tc.size, tc.hash); got != tc.want {
			t.Errorf("%v: got %v", name, got)
		}
	}
}

// partials returns the temporary files of transfers in dir. It reads dir by
// its name, so the name can have characters that a glob pattern uses.
func partials(t *testing.T, dir string) []string {
	t.Helper()

	entries, err := os.ReadDir(dir)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}

	var m []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".partial-") {
			m = append(m, filepath.Join(dir, e.Name()))
		}
	}
	return m
}

// TestClientHandlerReadsUUIDWithoutRace feeds a session MESSAGE_CLIENT and
// MESSAGE_FILE error pairs. The first replaces c.Client under clientLock. The
// second logs the UUID. Run with -race.
func TestClientHandlerReadsUUIDWithoutRace(t *testing.T) {
	s := newSessionServer(t, newSessionVM(sessionUUID))

	c, p, err := handshakePipe(t, s, "", clientHello(sessionUUID), "")
	if err != nil {
		t.Fatal(err)
	}
	startSession(t, s, c)

	for i := 0; i < 300; i++ {
		p.send(t, &Message{Type: MESSAGE_CLIENT, UUID: sessionUUID, Client: &Client{UUID: sessionUUID, Hostname: "guest"}})
		p.send(t, &Message{Type: MESSAGE_FILE, UUID: sessionUUID, Error: "no such file"})
	}
}

// Bug: after a guest refused the tunnel, the next tunnel message blocked the
// handler for ever.
func TestRefusedTunnelEndsHandler(t *testing.T) {
	s := newSessionServer(t, newSessionVM(sessionUUID))

	c, p, err := handshakePipe(t, s, "", clientHello(sessionUUID), "")
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}
	done := startSession(t, s, c)

	// gob matches the field names of the minitunnel handshake message
	var refusal bytes.Buffer
	if err := gob.NewEncoder(&refusal).Encode(struct {
		Ack   bool
		Error string
	}{Error: "no"}); err != nil {
		t.Fatal(err)
	}

	p.send(t, &Message{Type: MESSAGE_TUNNEL, UUID: sessionUUID, Tunnel: refusal.Bytes()})
	p.send(t, &Message{Type: MESSAGE_TUNNEL, UUID: sessionUUID, Tunnel: []byte("more")})
	waitHandler(t, done)

	if s.HasClient(sessionUUID) {
		t.Fatal("client is still in the client list")
	}
}

// Bug: after a send to the guest failed, nobody read the tunnel pipe, and the
// next tunnel message blocked the handler forever.
func TestTunnelMessageAfterFailedSendEndsHandler(t *testing.T) {
	s := newSessionServer(t, newSessionVM(sessionUUID))

	c, p, err := handshakePipe(t, s, "", clientHello(sessionUUID), "")
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}

	c.writeMu.Lock()
	c.enc = gob.NewEncoder(writerFunc(func([]byte) (int, error) { return 0, io.ErrClosedPipe }))
	c.writeMu.Unlock()

	done := startSession(t, s, c)
	p.send(t, &Message{Type: MESSAGE_TUNNEL, UUID: sessionUUID, Tunnel: []byte("data")})
	p.conn.Close()
	waitHandler(t, done)
}
