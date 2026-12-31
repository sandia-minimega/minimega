// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package qmp

import (
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
)

const defaultGreeting = `{"QMP":{"version":{"qemu":{"micro":0,"minor":2,"major":8}},"capabilities":[]}}`

// fakeT is the part of *testing.T and *rapid.T that the fake uses.
type fakeT interface {
	Helper()
	Fatalf(format string, args ...any)
	Cleanup(func())
}

// fakeConfig sets the behavior of a fake peer. The zero value gives a good handshake
// and answers each command with {"return":{}}.
type fakeConfig struct {
	greeting  string // first line; default defaultGreeting
	capsReply string // reply to qmp_capabilities; default `{"return":{}}`; one that is not an object ends the conn
	closeRead bool   // shut down the read side of the peer before the greeting
	// handle returns the lines to write for a command (each gets "\n"), and
	// whether to close the conn after them. Default: `{"return":{}}`, false.
	handle func(cmd map[string]interface{}) (lines []string, hangup bool)
}

// fake is a QMP peer on a unix socket that accepts one connection.
type fake struct {
	path string
	cfg  fakeConfig
	l    net.Listener

	mu       sync.Mutex
	conn     net.Conn
	closed   bool
	received []map[string]interface{}

	wmu  sync.Mutex
	done chan struct{}
}

// newFake starts a fake peer. Its cleanup stops the peer and removes its folder.
func newFake(t fakeT, cfg fakeConfig) *fake {
	t.Helper()

	if cfg.greeting == "" {
		cfg.greeting = defaultGreeting
	}
	if cfg.capsReply == "" {
		cfg.capsReply = `{"return":{}}`
	}
	if cfg.handle == nil {
		cfg.handle = func(map[string]interface{}) ([]string, bool) {
			return []string{`{"return":{}}`}, false
		}
	}

	// os.MkdirTemp keeps the path short: a socket path has at most 108 bytes.
	dir, err := os.MkdirTemp("", "qmp")
	if err != nil {
		t.Fatalf("make the socket folder: %v", err)
	}
	path := filepath.Join(dir, "qmp")
	l, err := net.Listen("unix", path)
	if err != nil {
		_ = os.RemoveAll(dir)
		t.Fatalf("listen on %s: %v", path, err)
	}

	f := &fake{path: path, cfg: cfg, l: l, done: make(chan struct{})}
	t.Cleanup(func() {
		_ = l.Close()
		f.mu.Lock()
		f.closed = true
		if f.conn != nil {
			_ = f.conn.Close()
		}
		f.mu.Unlock()
		<-f.done
		_ = os.RemoveAll(dir)
	})

	go f.serve()

	return f
}

func (f *fake) serve() {
	defer close(f.done)

	conn, err := f.l.Accept()
	if err != nil {
		return
	}
	defer conn.Close()

	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return
	}
	f.conn = conn
	f.mu.Unlock()

	if f.cfg.closeRead {
		if uc, ok := conn.(*net.UnixConn); ok {
			_ = uc.CloseRead()
		}
	}

	f.send(f.cfg.greeting)

	dec := json.NewDecoder(conn)
	for first := true; ; first = false {
		var cmd map[string]interface{}
		if err := dec.Decode(&cmd); err != nil {
			return
		}

		f.mu.Lock()
		f.received = append(f.received, cmd)
		f.mu.Unlock()

		if first {
			// as in QEMU, the reply has the id of the command
			var reply map[string]interface{}
			if json.Unmarshal([]byte(f.cfg.capsReply), &reply) != nil || reply == nil {
				f.send(f.cfg.capsReply)
				return
			}
			if id, ok := cmd["id"]; ok {
				reply["id"] = id
			}
			line, _ := json.Marshal(reply)
			f.send(string(line))
			continue
		}

		lines, hangup := f.cfg.handle(cmd)
		for _, line := range lines {
			f.send(line)
		}
		if hangup {
			f.hangup()
		}
	}
}

// dial connects to the fake. Its cleanup hangs up and waits for the reader of
// the Conn to stop.
func (f *fake) dial(t fakeT) *Conn {
	t.Helper()

	q, err := Dial(f.path)
	if err != nil {
		t.Fatalf("Dial(%s): %v", f.path, err)
	}
	t.Cleanup(func() {
		f.hangup()
		drain(&q)
		q.conn.Close()
	})

	return &q
}

// drain reads events and replies until the reader of q stops. A full reply
// channel would block the reader, so it reads both.
func drain(q *Conn) {
	events, replies := q.messageAsync, q.messageSync
	for events != nil || replies != nil {
		select {
		case _, ok := <-events:
			if !ok {
				events = nil
			}
		case _, ok := <-replies:
			if !ok {
				replies = nil
			}
		}
	}
}

// send writes line and a newline to the accepted conn.
func (f *fake) send(line string) {
	f.mu.Lock()
	conn := f.conn
	f.mu.Unlock()
	if conn == nil {
		return
	}

	f.wmu.Lock()
	defer f.wmu.Unlock()
	_, _ = io.WriteString(conn, line+"\n")
}

// hangup closes the accepted conn. It is safe to call more than once.
func (f *fake) hangup() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.conn != nil {
		_ = f.conn.Close()
	}
}

// commands returns the values that the fake received, the capabilities request first.
func (f *fake) commands() []map[string]interface{} {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]map[string]interface{}(nil), f.received...)
}

// calls runs each command method of Conn with fixed arguments.
var calls = []struct {
	name string
	run  func(q *Conn) error
}{
	{"Raw", func(q *Conn) error { _, err := q.Raw(`{"execute":"query-status"}`); return err }},
	{"Status", func(q *Conn) error { _, err := q.Status(); return err }},
	{"Start", func(q *Conn) error { return q.Start() }},
	{"Stop", func(q *Conn) error { return q.Stop() }},
	{"BlockdevEject", func(q *Conn) error { return q.BlockdevEject("ide0-cd0", true) }},
	{"BlockdevChange", func(q *Conn) error { return q.BlockdevChange("ide0-cd0", "/tmp/a.iso") }},
	{"Pmemsave", func(q *Conn) error { return q.Pmemsave("/tmp/mem", 4096) }},
	{"BlockdevSnapshot", func(q *Conn) error { return q.BlockdevSnapshot("/tmp/s.img", "drive0") }},
	{"Screendump", func(q *Conn) error { return q.Screendump("/tmp/s.ppm") }},
	{"SaveDisk", func(q *Conn) error { return q.SaveDisk("/tmp/d.img", "drive0") }},
	{"MigrateDisk", func(q *Conn) error { return q.MigrateDisk("/tmp/m") }},
	{"QueryMigrate", func(q *Conn) error { _, err := q.QueryMigrate(); return err }},
	{"QueryBlock", func(q *Conn) error { _, err := q.QueryBlock(); return err }},
	{"QueryBlockJobs", func(q *Conn) error { _, err := q.QueryBlockJobs(); return err }},
	{"HumanMonitorCommand", func(q *Conn) error { _, err := q.HumanMonitorCommand("info status"); return err }},
	{"DriveAdd", func(q *Conn) error { _, err := q.DriveAdd("d1", "/tmp/a.img"); return err }},
	{"USBDeviceAdd", func(q *Conn) error { _, err := q.USBDeviceAdd("u1", "usb-bus.0", "S1"); return err }},
	{"NetDevAdd", func(q *Conn) error { _, err := q.NetDevAdd("tap", "n1", "mega_tap1"); return err }},
	{"NicAdd", func(q *Conn) error {
		_, err := q.NicAdd("nic1", "n1", "pci.1", "e1000", "00:11:22:33:44:55")
		return err
	}},
	{"USBDeviceDel", func(q *Conn) error { _, err := q.USBDeviceDel("u1"); return err }},
	{"DriveDel", func(q *Conn) error { _, err := q.DriveDel("d1"); return err }},
}
