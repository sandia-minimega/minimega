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
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/ron"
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
				uuid := ackHandshake(&ron.Client{UUID: ack})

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

// TestHandshakeWithRefusedTags queues tags that the server refuses, as after
// `miniccc -tag` calls while the connection is lost. The handshake must work,
// because the tags stay queued until a handshake works.
func TestHandshakeWithRefusedTags(t *testing.T) {
	saveClientFlags(t)
	*f_family, *f_serial, *f_uuid = "unix", "", testUUIDA

	five := map[string]string{}
	for i := 0; i < 5; i++ {
		five[fmt.Sprint(i)] = strings.Repeat("v", 60<<10)
	}

	for _, tt := range []struct {
		name string
		tags map[string]string
	}{
		{"five large values", five},
		{"value over the limit", map[string]string{"a": strings.Repeat("v", 65<<10)}},
		{"newline in the key", map[string]string{"a\n": "v"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()

			s, err := ron.NewServer(filepath.Join(dir, "ron"), "", nil)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Destroy()
			s.RegisterVM(&muxVM{uuid: testUUIDA})

			sock := filepath.Join(dir, "s")
			if err := s.ListenUnix(sock); err != nil {
				t.Fatal(err)
			}

			conn, err := net.Dial("unix", sock)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			conn.SetDeadline(time.Now().Add(10 * time.Second))

			NewClient()
			defer resetClientState()
			for k, v := range tt.tags {
				addTag(k, v)
			}

			if err := exchangeMagic(conn, 10*time.Second); err != nil {
				t.Fatal(err)
			}
			setEncoder(gob.NewEncoder(conn))
			handshake(nil)

			var m ron.Message
			if err := gob.NewDecoder(conn).Decode(&m); err != nil {
				t.Fatalf("the server refused the handshake: %v", err)
			}
			if len(client.Tags) != len(tt.tags) {
				t.Errorf("%d tags in the queue after the handshake, want %d", len(client.Tags), len(tt.tags))
			}
		})
	}
}
