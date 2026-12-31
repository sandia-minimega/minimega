// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bytes"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Harvey-OS/ninep/protocol"
	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/internal/miniplumber"
	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/internal/ron"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// muxVM is a ron.VM for an agent that connects to a test server.
type muxVM struct {
	uuid string

	mu   sync.Mutex
	tags map[string]string // what the agent set
}

func (vm *muxVM) SetTag(k, v string) {
	vm.mu.Lock()
	defer vm.mu.Unlock()
	if vm.tags == nil {
		vm.tags = map[string]string{}
	}
	vm.tags[k] = v
}

func (vm *muxVM) tag(k string) string {
	vm.mu.Lock()
	defer vm.mu.Unlock()
	return vm.tags[k]
}

func (vm *muxVM) GetNamespace() string        { return "" }
func (vm *muxVM) GetUUID() string             { return vm.uuid }
func (vm *muxVM) SetCCActive(bool)            {}
func (vm *muxVM) GetTags() map[string]string  { return nil }
func (vm *muxVM) Info(string) (string, error) { return "", nil }

// ccServer is a real ron server with one VM.
type ccServer struct {
	*ron.Server
	dir     string // the files folder
	sock    string
	plumber *miniplumber.Plumber
	vm      *muxVM
}

func newCCServer(t *testing.T) *ccServer {
	t.Helper()

	// a socket path must be short
	dir, err := os.MkdirTemp("", "ccc")
	if err != nil {
		t.Fatal(err)
	}
	s := &ccServer{dir: filepath.Join(dir, "files"), sock: filepath.Join(dir, "cc"), plumber: miniplumber.New(nil), vm: &muxVM{uuid: agentUUID}}
	if s.Server, err = ron.NewServer(s.dir, "", s.plumber); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// Destroy waits 5 s for a client that is still there
		polltest.Until(t, "the client is gone", func() bool { return s.Clients() == 0 })
		s.Destroy()
		os.RemoveAll(dir)
	})
	s.RegisterVM(s.vm)
	if err := s.ListenUnix(s.sock, agentUUID); err != nil {
		t.Fatal(err)
	}
	return s
}

// connected waits until the agent is connected.
func (s *ccServer) connected(t *testing.T) {
	t.Helper()

	polltest.UntilWithin(t, "the agent is connected", 30*time.Second, func() bool { return s.HasClient(agentUUID) })
}

// do posts a command and returns its response and exit code.
func (s *ccServer) do(t *testing.T, c *ron.Command) (ron.ClientResponse, int) {
	t.Helper()

	id := s.NewCommand(c)
	polltest.Until(t, "the command has a response", func() bool { return len(s.GetCommand(id).CheckedIn) == 1 })
	resps, err := s.GetClientResponses(&id)
	if err != nil || len(resps) != 1 {
		t.Fatalf("responses = %+v, %v, want one", resps, err)
	}
	code, err := s.GetExitCode(id, agentUUID)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return resps[0], code
}

// What a user does with cc, from the real server to the real agent.
func TestAgentWithServer(t *testing.T) {
	s := newCCServer(t)
	startAgent(t, agentUUID, func() (net.Conn, error) { return net.Dial("unix", s.sock) })
	s.connected(t)

	t.Run("exec", func(t *testing.T) {
		got, code := s.do(t, &ron.Command{Command: []string{"sh", "-c", "echo out; echo err >&2; exit 3"}})
		if got.Stdout != "out\n" || got.Stderr != "err\n" || code != 3 {
			t.Errorf("response = %+v, exit code %v", got, code)
		}
	})

	t.Run("log level", func(t *testing.T) {
		var logs safeBuffer
		log.AddLogger("test-level", &logs, log.FATAL, false)
		defer log.DelLogger("test-level")
		level := log.WARN
		s.do(t, &ron.Command{Level: &level})
		if got, err := log.GetLevel("test-level"); err != nil || got != level {
			t.Errorf("level = %v, %v, want %v", got, err, level)
		}
	})

	t.Run("send, run, and recv a file", func(t *testing.T) {
		if err := os.WriteFile(filepath.Join(s.dir, "prog"), []byte("#!/bin/sh\necho ran $1\n"), 0755); err != nil {
			t.Fatal(err)
		}
		cmd, err := s.NewFilesSendCommand([]string{"prog"})
		if err != nil {
			t.Fatal(err)
		}
		// a program that is not in $PATH comes from the received files
		cmd.Command = []string{"prog", "x"}
		if got, code := s.do(t, cmd); got.Stdout != "ran x\n" || code != 0 {
			t.Errorf("response = %+v, exit code %v", got, code)
		}

		name := filepath.Join(*f_path, "files", "prog")
		got, _ := s.do(t, &ron.Command{FilesRecv: []string{name}})
		data, err := os.ReadFile(filepath.Join(s.dir, ron.RESPONSE_PATH, strconv.Itoa(got.ID), agentUUID, name))
		if err != nil || !strings.HasSuffix(string(data), "echo ran $1\n") {
			t.Errorf("received file = %q, %v", data, err)
		}
	})

	t.Run("tunnel", func(t *testing.T) {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		go func() {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			io.Copy(conn, conn)
			conn.Close()
		}()

		src := freePort(t)
		dst := l.Addr().(*net.TCPAddr).Port
		polltest.Until(t, "the tunnel is ready", func() bool { return s.Forward(agentUUID, src, "127.0.0.1", dst) == nil })
		conn, err := net.Dial("tcp", "127.0.0.1:"+strconv.Itoa(src))
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(5 * time.Second))
		got := make([]byte, 4)
		conn.Write([]byte("ping"))
		if _, err := io.ReadFull(conn, got); err != nil || string(got) != "ping" {
			t.Errorf("echo = %q, %v", got, err)
		}
		forwards, err := s.ListForwards(agentUUID)
		if err != nil || len(forwards) != 1 {
			t.Fatalf("forwards = %v, %v, want one", forwards, err)
		}
		for id := range forwards {
			s.CloseForward(agentUUID, id)
		}
	})

	t.Run("pipes", func(t *testing.T) {
		out := s.plumber.NewReader("out")
		defer out.Close()
		// want waits until each pipe has these readers and writers
		want := func(when string, counts map[string][2]int) {
			t.Helper()

			polltest.Until(t, fmt.Sprintf("the readers and writers are %v %s", counts, when), func() bool {
				got := map[string][2]int{}
				for _, p := range s.plumber.Pipes() {
					got[p.Name()] = [2]int{p.NumReaders(), p.NumWriters()}
				}
				return maps.Equal(got, counts)
			})
		}

		// cat goes on when head ends
		s.do(t, &ron.Command{Command: []string{"cat"}, Stdin: "in2", Stdout: "out2", Background: true})
		id := s.NewCommand(&ron.Command{Command: []string{"head", "-n", "1"}, Stdin: "in", Stdout: "out"})
		want("while both commands run", map[string][2]int{"in": {1, 0}, "out": {1, 1}, "in2": {1, 0}, "out2": {0, 1}})
		s.plumber.Write("in", "line\n")
		select {
		case got := <-out.C:
			if got != "line\n" {
				t.Errorf("pipe = %q", got)
			}
		case <-time.After(5 * time.Second):
			t.Error("no output in the pipe")
		}
		polltest.Until(t, "the command has a response", func() bool { return len(s.GetCommand(id).CheckedIn) == 1 })
		if resps, err := s.GetClientResponses(&id); err != nil || len(resps) != 1 || resps[0].Stdout != "" {
			t.Errorf("responses = %+v, %v, want one with no stdout", resps, err)
		}
		want("after head ends", map[string][2]int{"in": {0, 0}, "out": {1, 0}, "in2": {1, 0}, "out2": {0, 1}})
		s.do(t, &ron.Command{KillAll: "cat"})
		want("after cat ends", map[string][2]int{"in": {0, 0}, "out": {1, 0}, "in2": {0, 0}, "out2": {0, 0}})
	})

	t.Run("mount", func(t *testing.T) {
		setVar(t, &ufsRoot, func() string { return t.TempDir() })
		for range 2 {
			port, err := s.ListenUFS(agentUUID)
			if err != nil {
				t.Fatal(err)
			}
			conn, err := net.Dial("tcp", "127.0.0.1:"+strconv.Itoa(port))
			if err != nil {
				t.Fatal(err)
			}
			conn.SetDeadline(time.Now().Add(5 * time.Second))
			conn.Write(packet(versionRequest))
			got := make([]byte, len(packet(versionRequest)))
			if _, err := io.ReadFull(conn, got); err != nil || protocol.MType(got[4]) != protocol.Rversion {
				t.Errorf("answer to Tversion = %q, %v", got, err)
			}
			if err := s.DisconnectUFS(agentUUID); err != nil {
				t.Error(err)
			}
			conn.Close()
		}
	})

	t.Run("clients", func(t *testing.T) {
		addTag("k", "v")
		polltest.Until(t, "the server has the tag", func() bool { return s.vm.tag("k") == "v" })
		s.NewCommand(&ron.Command{Command: []string{"sleep", "60"}, Background: true})
		var procs []*ron.Process
		polltest.Until(t, "the process is listed", func() bool {
			procs, _ = s.GetProcesses(agentUUID)
			return len(procs) == 1
		})
		if diff := cmp.Diff([]string{"sleep", "60"}, procs[0].Command); diff != "" {
			t.Errorf("process (-want +got):\n%s", diff)
		}
		s.do(t, &ron.Command{PID: procs[0].PID})
		waitForNoProcesses(t)
	})
}

// The server sends a new binary, and the agent installs it. An update that the
// server cannot read stops.
func TestAgentUpdate(t *testing.T) {
	s := newCCServer(t)
	data := bytes.Repeat([]byte("new"), ron.PART_SIZE) // three chunks
	if err := os.WriteFile(filepath.Join(s.dir, "miniccc"), data, 0644); err != nil {
		t.Fatal(err)
	}
	s.SetAutoUpdate(true)

	u, path, calls := newTestUpdater(t, 0700)
	restarted := make(chan struct{})
	restart := u.restart
	u.restart = func(path, update string) error {
		defer close(restarted)
		return restart(path, update)
	}
	setVar(t, &clientUpdater, u)
	startAgent(t, agentUUID, func() (net.Conn, error) { return net.Dial("unix", s.sock) })

	select {
	case <-restarted:
	case <-time.After(5 * time.Second):
		t.Fatal("no update")
	}
	if got := (*calls)[0]; got.path != path || got.perm != 0700 || !bytes.Equal(got.data, data) {
		t.Errorf("restart of %v with %v bytes and %v, want %v with the new binary and %v", got.path, len(got.data), got.perm, path, os.FileMode(0700))
	}
}

// freePort returns a TCP port that nothing uses now.
func freePort(t *testing.T) int {
	t.Helper()

	l, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}
