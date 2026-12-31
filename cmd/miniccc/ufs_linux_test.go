// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Harvey-OS/ninep/protocol"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/internal/ron"
)

// ufsHost is the kernel of the host: it sends 9p requests to the agent.
type ufsHost struct {
	t    *testing.T
	msgs <-chan *ron.Message
	got  []byte
}

// openUFS starts a UFS session. It shares the folder root, or the file system of
// the guest if root is empty.
func openUFS(t *testing.T, root string) *ufsHost {
	t.Helper()

	if root != "" {
		setVar(t, &ufsRoot, func() string { return root })
	}
	u := &ufsHost{t: t, msgs: fakeServer(t)}
	ufsMessage(&ron.Message{UfsMode: ron.UFS_OPEN})
	t.Cleanup(ufsReset)
	return u
}

// packet returns a 9p packet.
func packet(marshal func(b *bytes.Buffer)) []byte {
	var b bytes.Buffer
	marshal(&b)
	return b.Bytes()
}

// send sends data to the agent, in one message for each part.
func (u *ufsHost) send(parts ...[]byte) {
	u.t.Helper()

	polltest.Within(u.t, "the 9p message", func() {
		for _, p := range parts {
			ufsMessage(&ron.Message{UfsMode: ron.UFS_DATA, Tunnel: p})
		}
	})
}

// reply returns the type and the body, after the tag, of the next 9p answer.
func (u *ufsHost) reply() (protocol.MType, *bytes.Buffer) {
	u.t.Helper()

	size := func() int { return int(u.got[0]) | int(u.got[1])<<8 | int(u.got[2])<<16 }
	for deadline := time.After(5 * time.Second); len(u.got) < 7 || len(u.got) < size(); {
		select {
		case m := <-u.msgs:
			if m.Type != ron.MESSAGE_UFS || m.UfsMode != ron.UFS_DATA {
				u.t.Fatalf("message = %+v, want UFS data", m)
			}
			u.got = append(u.got, m.Tunnel...)
		case <-deadline:
			u.t.Fatal("no 9p answer")
		}
	}
	p := u.got[:size()]
	u.got = u.got[size():]
	return protocol.MType(p[4]), bytes.NewBuffer(p[5:])
}

// do sends a request and returns the body of its answer.
func (u *ufsHost) do(want protocol.MType, marshal func(b *bytes.Buffer)) *bytes.Buffer {
	u.t.Helper()

	u.send(packet(marshal))
	typ, body := u.reply()
	if typ == protocol.Rerror {
		msg, _, _ := protocol.UnmarshalRerrorPkt(body)
		u.t.Fatalf("9p error %q, want %v", msg, protocol.RPCNames[want])
	}
	if typ != want {
		u.t.Fatalf("9p answer %v, want %v", protocol.RPCNames[typ], protocol.RPCNames[want])
	}
	return body
}

// walk attaches fid 0 to the root, as a mount does, and walks fid 1 to path.
func (u *ufsHost) walk(path ...string) {
	u.t.Helper()

	u.do(protocol.Rversion, versionRequest)
	u.do(protocol.Rattach, func(b *bytes.Buffer) { protocol.MarshalTattachPkt(b, 1, 0, protocol.NOFID, "root", "") })
	u.do(protocol.Rwalk, func(b *bytes.Buffer) { protocol.MarshalTwalkPkt(b, 1, 0, 1, path) })
}

// read reads the open fid 1.
func (u *ufsHost) read(want string) {
	u.t.Helper()

	body := u.do(protocol.Rread, func(b *bytes.Buffer) { protocol.MarshalTreadPkt(b, 1, 1, 0, 100) })
	if data, _, err := protocol.UnmarshalRreadPkt(body); err != nil || string(data) != want {
		u.t.Errorf("read = %q, %v, want %q", data, err, want)
	}
}

func versionRequest(b *bytes.Buffer) { protocol.MarshalTversionPkt(b, protocol.NOTAG, 32768, "9P2000") }

func openRequest(b *bytes.Buffer) { protocol.MarshalTopenPkt(b, 1, 1, protocol.OREAD) }

// Bug: the open of a named pipe through "cc mount" blocked mux at the next
// request, and the agent did not see the lost connection.
func TestUfsBlockedOpenKeepsMux(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0600); err != nil {
		t.Fatal(err)
	}
	u := openUFS(t, dir)
	u.walk("fifo")
	// ends the open, also when the test fails
	defer func() {
		if f, err := os.OpenFile(fifo, os.O_RDWR, 0); err == nil {
			time.AfterFunc(100*time.Millisecond, func() { f.Close() })
		}
	}()

	u.send(packet(openRequest))
	clunk := packet(func(b *bytes.Buffer) { protocol.MarshalTclunkPkt(b, 2, 0) })
	u.send(clunk, clunk)

	// the next session works while the old one still waits
	ufsMessage(&ron.Message{UfsMode: ron.UFS_CLOSE})
	ufsMessage(&ron.Message{UfsMode: ron.UFS_OPEN})
	u.do(protocol.Rversion, versionRequest)
}

// Bug: a request that arrived in two messages, cut inside its 7-byte header,
// ended the 9p session. The host waited for good for the answers.
func TestUfsSplitRequest(t *testing.T) {
	u := openUFS(t, t.TempDir())

	p := packet(versionRequest)
	for i := 1; i < len(p); i++ {
		u.send(p[:i], p[i:])
		if typ, _ := u.reply(); typ != protocol.Rversion {
			t.Fatalf("cut at %d: answer %v, want Rversion", i, protocol.RPCNames[typ])
		}
	}
}

// "cc mount" shares the whole file system of the guest. A second open does not
// disturb the session, and messages with no session do nothing.
func TestUfsServesGuest(t *testing.T) {
	ufsMessage(&ron.Message{UfsMode: ron.UFS_DATA, Tunnel: []byte("x")})
	ufsMessage(&ron.Message{UfsMode: ron.UFS_CLOSE})

	name := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(name, []byte("data"), 0600); err != nil {
		t.Fatal(err)
	}
	u := openUFS(t, "")
	u.walk(strings.Split(name[1:], "/")...)
	ufsMessage(&ron.Message{UfsMode: ron.UFS_OPEN})
	u.do(protocol.Ropen, openRequest)
	u.read("data")
}

// Bug: after a lost connection, the agent refused the files of the next mount
// ("FID in use") and kept the old ones open.
func TestUfsSessionsAreSeparate(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "f"), []byte("data"), 0600); err != nil {
		t.Fatal(err)
	}
	u := openUFS(t, dir)
	u.walk("f")
	u.do(protocol.Ropen, openRequest)

	ufsReset()
	ufsMessage(&ron.Message{UfsMode: ron.UFS_OPEN})
	u.walk("f")
	u.do(protocol.Ropen, openRequest)
	u.read("data")
}
