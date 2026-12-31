// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"io"
	"net"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/ron"
)

// muxVM is a ron.VM for an agent that connects to a test server.
type muxVM struct{ uuid string }

func (vm *muxVM) GetNamespace() string        { return "" }
func (vm *muxVM) GetUUID() string             { return vm.uuid }
func (vm *muxVM) SetCCActive(bool)            {}
func (vm *muxVM) GetTags() map[string]string  { return nil }
func (vm *muxVM) SetTag(string, string)       {}
func (vm *muxVM) Info(string) (string, error) { return "", nil }

// muxProxy passes the agent connections to the ron server. It counts the
// connections, and it can write bytes to the agents as if the server sent
// them.
type muxProxy struct {
	path string

	mu     sync.Mutex
	dials  int
	agents []net.Conn
}

func startMuxProxy(t *testing.T, path, target string) *muxProxy {
	t.Helper()

	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })

	p := &muxProxy{path: path}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			s, err := net.Dial("unix", target)
			if err != nil {
				c.Close()
				continue
			}

			p.mu.Lock()
			p.dials++
			p.agents = append(p.agents, c)
			p.mu.Unlock()

			// close both ends when one side closes, as a direct connection
			pipe := func(dst, src net.Conn) {
				io.Copy(dst, src)
				dst.Close()
				src.Close()
			}
			go pipe(c, s)
			go pipe(s, c)
		}
	}()
	return p
}

func (p *muxProxy) connections() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.dials
}

// inject writes b to the agents, as if the server sent it.
func (p *muxProxy) inject(b []byte) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range p.agents {
		c.Write(b)
	}
}

// waitLong waits up to 20 seconds, because the agent runs as its own process.
func waitLong(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out: %v", what)
}

// Before, the agent connected again only after EOF or a read timeout. A
// message that the agent cannot decode ended mux, and the agent stayed
// connected to nothing. Now every read error makes the agent connect again.
func TestMinicccReconnectsAfterBadMessage(t *testing.T) {
	exe := filepath.Join(t.TempDir(), "miniccc")
	if out, err := exec.Command("go", "build", "-o", exe, ".").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}

	dir := t.TempDir()
	const uuid = "a1b2c3d4-0000-4000-8000-000000000001"

	s, err := ron.NewServer(filepath.Join(dir, "ron"), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Destroy()
	s.RegisterVM(&muxVM{uuid: uuid})

	sock := filepath.Join(dir, "ron.sock")
	if err := s.ListenUnix(sock, uuid); err != nil {
		t.Fatal(err)
	}
	proxy := startMuxProxy(t, filepath.Join(dir, "proxy.sock"), sock)

	cmd := exec.Command(exe, "-uuid", uuid, "-family", "unix", "-parent", proxy.path, "-path", filepath.Join(dir, "miniccc"), "-level", "error")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cmd.Process.Signal(syscall.SIGTERM)
		cmd.Wait()
	}()

	waitLong(t, "first connection", func() bool { return s.HasClient(uuid) })

	proxy.inject([]byte("\x07garbage"))

	waitLong(t, "second connection", func() bool { return proxy.connections() >= 2 })
}
