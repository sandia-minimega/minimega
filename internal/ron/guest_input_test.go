// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package ron

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
)

// The tests in this file act as a guest that does not run miniccc, but that
// speaks the ron protocol to send the server values that miniccc never sends.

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
