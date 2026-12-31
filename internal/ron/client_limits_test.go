// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package ron

import (
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
)

// A client sends its pipes and runs its commands again on each connection, so
// a refused pipe name must not close the connection.
func TestRefusedPipeNameKeepsConnection(t *testing.T) {
	s := newTestServer(t, nil)
	vm, path := s.bind(t, uuidA)
	a := mustDial(t, s, path, "", uuidA)

	for _, name := range []string{"a/b", "other//pipe", "", "a\nb", strings.Repeat("p", maxFieldLen+1)} {
		for mode := PIPE_NEW_READER; mode <= PIPE_DATA; mode++ {
			a.send(t, &Message{Type: MESSAGE_PIPE, Pipe: name, PipeMode: mode, PipeData: "x"})
		}
	}
	a.setTag(t, vm, "alive", "yes")

	s.clientLock.Lock()
	c := s.clients[uuidA]
	s.clientLock.Unlock()

	c.pipeLock.Lock()
	defer c.pipeLock.Unlock()
	if n := len(c.pipeReaders) + len(c.pipeWriters); n != 0 {
		t.Fatalf("the server opened %d pipes with a refused name", n)
	}
}

// fileNames returns the paths of the files below dir, relative to it.
func fileNames(t *testing.T, dir string) []string {
	t.Helper()

	var names []string
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if os.IsNotExist(err) {
			return nil
		} else if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		names = append(names, rel)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return names
}

// A file over a limit must not close the connection, or the server sends the
// recv command again for ever. The response to the command must have the error.
func TestUploadOverLimit(t *testing.T) {
	for _, tt := range []struct {
		name   string
		window uploadWindow
		parts  []File
		want   string
	}{
		{
			// the last part fits again, but the file has a hole
			name:   "bytes in one hour",
			window: uploadWindow{bytes: MaxUploadPerHour - 200},
			parts:  []File{{Data: []byte("a")}, {Data: make([]byte, 200), Offset: 1}, {Data: []byte("z"), Offset: 201, EOF: true}},
			want:   `minimega refused file "big": more than 4294967296 bytes in one hour`,
		},
		{
			name:   "no bytes left for the response",
			window: uploadWindow{bytes: MaxUploadPerHour},
			parts:  []File{{Data: []byte("a"), EOF: true}},
			want:   "minimega dropped the output: more than 4294967296 bytes in one hour",
		},
		{
			name:   "files in one hour",
			window: uploadWindow{entries: MaxUploadEntriesPerHour},
			parts:  []File{{Data: []byte("a")}, {Data: []byte("b"), Offset: 1, EOF: true}},
			want:   `minimega refused file "big": more than 65536 files and directories in one hour`,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestServer(t, nil)
			vm, path := s.bind(t, uuidA)

			tt.window.start = time.Now()
			s.uploadLock.Lock()
			s.uploads[uuidA] = &tt.window
			s.uploadLock.Unlock()

			id := s.NewCommand(&Command{FilesRecv: []string{"/big"}})
			a := mustDial(t, s, path, "", uuidA)
			polltest.Until(t, "the command is sent", func() bool { return s.GetCommand(id).Issued == 1 })

			for _, f := range tt.parts {
				f.ID, f.Name = id, "big"
				a.send(t, &Message{Type: MESSAGE_FILE, File: &f})
			}
			a.send(t, &Message{Type: MESSAGE_CLIENT, Client: &Client{Hostname: "guest", Responses: []*Response{{ID: id}}}})
			polltest.Until(t, "the response arrived", func() bool { return len(s.GetCommand(id).CheckedIn) == 1 })

			// the same connection still works, and did not get the command again
			a.setTag(t, vm, "alive", "yes")
			if n := s.GetCommand(id).Issued; n != 1 {
				t.Errorf("the command was sent %d times, want 1", n)
			}

			dir := filepath.Join(s.responsePath(&id), uuidA)
			if got := fileNames(t, dir); !slices.Equal(got, []string{"exitcode", "stderr"}) {
				t.Errorf("files in the response directory = %q, want only exitcode and stderr", got)
			}
			if got, _ := os.ReadFile(filepath.Join(dir, "stderr")); string(got) != tt.want {
				t.Errorf("stderr = %q, want %q", got, tt.want)
			}
			if got, _ := os.ReadFile(filepath.Join(dir, "exitcode")); string(got) != "-1" {
				t.Errorf("exit code = %q, want -1", got)
			}
		})
	}
}

// A single file has no size limit. The file here is sparse.
func TestUploadLargeFile(t *testing.T) {
	const offset = 3 << 30

	s := newTestServer(t, nil)
	_, path := s.bind(t, uuidA)

	id := s.NewCommand(&Command{FilesRecv: []string{"/big"}})
	a := mustDial(t, s, path, "", uuidA)
	polltest.Until(t, "the command is sent", func() bool { return s.GetCommand(id).Issued == 1 })

	for _, f := range []File{{Data: []byte("a")}, {Data: []byte("z"), Offset: offset, EOF: true}} {
		f.ID, f.Name, f.Perm = id, "big", 0644
		a.send(t, &Message{Type: MESSAGE_FILE, File: &f})
	}
	a.send(t, &Message{Type: MESSAGE_CLIENT, Client: &Client{Hostname: "guest", Responses: []*Response{{ID: id}}}})
	polltest.Until(t, "the response arrived", func() bool { return len(s.GetCommand(id).CheckedIn) == 1 })

	dir := filepath.Join(s.responsePath(&id), uuidA)
	if got := fileNames(t, dir); !slices.Equal(got, []string{"big"}) {
		t.Fatalf("files in the response directory = %q, want only big", got)
	}
	if fi, err := os.Stat(filepath.Join(dir, "big")); err != nil {
		t.Error(err)
	} else if fi.Size() != offset+1 {
		t.Errorf("size = %d, want %d", fi.Size(), offset+1)
	}
}

// A guest must not fill the memory of the host with refused files.
func TestRefusedFilesBounded(t *testing.T) {
	s := &Server{}
	c := &client{uuid: uuidA}

	for i := 0; i < 10*maxRefusedFiles; i++ {
		s.refuseFile(c, &File{ID: 1, Name: fmt.Sprintf("%d%s", i, strings.Repeat("n", maxNameLen-8))}, "too large")
	}

	r := &Response{ID: 1, Stderr: "guest error"}
	c.reportRefused(r)

	lines := strings.Split(r.Stderr, "\n")
	if len(lines) != maxRefusedFiles+2 || lines[0] != "guest error" || lines[len(lines)-1] != "minimega refused more files" {
		t.Errorf("stderr has %d lines, first %q, last %q", len(lines), lines[0], lines[len(lines)-1])
	}
	if max := (maxRefusedFiles + 2) * 2 * maxErrorLog; len(r.Stderr) > max {
		t.Errorf("stderr has %d bytes, want at most %d", len(r.Stderr), max)
	}
	if len(c.refused) != 0 {
		t.Error("the refused files stay after the response")
	}
}

// The temporary file of an upload that did not finish must go when the client
// disconnects.
func TestUnfinishedUploadRemoved(t *testing.T) {
	for _, tt := range []struct {
		name    string
		refused bool
	}{
		{name: "x"},
		{name: "sub/x"},
		{name: ".", refused: true},
		{name: "a/..", refused: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestServer(t, nil)
			_, path := s.bind(t, uuidA)
			id := s.NewCommand(&Command{FilesRecv: []string{"/x"}})
			a := mustDial(t, s, path, "", uuidA)

			a.send(t, &Message{Type: MESSAGE_FILE, File: &File{ID: id, Name: tt.name, Data: []byte("a")}})
			if !tt.refused {
				polltest.Until(t, "the temporary file exists", func() bool {
					return len(fileNames(t, s.responsePath(nil))) == 1
				})
			}

			a.conn.Close()
			polltest.Until(t, "the client is removed", func() bool { return !s.HasClient(uuidA) })

			if got := fileNames(t, s.responsePath(nil)); len(got) != 0 {
				t.Errorf("files after the disconnect: %q", got)
			}
		})
	}
}

// wantRefused checks that the server at path refuses the handshake message m.
func wantRefused(t *testing.T, s *Server, path string, m Message) {
	t.Helper()

	conn, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}

	select {
	case reply, ok := <-startPeer(t, conn, "", m).reply:
		if ok {
			t.Errorf("the server accepted the handshake: %+v", reply.Client)
		}
	case <-time.After(5 * time.Second):
		t.Error("the server did not close the connection")
	}
	if n := s.Clients(); n != 0 {
		t.Errorf("%d clients after a refused handshake", n)
	}
}

func TestHandshakeValidatesClient(t *testing.T) {
	s := newTestServer(t, nil)
	_, path := s.bind(t, uuidA)

	m := clientHello(uuidA)
	m.Client.Tags = map[string]string{"k": "v\x00"}
	wantRefused(t, s.Server, path, m)
}

// Without VMs, the UUID of a client can be any token, and the server uses it
// as the name of a directory.
func TestHandshakeValidatesUUIDWithoutVMs(t *testing.T) {
	s := newTestServer(t, nil)
	s.UseVMs = false

	path := filepath.Join(s.sockDir, "cc")
	if err := s.ListenUnix(path); err != nil {
		t.Fatal(err)
	}
	wantRefused(t, s.Server, path, clientHello("../../x"))
}

// activeHookVM calls onActive when the server sets cc_active.
type activeHookVM struct {
	*fakeVM
	onActive func()
}

func (v *activeHookVM) SetCCActive(active bool) {
	if active {
		v.onActive()
	}
}

// The server can route a command to a client as soon as the client is in the
// client list, also before the reply to its handshake. Run it with -race.
func TestHandshakeReplyDuringRoute(t *testing.T) {
	s := newTestServer(t, nil)
	s.NewCommand(&Command{Filter: &Filter{Tags: map[string]string{"name": "x"}}})

	var once sync.Once
	routed := make(chan struct{})
	s.RegisterVM(&activeHookVM{
		fakeVM: &fakeVM{uuid: uuidA, tags: map[string]string{}},
		onActive: func() {
			once.Do(func() {
				go func() {
					defer close(routed)
					s.sendCommands(uuidA)
				}()
			})
		},
	})

	path := filepath.Join(s.sockDir, "cc")
	if err := s.ListenUnixBound(path, uuidA, -1); err != nil {
		t.Fatal(err)
	}
	mustDial(t, s, path, "", uuidA)
	<-routed
}

// gateConn holds the end of each large write until gate closes.
type gateConn struct {
	net.Conn
	gate chan struct{}
}

func (c *gateConn) Write(p []byte) (int, error) {
	// the server can read a part of the message with the message before it
	const first = LargeMessageSize + 64<<10
	if len(p) <= first {
		return c.Conn.Write(p)
	}

	n, err := c.Conn.Write(p[:first])
	if err != nil {
		return n, err
	}
	<-c.gate
	m, err := c.Conn.Write(p[first:])
	return n + m, err
}

// A large message on a client connection must take one of the slots that all
// clients share.
func TestLargeMessageTakesSharedSlot(t *testing.T) {
	handled := make(chan struct{}, 1)
	s := newTestServer(t, func(*Message) { handled <- struct{}{} })
	_, path := s.bind(t, uuidA)

	conn, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	gate := make(chan struct{})
	open := sync.OnceFunc(func() { close(gate) })
	defer open()

	a, _, err := handshake(t, &gateConn{Conn: conn, gate: gate}, "")
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}

	for i := 0; i < MaxLargeMessages; i++ {
		largeMessages <- struct{}{}
	}
	defer func() {
		for i := 1; i < MaxLargeMessages; i++ {
			<-largeMessages
		}
	}()

	sent := make(chan error, 1)
	go func() {
		sent <- a.enc.Encode(&Message{Type: MESSAGE_CLIENT, Client: &Client{Hostname: strings.Repeat("h", 2*LargeMessageSize)}})
	}()

	// free one slot: the message takes it and keeps it until it is complete
	<-largeMessages
	polltest.Until(t, "the message takes the free slot", func() bool { return len(largeMessages) == MaxLargeMessages })

	open()
	if err := <-sent; err != nil {
		t.Fatalf("send: %v", err)
	}
	polltest.Within(t, "the large message", func() { <-handled })
	polltest.Until(t, "the slot is free", func() bool { return len(largeMessages) == MaxLargeMessages-1 })
}

// The size of a client update must count against MaxQueuedResponses until the
// response handler is done with it.
func TestQueuedUpdateCountsBytes(t *testing.T) {
	s := newTestServer(t, nil)
	_, path := s.bind(t, uuidA)
	a := mustDial(t, s, path, "", uuidA)

	queued := func() int64 {
		s.queueLock.Lock()
		defer s.queueLock.Unlock()
		return s.queued
	}

	const size = 1000
	func() {
		// the response handler waits for this lock
		s.clientLock.Lock()
		defer s.clientLock.Unlock()

		a.send(t, &Message{Type: MESSAGE_CLIENT, Client: &Client{Responses: []*Response{{ID: 1, Stdout: strings.Repeat("x", size)}}}})
		polltest.Until(t, "the update counts", func() bool { return queued() > size })
	}()

	polltest.Until(t, "the update is done", func() bool { return queued() == 0 })
}

func TestBoundListenerConnLimit(t *testing.T) {
	s := newTestServer(t, nil)
	_, path := s.bind(t, uuidA)

	var conns []net.Conn
	for i := 0; i <= MaxBoundConns; i++ {
		conn, err := net.Dial("unix", path)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(5 * time.Second))
		conns = append(conns, conn)
	}

	if _, err := conns[MaxBoundConns].Read(make([]byte, 1)); err != io.EOF {
		t.Errorf("read on connection %d = %v, want EOF", MaxBoundConns+1, err)
	}

	// the server answers the magic bytes on the others
	for i, conn := range conns[:MaxBoundConns] {
		buf := make([]byte, 3)
		if _, err := io.WriteString(conn, "RON"); err != nil {
			t.Fatal(err)
		}
		if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != "RON" {
			t.Errorf("connection %d: read %q, %v", i+1, buf, err)
		}
	}
}

// A plumber reader that never reads must not hold Destroy.
func TestDestroyWithStalledPipe(t *testing.T) {
	data := make(chan struct{}, 16)
	s := newTestServer(t, func(m *Message) {
		if m.PipeMode == PIPE_DATA {
			data <- struct{}{}
		}
	})
	_, path := s.bind(t, uuidA)
	a := mustDial(t, s, path, "", uuidA)

	r := s.plumber.NewReader("p")
	defer r.Close()

	a.send(t, &Message{Type: MESSAGE_PIPE, Pipe: "p", PipeMode: PIPE_NEW_WRITER})
	// the plumber holds one value, and the handler waits with the next one
	for i := 0; i < 3; i++ {
		a.send(t, &Message{Type: MESSAGE_PIPE, Pipe: "p", PipeMode: PIPE_DATA, PipeData: "x"})
	}
	polltest.Within(t, "the pipe data", func() { <-data; <-data })

	polltest.Within(t, "Destroy", s.Destroy)
}
