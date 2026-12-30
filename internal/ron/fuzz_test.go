// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package ron

import (
	"bytes"
	"encoding/gob"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/miniplumber"
)

func FuzzHandshakePrefix(f *testing.F) {
	var hello bytes.Buffer
	m := clientHello(sessionUUID)
	if err := gob.NewEncoder(&hello).Encode(&m); err != nil {
		f.Fatal(err)
	}

	for _, seed := range []string{"", "\x00noise", "RO", "R", "RRO", "ORN", "RONRON", "\x00\xffRON\x01", "noise\nRON"} {
		f.Add([]byte(seed))
	}

	f.Fuzz(func(t *testing.T, prefix []byte) {
		s := newCCTestServer()
		s.UseVMs = false

		serverConn, clientConn := net.Pipe()
		deadline := time.Now().Add(5 * time.Second)
		serverConn.SetDeadline(deadline)
		clientConn.SetDeadline(deadline)

		stream := append(append(append([]byte{}, prefix...), "RON"...), hello.Bytes()...)
		exact := bytes.Index(stream, []byte("RON")) == len(prefix)

		type result struct {
			c   *client
			err error
		}
		results := make(chan result, 1)
		go func() {
			c, err := s.handshake(serverConn, "")
			results <- result{c, err}
		}()

		wrote := make(chan struct{})
		go func() {
			defer close(wrote)
			clientConn.Write(stream)
		}()

		read := make(chan struct{})
		go func() {
			defer close(read)

			var magic [3]byte
			if _, err := io.ReadFull(clientConn, magic[:]); err != nil {
				return
			}
			var reply Message
			gob.NewDecoder(clientConn).Decode(&reply)
		}()

		var r result
		select {
		case r = <-results:
		case <-wrote:
			if exact {
				r = <-results
				break
			}

			// the server can wait for bytes that the stream does not have
			select {
			case r = <-results:
			case <-time.After(10 * time.Millisecond):
				serverConn.Close()
				r = <-results
			}
		}

		added := r.err == nil && s.HasClient(sessionUUID)

		serverConn.Close()
		clientConn.Close()
		<-wrote
		<-read

		if r.err == nil {
			s.removeClient(r.c)
		}

		if exact && !added {
			t.Fatalf("handshake after prefix %q: error %v, client added %v", prefix, r.err, added)
		}
	})
}

func FuzzClientMatches(f *testing.F) {
	f.Add(sessionUUID, "guest", "amd64", "linux", "10.0.0.1", "00:11:22:33:44:55", "role")
	f.Add("", "", "", "", "", "", "")
	f.Add("a", "b", "c", "d", "fe80::1", "mac", "10.0.0.0/8")
	f.Add("x", "y", "z", "w", "not an ip", "", "bad/cidr")

	f.Fuzz(func(t *testing.T, uuid, hostname, arch, osName, ip, mac, other string) {
		c := &Client{
			UUID:     uuid,
			Hostname: hostname,
			Arch:     arch,
			OS:       osName,
			IPs:      []string{ip},
			MACs:     []string{mac},
			Tags:     map[string]string{other: hostname},
		}

		for _, filter := range []*Filter{
			{UUID: other, Hostname: other, Arch: other, OS: other},
			{IP: other},
			{MAC: other},
			{IP: other, MAC: other, Tags: map[string]string{other: other}},
		} {
			c.Matches(filter)
		}

		if !c.Matches(nil) {
			t.Fatal("nil filter does not match")
		}
		if !c.Matches(&Filter{}) {
			t.Fatal("empty filter does not match")
		}

		own := &Filter{
			UUID:     uuid,
			Hostname: hostname,
			Arch:     arch,
			OS:       osName,
			MAC:      mac,
			Tags:     map[string]string{other: hostname},
		}
		if net.ParseIP(ip) != nil {
			own.IP = ip
		}
		if !c.Matches(own) {
			t.Fatalf("filter %+v does not match its own client %+v", own, c)
		}

		rejects := []*Filter{
			{MAC: mac + "x"},
			{Tags: map[string]string{other + "x": "v"}},
		}
		if parsed := net.ParseIP(ip); parsed != nil {
			changed := slices.Clone(parsed)
			changed[len(changed)-1]++
			rejects = append(rejects, &Filter{IP: changed.String()})
		}
		for _, filter := range rejects {
			if c.Matches(filter) {
				t.Fatalf("filter %+v matches client %+v", filter, c)
			}
		}
	})
}

func TestClientMatchesAddresses(t *testing.T) {
	c := &Client{
		IPs:  []string{"10.0.0.5", "fd00::5"},
		MACs: []string{"00:11:22:33:44:55", "00:11:22:33:44:66", "AA:BB:CC:DD:EE:FF"},
		Tags: map[string]string{"role": "web"},
	}

	for _, tc := range []struct {
		filter Filter
		want   bool
	}{
		{Filter{IP: "10.0.0.5"}, true},
		{Filter{IP: "fd00::5"}, true},
		{Filter{IP: "10.0.0.6"}, false},
		{Filter{IP: "fd00::6"}, false},
		{Filter{IP: "10.0.0.0/24"}, true},
		{Filter{IP: "10.0.1.0/24"}, false},
		{Filter{IP: "fd00::/64"}, true},
		{Filter{IP: "fd01::/64"}, false},
		{Filter{MAC: "00:11:22:33:44:66"}, true},
		{Filter{MAC: "00:11:22:33:44:77"}, false},
		{Filter{MAC: "aa:bb:cc:dd:ee:ff"}, true},
		{Filter{MAC: "Aa:bB:cC:Dd:EE:ff"}, true},
		{Filter{MAC: "AA:BB:CC:DD:EE:00"}, false},
		{Filter{IP: "10.0.0.5", MAC: "00:11:22:33:44:55"}, true},
		{Filter{IP: "10.0.0.5", MAC: "00:11:22:33:44:77"}, false},
		{Filter{IP: "10.0.0.6", MAC: "00:11:22:33:44:55"}, false},
		{Filter{Tags: map[string]string{"role": "web"}}, true},
		{Filter{Tags: map[string]string{"role": "db"}}, false},
		{Filter{Tags: map[string]string{"zone": "a"}}, false},
	} {
		if got := c.Matches(&tc.filter); got != tc.want {
			t.Errorf("Matches(%+v) = %v, want %v", tc.filter, got, tc.want)
		}
	}
}

func TestUnmangleByteOrder(t *testing.T) {
	for in, want := range map[string]string{
		"00112233-4455-6677-8899-aabbccddeeff": "33221100-5544-7766-8899-aabbccddeeff",
		sessionUUID:                            "3e5a8a0b-2d6f-1b4c-9e7a-3d5f1c2b4a69",
		"ABCDEF01-2345-6789-ABCD-EF0123456789": "01efcdab-4523-8967-abcd-ef0123456789",
	} {
		if got := unmangle(in); got != want {
			t.Errorf("unmangle(%v) = %v, want %v", in, got, want)
		}
	}
}

func FuzzUnmangleRoundTrip(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte("0123456789abcdef"))
	f.Add([]byte{0xff, 0x00, 0x10, 0x01, 0xab, 0xcd, 0xef, 0x12, 0x34, 0x56, 0x78, 0x9a, 0xbc, 0xde, 0xf0, 0x0f, 0x99})

	f.Fuzz(func(t *testing.T, data []byte) {
		var b [16]byte
		copy(b[:], data)
		u := fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])

		got := unmangle(u)
		if len(got) != 36 {
			t.Fatalf("unmangle(%v) = %q, want 36 characters", u, got)
		}
		if got[19:] != u[19:] {
			t.Fatalf("unmangle(%v) = %q, want the last two groups unchanged", u, got)
		}
		if again := unmangle(got); again != u {
			t.Fatalf("unmangle(unmangle(%v)) = %q", u, again)
		}
	})
}

// A guest with an arbitrary UUID and message must not stop the server, act for
// the other VM, or write outside its own response folders.
func FuzzGuestMessages(f *testing.F) {
	const (
		heartbeat = iota
		tunnel
		upload
		request
		pipe
		ufs
		unknown
		kinds
	)

	// a kind plus kinds is the same message to a server with the other UseVMs
	for kind := uint8(0); kind < 2*kinds; kind++ {
		// a normal message of each type
		f.Add(kind, sessionUUID, sessionUUID, "shared", []byte("data"), int64(0), uint32(0o644), 1, true)

		for _, uuid := range []string{"x", "", "..", "../../../../escaped", otherUUID, unmangle(sessionUUID), unmangle(otherUUID)} {
			f.Add(kind, uuid, uuid, uuid, []byte("data"), int64(0), uint32(0o644), 1, true)
			f.Add(kind, sessionUUID, uuid, uuid, []byte("data"), int64(0), uint32(0o644), 1, true)
		}
	}
	for _, kind := range []uint8{upload, upload + kinds} {
		f.Add(kind, sessionUUID, "", "empty", []byte{}, int64(0), uint32(0o644), 1, true)
		f.Add(kind, sessionUUID, "", "tool", []byte("x"), int64(0), uint32(0o755|os.ModeSetuid), 1, true)
		f.Add(kind, sessionUUID, "", "hole", []byte("x"), int64(-1), uint32(0o644), 1, true)
		f.Add(kind, sessionUUID, "", "unfinished", []byte("x"), int64(0), uint32(0o644), -1, false)
		f.Add(kind, sessionUUID, "", "../x", []byte("x"), int64(0), uint32(0o644), 1, true)
	}
	for mode := range 6 {
		f.Add(uint8(pipe), sessionUUID, "", "p", []byte("data"), int64(0), uint32(0), mode, false)
	}
	f.Add(uint8(tunnel), sessionUUID, "", "", []byte("\x03\x04\x00garbage"), int64(0), uint32(0), 0, false)

	f.Fuzz(func(t *testing.T, kind uint8, hello, uuid, name string, data []byte, offset int64, mode uint32, id int, eof bool) {
		if kind%2 != 0 && (hello == "." || hello == ".." || strings.Contains(hello, "/")) {
			t.Skip("a server without VMs accepts a path as the UUID")
		}
		if kind%kinds == upload && filepath.IsLocal(name) && filepath.Clean(name) == "." {
			t.Skip("the name is the folder of the client")
		}

		tmp := t.TempDir()
		vm, other := newSessionVM(sessionUUID), newSessionVM(otherUUID)
		s := newCCTestServer(vm, other)
		s.UseVMs = kind%2 == 0
		s.path = filepath.Join(tmp, "a", "b", "files")
		s.plumber = miniplumber.New(nil)
		s.commands[1] = &Command{ID: 1}
		writeStaged(t, s.path, "shared", "shared data")

		s.handlerDone = make(chan struct{})
		go s.responseHandler()

		victim := newGuestClient(otherUUID, drainConn(t))
		s.clients[otherUUID] = victim

		c, p, err := handshakePipe(t, s, "", clientHello(hello), "")
		if err != nil {
			if c, p, err = handshakePipe(t, s, "", clientHello(sessionUUID), ""); err != nil {
				t.Fatalf("handshake: %v", err)
			}
		}
		done := startSession(t, s, c)

		m := Message{UUID: uuid}
		switch kind % kinds {
		case heartbeat:
			m.Type = MESSAGE_CLIENT
			m.Client = &Client{
				UUID:      uuid,
				Hostname:  name,
				Tags:      map[string]string{name: uuid},
				Responses: []*Response{{ID: id, Stdout: string(data), Stderr: name, RecordExitCode: eof}},
			}
		case tunnel:
			m.Type = MESSAGE_TUNNEL
			m.Tunnel = data
		case upload:
			m.Type = MESSAGE_FILE
			m.File = &File{ID: id, Name: name, Perm: os.FileMode(mode), Data: data, Offset: offset, EOF: eof}
		case request:
			m.Type = MESSAGE_FILE
			m.File = &File{Name: name, Size: offset, Hash: uuid}
		case pipe:
			m.Type = MESSAGE_PIPE
			m.Pipe, m.PipeMode, m.PipeData = name, id, string(data)
		case ufs:
			m.Type = MESSAGE_UFS
			m.UfsMode, m.Tunnel = id, data
		case unknown:
			m.Type = Type(id)
		}
		if err := p.enc.Encode(&m); err != nil {
			t.Fatalf("send: %v", err)
		}
		p.conn.Close()
		waitHandler(t, done)
		close(s.responses)
		<-s.handlerDone

		root := filepath.Join(s.path, RESPONSE_PATH)
		err = filepath.WalkDir(tmp, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if path == root || strings.HasPrefix(root, path+string(filepath.Separator)) || path == filepath.Join(s.path, "shared") {
				return nil
			}

			rel, err := filepath.Rel(root, path)
			parts := strings.Split(rel, string(filepath.Separator))
			if _, numErr := strconv.Atoi(parts[0]); err != nil || numErr != nil || (len(parts) > 1 && parts[1] != c.uuid) {
				t.Errorf("client %q made %q", c.uuid, path)
			}
			if len(parts) <= 2 && !d.IsDir() {
				t.Errorf("client %q made the file %q in place of a folder", c.uuid, path)
			}
			// the guest can set each bit of the mode
			if fi, err := d.Info(); err != nil || fi.Mode()&^(os.ModeDir|os.ModePerm|os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0 {
				t.Errorf("mode of %q = %v, %v", path, fi.Mode(), err)
			}
			return nil
		})
		if err != nil {
			t.Error(err)
		}

		if tags := other.setTags(); len(tags) != 0 {
			t.Errorf("client %q set the tags %v of the other VM", c.uuid, tags)
		}
		if s.clients[otherUUID] != victim || !victim.checkin.IsZero() {
			t.Errorf("client %q checked in for the other VM", c.uuid)
		}
		if got := s.GetCommand(1).CheckedIn; slices.ContainsFunc(got, func(u string) bool { return u != c.uuid }) {
			t.Errorf("client %q responded as %q", c.uuid, got)
		}
	})
}
