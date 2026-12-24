// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package ron

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
)

// The tests in this file act as a guest that does not run miniccc, but that
// speaks the ron protocol to send the server the values of each test, some of
// which miniccc never sends.

// otherUUID is the UUID of a VM that is not the VM of the guest.
const otherUUID = "a5ba6920-5bcf-4022-b8cf-015425f7b05c"

// Bug: text that is not a UUID stopped the process.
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

// Bug: a handshake with a UUID that is not a UUID stopped the process.
func TestHandshakeWithUnknownUUIDDoesNotPanic(t *testing.T) {
	// a VM is registered, but not for any of these UUIDs
	for _, uuid := range []string{"x", "not-a-uuid", otherUUID} {
		s := newCCTestServer(newSessionVM(sessionUUID))

		_, _, err := handshakePipe(t, s, "", clientHello(uuid), "")
		if err == nil || !strings.Contains(err.Error(), "unregistered client") {
			t.Errorf("handshake with the UUID %q: error = %v, want unregistered client", uuid, err)
		}
	}
}

// Bug: a message without a UUID from a client with a mangled UUID stopped the
// process.
func TestMangledClientMessageWithoutUUID(t *testing.T) {
	s := newSessionServer(t, newSessionVM(sessionUUID))

	c, p, err := handshakePipe(t, s, "", clientHello(unmangle(sessionUUID)), "")
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}
	startSession(t, s, c)

	p.send(t, &Message{Type: MESSAGE_FILE, File: &File{ID: 1, Name: "f", Perm: 0o600, Data: []byte("data"), EOF: true}})

	path := filepath.Join(s.responsePath(nil), "1", sessionUUID, "f")
	polltest.Until(t, path, func() bool {
		data, err := os.ReadFile(path)
		return err == nil && string(data) == "data"
	})
}

// Bug: a guest on the serial port of one VM connected as another VM.
func TestBindClientUUIDRejectsOtherVMOnSerial(t *testing.T) {
	m := &Message{Client: &Client{UUID: otherUUID}}

	err := bindClientUUID(m, sessionUUID)
	if err == nil || !strings.Contains(err.Error(), "does not match VM") {
		t.Fatalf("guest on the serial port of %v connected as %v: error = %v", sessionUUID, m.Client.UUID, err)
	}
}

// Bug: a guest on the serial port of one VM connected as the VM whose UUID is
// the mangled UUID of the first.
func TestSerialHandshakeKeepsBoundVMForAliasUUID(t *testing.T) {
	alias := unmangle(sessionUUID)

	for _, reported := range []string{sessionUUID, alias} {
		s := newCCTestServer(newSessionVM(sessionUUID), newSessionVM(alias))

		c, _, err := handshakePipe(t, s, "", clientHello(reported), sessionUUID)
		if err != nil {
			t.Fatalf("handshake on the serial port of %v as %v: %v", sessionUUID, reported, err)
		}
		if c.UUID != sessionUUID || c.uuid != sessionUUID {
			t.Errorf("guest on the serial port of %v reported %v and connected as %v", sessionUUID, reported, c.UUID)
		}
		if s.HasClient(alias) {
			t.Errorf("guest on the serial port of %v connected as the VM %v", sessionUUID, alias)
		}
	}
}

// The VM of a serial port can go away before the handshake ends. The guest must
// not connect as the VM whose UUID is the mangled UUID of the first.
func TestSerialHandshakeDoesNotUnmangleBoundUUID(t *testing.T) {
	alias := unmangle(sessionUUID)

	for _, reported := range []string{sessionUUID, alias} {
		s := newCCTestServer(newSessionVM(alias))

		_, _, err := handshakePipe(t, s, "", clientHello(reported), sessionUUID)
		if err == nil || !strings.Contains(err.Error(), "unregistered client") {
			t.Errorf("handshake on the serial port of %v as %v: error = %v, want unregistered client", sessionUUID, reported, err)
		}
	}
}

// Bug: a heartbeat with the UUID of another client, or with a path as the UUID,
// wrote the response there.
func TestGuestHeartbeatCannotNameOtherUUID(t *testing.T) {
	for name, uuid := range map[string]string{
		// <tmp>/files/ns/miniccc_responses/1/<uuid>/stdout
		"outside the files folder": "../../../../escaped",
		"other client":             otherUUID,
	} {
		t.Run(name, func(t *testing.T) {
			tmp := t.TempDir()
			s := newSessionServer(t)
			s.UseVMs = false
			s.path = filepath.Join(tmp, "files")
			s.subpath = "ns"
			s.commands[1] = &Command{ID: 1}

			c, p, err := handshakePipe(t, s, "", clientHello(sessionUUID), "")
			if err != nil {
				t.Fatalf("handshake: %v", err)
			}
			startSession(t, s, c)

			p.send(t, &Message{Type: MESSAGE_CLIENT, UUID: uuid, Client: &Client{
				UUID:      uuid,
				Responses: []*Response{{ID: 1, Stdout: "from the guest"}},
			}})
			polltest.Until(t, "the response is counted", func() bool { return len(s.GetCommand(1).CheckedIn) > 0 })

			if got := s.GetCommand(1).CheckedIn; !slices.Equal(got, []string{sessionUUID}) {
				t.Errorf("clients that responded = %v, want [%v]", got, sessionUUID)
			}

			var files []string
			err = filepath.WalkDir(tmp, func(path string, d fs.DirEntry, err error) error {
				if err == nil && !d.IsDir() {
					files = append(files, path)
				}
				return err
			})
			want := []string{filepath.Join(s.responsePath(nil), "1", sessionUUID, "stdout")}
			if err != nil || !slices.Equal(files, want) {
				t.Errorf("files = %v, %v; want %v", files, err, want)
			}
		})
	}
}

// Bug: a heartbeat with the UUID of another VM changed the client and the tags
// of that VM.
func TestGuestHeartbeatCannotChangeOtherVM(t *testing.T) {
	guest, victim := newSessionVM(sessionUUID), newSessionVM(otherUUID)
	s := newSessionServer(t, guest, victim)

	peers := map[string]*cccPeer{}
	for _, uuid := range []string{sessionUUID, otherUUID} {
		c, p, err := handshakePipe(t, s, "", clientHello(uuid), "")
		if err != nil {
			t.Fatalf("handshake: %v", err)
		}
		startSession(t, s, c)
		peers[uuid] = p
	}

	peers[sessionUUID].send(t, &Message{Type: MESSAGE_CLIENT, UUID: otherUUID, Client: &Client{
		UUID:     otherUUID,
		Hostname: "changed",
		Tags:     map[string]string{"owner": "guest"},
	}})

	var changed []string
	polltest.Until(t, "the server handles the heartbeat", func() bool {
		for uuid, c := range s.GetClients() {
			if c.Hostname == "changed" {
				changed = append(changed, uuid)
			}
		}
		return len(changed) > 0
	})
	if !slices.Equal(changed, []string{sessionUUID}) {
		t.Errorf("the heartbeat changed the clients %v, want only %v", changed, sessionUUID)
	}

	if tags := victim.setTags(); len(tags) != 0 {
		t.Errorf("the guest set tags on the other VM: %v", tags)
	}
	if tags := guest.setTags(); tags["owner"] != "guest" {
		t.Errorf("tags of the VM of the guest = %v, want owner=guest", tags)
	}
}

// Bug: a UUID that is a path moved the response folder of the client, on a
// server without VMs such as rond.
func TestHandshakeRejectsUUIDThatIsNotAFileName(t *testing.T) {
	for _, uuid := range []string{"..", ".", "/", "../../../../escaped", "a/b", "/etc"} {
		s := newCCTestServer()
		s.UseVMs = false

		_, _, err := handshakePipe(t, s, "", clientHello(uuid), "")
		if want := fmt.Sprintf("invalid client UUID %q", uuid); err == nil || err.Error() != want {
			t.Errorf("handshake with the UUID %q: error = %v, want %v", uuid, err, want)
		}
	}
}

// pipeSession connects a guest to a server without a plumber, such as rond,
// sends it one message for each mode, and waits until the server handled them.
func pipeSession(t *testing.T, s *Server, uuid string, modes ...int) {
	t.Helper()

	c, p, err := handshakePipe(t, s, "", clientHello(uuid), "")
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}
	done := startSession(t, s, c)

	for _, mode := range modes {
		p.send(t, &Message{Type: MESSAGE_PIPE, Pipe: "pipe", PipeMode: mode, PipeData: "data"})
	}
	p.conn.Close()
	waitHandler(t, done)
}

// Bug: a pipe message to a server without a plumber stopped the process.
func TestGuestPipeMessageWithoutPlumberDoesNotPanic(t *testing.T) {
	for _, mode := range []int{PIPE_NEW_READER, PIPE_NEW_WRITER, PIPE_CLOSE_READER, PIPE_CLOSE_WRITER, PIPE_DATA} {
		s := newSessionServer(t)
		s.UseVMs = false
		pipeSession(t, s, "guest", mode)
	}
}

func TestGuestPipeMessagesWithoutPlumberWarnOncePerConnection(t *testing.T) {
	s := newSessionServer(t)
	s.UseVMs = false
	warnings := captureWarnings(t)

	pipeSession(t, s, "first", PIPE_NEW_WRITER, PIPE_DATA)
	pipeSession(t, s, "second", PIPE_NEW_WRITER)

	for _, uuid := range []string{"first", "second"} {
		var n int
		for _, w := range warnings() {
			if strings.Contains(w, "no plumber") && strings.Contains(w, "from "+uuid) {
				n++
			}
		}
		if n != 1 {
			t.Errorf("got %d warnings for the connection of %v, want 1: %q", n, uuid, warnings())
		}
	}
}
