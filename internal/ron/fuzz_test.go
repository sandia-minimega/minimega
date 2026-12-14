// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package ron

import (
	"bytes"
	"encoding/gob"
	"fmt"
	"io"
	"net"
	"slices"
	"testing"
	"time"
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
		MACs: []string{"00:11:22:33:44:55", "00:11:22:33:44:66"},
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

// A bad uuid must log an error and return "", not exit the process.
func TestUnmangleBadUUID(t *testing.T) {
	dump := captureWarnings(t)
	for _, in := range []string{"", "not-a-uuid"} {
		if got := unmangle(in); got != "" {
			t.Errorf("unmangle(%q) = %q, want empty", in, got)
		}
	}
	if n := len(dump()); n != 2 {
		t.Errorf("got %d error lines, want 2", n)
	}
}
