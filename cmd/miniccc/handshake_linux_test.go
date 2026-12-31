// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

//go:build linux
// +build linux

package main

import (
	"bytes"
	"encoding/gob"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/ron"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

const (
	testUUIDA = "a5ba6920-5bcf-4022-b8cf-015425f7b05c"
	testUUIDB = "3b440429-067f-5b75-a0c3-f436519f8ccb"
)

// saveClientFlags restores the dial flags when the test ends.
func saveClientFlags(t *testing.T) {
	family, serial, uuid := *f_family, *f_serial, *f_uuid
	t.Cleanup(func() {
		*f_family, *f_serial, *f_uuid = family, serial, uuid
	})
}

// resetClientState clears the client identity and connection.
func resetClientState() {
	setEncoder(nil)

	client.Lock()
	defer client.Unlock()

	client.UUID, client.claim = "", ""
	client.conn, client.dec = nil, nil
}

func TestGuestUUID(t *testing.T) {
	saveClientFlags(t)

	for _, tt := range []struct {
		family, serial string
		want           string
	}{
		{"tcp", "", testUUIDA},
		{"unix", "", testUUIDA},
		{"vsock", "", ""},
		{"tcp", "/dev/virtio-ports/cc", ""},
	} {
		*f_family, *f_serial = tt.family, tt.serial

		read := false
		got := guestUUID(func(string) ([]byte, error) {
			read = true
			return []byte("A5BA6920-5BCF-4022-B8CF-015425F7B05C\n"), nil
		})
		if got != tt.want {
			t.Errorf("guestUUID(%v, %q) = %q, want %q", tt.family, tt.serial, got, tt.want)
		}
		if hostBoundChannel() && read {
			t.Errorf("guestUUID(%v, %q) read the DMI UUID on a host-bound channel", tt.family, tt.serial)
		}
	}
}

// TestHandshakeClaim checks the UUID that each handshake claims when the host
// binds the first connection to testUUIDA and the second to testUUIDB.
func TestHandshakeClaim(t *testing.T) {
	saveClientFlags(t)
	defer resetClientState()

	const own = "6f1b6a3e-2f5c-4d1e-9a7b-0c8d9e0f1a2b"

	for _, tt := range []struct {
		name                 string
		family, serial, uuid string
		claims               [2]string
		final                string
	}{
		{"tcp", "tcp", "", own, [2]string{own, own}, own},
		{"unix", "unix", "", own, [2]string{own, own}, own},
		{"vsock", "vsock", "", "", [2]string{"", ""}, testUUIDB},
		{"serial", "tcp", "/dev/virtio-ports/cc", "", [2]string{"", ""}, testUUIDB},
		{"vsock -uuid", "vsock", "", testUUIDA, [2]string{testUUIDA, testUUIDA}, testUUIDA},
	} {
		t.Run(tt.name, func(t *testing.T) {
			*f_family, *f_serial, *f_uuid = tt.family, tt.serial, tt.uuid
			NewClient()

			var buf bytes.Buffer
			sent := func(send func(<-chan struct{})) string {
				buf.Reset()
				setEncoder(gob.NewEncoder(&buf))

				send(nil)

				var m ron.Message
				if err := gob.NewDecoder(&buf).Decode(&m); err != nil {
					t.Fatal(err)
				}
				if m.UUID != m.Client.UUID {
					t.Fatalf("message UUID %q != client UUID %q", m.UUID, m.Client.UUID)
				}
				return m.Client.UUID
			}

			for i, bound := range []string{testUUIDA, testUUIDB} {
				claim := sent(handshake)
				if claim != tt.claims[i] {
					t.Errorf("handshake %d claimed %q, want %q", i+1, claim, tt.claims[i])
				}

				ack := claim
				if ack == "" {
					ack = bound
				}
				uuid := ackHandshake(&ron.Client{UUID: ack}, newSession(nil))

				if got := sent(heartbeat); got != uuid {
					t.Errorf("heartbeat %d after the ack sent %q, want %q", i+1, got, uuid)
				}
			}

			if got := clientUUID(); got != tt.final {
				t.Errorf("client UUID = %q, want %q", got, tt.final)
			}
		})
	}
}

// TestNewUUIDDropsState restores a snapshot of a guest into another VM. The
// other VM has its own commands, whose IDs can be the same, so the state of the
// first VM must not go to its server.
func TestNewUUIDDropsState(t *testing.T) {
	saveClientFlags(t)
	defer resetClientState()

	for _, tt := range []struct {
		name string
		next string
		keep bool
	}{
		{"same VM", testUUIDA, true},
		{"other VM", testUUIDB, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			*f_family, *f_serial, *f_uuid = "vsock", "", ""
			NewClient()
			resetResponses(t)

			first := newSession(nil)
			ackHandshake(&ron.Client{UUID: testUUIDA}, first)

			appendResponse(&ron.Response{ID: 1}, first)
			addTag("k", "v")
			first.queue(queued{cmd: &ron.Command{ID: 2}}, queued{cmd: &ron.Command{ID: 3, Once: true}})
			first.close()

			second := newSession(nil)
			second.takeCommands(first)
			ackHandshake(&ron.Client{UUID: tt.next}, second)

			// a command that started on the first connection ends now
			appendResponse(&ron.Response{ID: 4}, first)

			responses, tags, commands, resent := 0, 0, 0, 0
			if tt.keep {
				responses, tags, commands, resent = 2, 1, 2, 1
			}
			if len(client.Responses) != responses || len(client.Tags) != tags {
				t.Errorf("%d responses and %d tags in the queue, want %d and %d", len(client.Responses), len(client.Tags), responses, tags)
			}
			if len(second.pending) != commands || len(second.resent) != resent {
				t.Errorf("%d commands wait and %d are resent, want %d and %d", len(second.pending), len(second.resent), commands, resent)
			}

			// the second connection works as usual
			appendResponse(&ron.Response{ID: 5}, second)
			if len(client.Responses) != responses+1 {
				t.Error("a response to a command of the second connection was dropped")
			}
		})
	}
}

// handshakeWithServer connects the client to a new ron server and fails the test
// if the server refuses the handshake. setup, if not nil, changes the server
// before the client connects. files is the files directory of the server.
func handshakeWithServer(t *testing.T, setup func(s *ron.Server, files string)) {
	t.Helper()

	dir := t.TempDir()
	files := filepath.Join(dir, "ron")

	s, err := ron.NewServer(files, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Destroy)
	s.RegisterVM(&muxVM{uuid: testUUIDA})
	if setup != nil {
		setup(s, files)
	}

	sock := filepath.Join(dir, "s")
	if err := s.ListenUnix(sock); err != nil {
		t.Fatal(err)
	}

	conn, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	conn.SetDeadline(time.Now().Add(10 * time.Second))

	if err := exchangeMagic(conn, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	setEncoder(gob.NewEncoder(conn))
	handshake(nil)

	var m ron.Message
	if err := gob.NewDecoder(conn).Decode(&m); err != nil {
		t.Fatalf("the server refused the handshake: %v", err)
	}
}

// TestUpdateWarnsAboutProcesses connects a client whose background process has
// a command line that is larger than a message. The server starts an update
// when the client connects, so it must know then that the update kills the
// process.
func TestUpdateWarnsAboutProcesses(t *testing.T) {
	saveClientFlags(t)
	*f_family, *f_serial, *f_uuid = "unix", "", testUUIDA

	ring := log.NewRing(64)
	log.AddLogRing(t.Name(), ring, log.WARN)
	defer log.DelLogger(t.Name())

	NewClient()
	newProcessTable(t, &Process{PID: 7, Command: []string{"sh", "-c", strings.Repeat("x", ron.MaxMessageSize)}})
	client.Capabilities, client.SHA256 = []string{ron.CapAutoUpdate}, "old"
	defer func() {
		resetClientState()
		client.Capabilities, client.SHA256 = nil, ""
	}()

	handshakeWithServer(t, func(s *ron.Server, files string) {
		if err := os.WriteFile(filepath.Join(files, "miniccc"), []byte("new"), 0755); err != nil {
			t.Fatal(err)
		}
		s.SetAutoUpdate(true)
	})

	if got := strings.Join(ring.Dump(), "\n"); !strings.Contains(got, "kills 1 background processes") {
		t.Errorf("no warning about the background process: %q", got)
	}
}

// TestHandshakeWithQueuedTags queues tags that the server refuses, or that
// don't fit in one message, as after `miniccc -tag` calls while the connection
// is lost. The handshake must work, because good tags stay queued until it does.
func TestHandshakeWithQueuedTags(t *testing.T) {
	saveClientFlags(t)
	*f_family, *f_serial, *f_uuid = "unix", "", testUUIDA

	many := map[string]string{}
	for i := 0; i < 40; i++ {
		many[fmt.Sprint(i)] = strings.Repeat("v", ron.MaxMessageSize/32)
	}

	for _, tt := range []struct {
		name   string
		tags   map[string]string
		queued int
	}{
		{"more than one message", many, len(many)},
		{"larger than a message", map[string]string{"a": strings.Repeat("v", ron.MaxMessageSize)}, 0},
		{"newline in the key", map[string]string{"a\n": "v"}, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			NewClient()
			defer resetClientState()
			for k, v := range tt.tags {
				addTag(k, v)
			}

			handshakeWithServer(t, nil)

			if len(client.Tags) != tt.queued {
				t.Errorf("%d tags in the queue after the handshake, want %d", len(client.Tags), tt.queued)
			}
		})
	}
}
