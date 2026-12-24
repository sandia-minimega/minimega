// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"encoding/gob"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	ufs "github.com/Harvey-OS/ninep/filesystem"
	"github.com/Harvey-OS/ninep/protocol"

	"github.com/sandia-minimega/minimega/v2/internal/minitunnel"
	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/internal/ron"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// ccTGuest plays miniccc. Set the fields before ccTDial.
type ccTGuest struct {
	client ron.Client
	tunnel bool                               // serve minitunnel, as miniccc does
	root   string                             // folder that UFS serves; without it, UFS never answers
	answer func(c *ron.Command) *ron.Response // nil: no response

	conn  net.Conn
	encMu sync.Mutex
	enc   *gob.Encoder

	mu       sync.Mutex // protects the fields below
	commands []*ron.Command
	ufsModes []int
}

func (g *ccTGuest) send(m *ron.Message) error {
	g.encMu.Lock()
	defer g.encMu.Unlock()

	return g.enc.Encode(m)
}

// report sends a heartbeat with procs and resps.
func (g *ccTGuest) report(procs map[int]*ron.Process, resps ...*ron.Response) error {
	c := g.client
	c.Processes, c.Responses = procs, resps

	return g.send(&ron.Message{Type: ron.MESSAGE_CLIENT, UUID: c.UUID, Client: &c})
}

// waitUFS waits for the UFS sessions that the server opened and closed.
func (g *ccTGuest) waitUFS(t *testing.T, want ...int) {
	t.Helper()

	polltest.Until(t, fmt.Sprintf("the guest has the UFS modes %v", want), func() bool {
		g.mu.Lock()
		defer g.mu.Unlock()

		return slices.Equal(g.ufsModes, want)
	})
}

// pipe runs serve on one end of a pipe, and sends its output to the server as
// messages of type typ. It returns the end for the messages of the server.
func (g *ccTGuest) pipe(typ ron.Type, serve func(net.Conn)) net.Conn {
	remote, local := net.Pipe()
	go serve(local)
	go func() {
		ron.Trunk(remote, g.client.UUID, func(m *ron.Message) error {
			m.Type = typ
			if typ == ron.MESSAGE_UFS {
				m.UfsMode = ron.UFS_DATA
			}
			return g.send(m)
		})
		remote.Close()
	}()

	return remote
}

func (g *ccTGuest) serve(dec *gob.Decoder) {
	var files, tunnel net.Conn
	stop := func(c net.Conn) {
		if c != nil {
			c.Close()
		}
	}
	defer func() { stop(files); stop(tunnel) }()

	if g.tunnel {
		tunnel = g.pipe(ron.MESSAGE_TUNNEL, func(c net.Conn) { minitunnel.ListenAndServe(c) })
	}

	for {
		var m ron.Message
		if err := dec.Decode(&m); err != nil {
			return
		}

		switch m.Type {
		case ron.MESSAGE_COMMAND:
			for _, id := range slices.Sorted(maps.Keys(m.Commands)) {
				c := m.Commands[id]
				g.mu.Lock()
				g.commands = append(g.commands, c)
				g.mu.Unlock()

				if g.answer != nil {
					r := g.answer(c)
					r.ID = c.ID
					g.report(nil, r)
				}
			}
		case ron.MESSAGE_TUNNEL:
			if tunnel != nil {
				tunnel.Write(m.Tunnel)
			}
		case ron.MESSAGE_UFS:
			if m.UfsMode == ron.UFS_DATA {
				if files != nil {
					files.Write(m.Tunnel)
				}
				continue
			}

			stop(files)
			files = nil
			if m.UfsMode == ron.UFS_OPEN && g.root != "" {
				files = g.pipe(ron.MESSAGE_UFS, ccTFileServer(g.root))
			}

			// the server can send UFS_CLOSE two times for one session
			g.mu.Lock()
			if n := len(g.ufsModes); n == 0 || g.ufsModes[n-1] != m.UfsMode {
				g.ufsModes = append(g.ufsModes, m.UfsMode)
			}
			g.mu.Unlock()
		}
	}
}

// ccTFileServer returns a function that serves root over 9p, as miniccc does.
func ccTFileServer(root string) func(net.Conn) {
	return func(c net.Conn) {
		fs, err := ufs.NewServer(ufs.Root(root))
		if err != nil {
			panic(err)
		}
		s, err := protocol.NewServer(fs)
		if err != nil {
			panic(err)
		}
		s.Accept(c)
	}
}

// ccTDial connects g to the cc server at path.
func ccTDial(t *testing.T, path string, g *ccTGuest) *ccTGuest {
	t.Helper()

	conn, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })

	if _, err := io.WriteString(conn, "RON"); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(conn, make([]byte, len("RON"))); err != nil {
		t.Fatal(err)
	}

	g.conn, g.enc = conn, gob.NewEncoder(conn)
	dec := gob.NewDecoder(conn)
	hello := g.client
	if err := g.send(&ron.Message{Type: ron.MESSAGE_CLIENT, UUID: hello.UUID, Version: "v1", Client: &hello}); err != nil {
		t.Fatal(err)
	}
	if err := dec.Decode(&ron.Message{}); err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		g.serve(dec)
	}()
	t.Cleanup(func() {
		conn.Close()
		<-done
	})

	return g
}

// ccTVM adds a fake VM to ns and connects g as its miniccc.
func ccTVM(t *testing.T, ns *Namespace, id int, name string, g *ccTGuest) *ContainerVM {
	t.Helper()

	vm := nsTVM(id, ns.Name, name)
	ns.VMs.mu.Lock()
	ns.VMs.m[id] = vm
	ns.VMs.mu.Unlock()
	if g == nil {
		return vm
	}

	path := filepath.Join(t.TempDir(), "cc")
	ns.ccServer.RegisterVM(vm)
	if err := ns.ccServer.ListenUnix(path, vm.UUID); err != nil {
		t.Fatal(err)
	}
	// Destroy waits 5 s for a client that is still there
	t.Cleanup(func() {
		ns.ccServer.CloseUnix(path)
		polltest.Until(t, "the client is gone", func() bool { return !ns.ccServer.HasClient(vm.UUID) })
	})

	g.client.UUID = vm.UUID
	ccTDial(t, path, g)
	polltest.Until(t, "the client is there", func() bool { return ns.ccServer.HasClient(vm.UUID) })
	if g.tunnel {
		polltest.Until(t, "the tunnel is there", func() bool {
			_, err := ns.ccServer.ListForwards(vm.UUID)
			return err == nil
		})
	}

	return vm
}

// ccTTable returns the rows that cmd gives.
func ccTTable(t *testing.T, ns *Namespace, cmd string) [][]string {
	t.Helper()

	var rows [][]string
	for _, r := range runCmdOK(t, ns, cmd) {
		rows = append(rows, r.Tabular...)
	}

	return rows
}

// Bug: "clear cc responses", "clear cc", and "cc delete response all" reported
// success when the responses stayed.
func TestCCClearResponsesError(t *testing.T) {
	ns := nsTNew(t, "ccfail")
	cliTWrite(t, *f_iomBase, ns.Name, "x") // a file at the place of the folder

	for _, cmd := range []string{"clear cc responses", "clear cc", "cc delete response all"} {
		runCmdOK(t, ns, "cc prefix p")
		if got := runCmdErr(t, ns, cmd); !strings.HasSuffix(got, "not a directory") {
			t.Errorf("%v: error = %q, want not a directory", cmd, got)
		}
		if got := runCmdOK(t, ns, "cc prefix")[0].Response; cmd == "clear cc" && got != "" {
			t.Errorf("prefix after %v = %q, want none", cmd, got)
		}
	}
}

// A response that arrives during the clear is not an error.
func TestCCClearResponsesDuringWrite(t *testing.T) {
	ns := nsTNew(t, "ccwrite")
	folder := filepath.Join(*f_iomBase, ns.Name, ron.RESPONSE_PATH, "1")
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
				os.MkdirAll(filepath.Join(folder, strconv.Itoa(i%7)), 0o755)
			}
		}
	}()
	for range 50 {
		for _, cmd := range []string{"clear cc responses", "cc delete response all"} {
			if err := runCmd(t, ns, cmd)[0].Error; err != "" {
				t.Errorf("%v: %v", cmd, err)
			}
		}
	}
	close(stop)
	<-done
}

// Bug: these commands reported success, and the client did nothing.
func TestCCProcessKillInvalid(t *testing.T) {
	ns := nsTNew(t, "cckill")
	for cmd, want := range map[string]string{
		"cc process kill 0":     "invalid PID: `0`",
		"cc process kill -5":    "invalid PID: `-5`",
		`cc process killall ""`: "empty process name",
	} {
		if got := runCmdErr(t, ns, cmd); got != want {
			t.Errorf("%v: error = %q, want %q", cmd, got, want)
		}
	}
	runCmdOK(t, ns, "cc process kill -1")
	if got := ns.ccServer.GetCommands(); len(got) != 1 || got[1].PID != -1 {
		t.Errorf("commands = %v, want only the kill of all processes", got)
	}
}

// Bug: a cc command read the filter and the prefix without a lock.
func TestCCFilterAndPrefixRace(t *testing.T) {
	ns := nsTNew(t, "ccrace")
	nsTRace(
		func(int) { runCmd(t, ns, "cc filter os=linux") },
		func(int) { runCmd(t, ns, "cc filter") },
		func(int) { runCmd(t, ns, "cc prefix p") },
		func(int) { runCmd(t, ns, "cc prefix") },
		func(int) { runCmd(t, ns, "cc exec true") },
		func(int) { runCmd(t, ns, "clear cc filter") },
		func(int) { runCmd(t, ns, "clear cc prefix") },
	)
}

// Bug: at the log level debug, NewCommand read the command after the server had it.
func TestCCNewCommandLogRace(t *testing.T) {
	ns := nsTNew(t, "cclog")
	ccTVM(t, ns, 1, "vm", &ccTGuest{})
	log.AddLogger(t.Name(), io.Discard, log.DEBUG, false)
	defer log.DelLogger(t.Name())
	for range 200 {
		runCmdOK(t, ns, "cc exec true")
	}
}
