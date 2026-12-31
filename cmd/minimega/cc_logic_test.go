// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"encoding/gob"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	ufs "github.com/Harvey-OS/ninep/filesystem"
	"github.com/Harvey-OS/ninep/protocol"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"

	"github.com/sandia-minimega/minimega/v2/internal/iomeshage"
	"github.com/sandia-minimega/minimega/v2/internal/meshage"
	"github.com/sandia-minimega/minimega/v2/internal/minitunnel"
	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/internal/ron"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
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

// got returns the commands that arrived.
func (g *ccTGuest) got() []*ron.Command {
	g.mu.Lock()
	defer g.mu.Unlock()

	return slices.Clone(g.commands)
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

// ccTIOM gives iom the files folder of the test and a mesh with one node.
func ccTIOM(t *testing.T) {
	t.Helper()

	i, err := iomeshage.New(*f_iomBase, &meshage.Node{}, "", false)
	if err != nil {
		t.Fatal(err)
	}

	old := iom
	iom = i
	t.Cleanup(func() { iom = old })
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

// Each cc command that posts a command gives its ID and sends the right
// command to the client.
func TestCCPostCommands(t *testing.T) {
	ns := nsTNew(t, "ccpost")
	ccTIOM(t)
	cliTWrite(t, *f_iomBase, "f1", "data")
	g := &ccTGuest{}
	ccTVM(t, ns, 1, "vm", g)

	info := log.INFO
	runCmdOK(t, ns, "cc prefix pre")
	for i, tc := range []struct {
		cmd  string
		want ron.Command
	}{
		{"cc exec echo hi", ron.Command{Command: []string{"echo", "hi"}}},
		{"cc exec-once stdout=o echo", ron.Command{Command: []string{"echo"}, Stdout: "o", Once: true}},
		{"cc background sleep 9", ron.Command{Command: []string{"sleep", "9"}, Background: true}},
		{"cc background-once sleep 9", ron.Command{Command: []string{"sleep", "9"}, Background: true, Once: true}},
		{"cc send f1", ron.Command{FilesSend: []string{"f1"}}},
		{"cc recv /a /b", ron.Command{FilesRecv: []string{"/a", "/b"}}},
		{"cc process kill 7", ron.Command{PID: 7}},
		{"cc process kill all", ron.Command{PID: -1}},
		{"cc process killall sle", ron.Command{KillAll: "sle"}},
		{"cc log level info", ron.Command{Level: &info}},
		{"cc test-conn tcp 10.0.0.1 80 wait 5s", ron.Command{ConnTest: &ron.ConnTest{Endpoint: "tcp://10.0.0.1:80", Wait: 5 * time.Second}}},
		{"cc test-conn udp host 53 wait 1m aGk=", ron.Command{ConnTest: &ron.ConnTest{Endpoint: "udp://host:53", Wait: time.Minute, Packet: []byte("hi")}}},
	} {
		if got := runCmdOK(t, ns, tc.cmd)[0].Data; got != i+1 {
			t.Errorf("%v: Data = %v, want the ID %d", tc.cmd, got, i+1)
		}
		polltest.Until(t, "the client has "+tc.cmd, func() bool { return len(g.got()) == i+1 })

		tc.want.ID, tc.want.Prefix = i+1, "pre"
		if diff := cmp.Diff(&tc.want, g.got()[i], cmpopts.IgnoreUnexported(ron.Command{}), cmpopts.IgnoreFields(ron.Command{}, "Serial")); diff != "" {
			t.Errorf("%v (-want +got):\n%s", tc.cmd, diff)
		}
	}

	rows := ccTTable(t, ns, "cc commands")
	for id, want := range map[int][]string{
		3:  {"[sleep 9]", "true", "false", "[]", "[]", "", ""},
		5:  {"[]", "false", "false", "[f1]", "[]", "", ""},
		6:  {"[]", "false", "false", "[]", "[/a /b]", "", ""},
		10: {"[]", "false", "false", "[]", "[]", "", "info"},
		11: {"[]", "false", "false", "[]", "[]", "tcp://10.0.0.1:80 (5s wait)", ""},
	} {
		r := rows[id-1]
		if diff := cmp.Diff(want, slices.Concat(r[2:3], r[5:11])); diff != "" {
			t.Errorf("row %d of cc commands (-want +got):\n%s", id, diff)
		}
	}
}

// Bug: "cc test-conn" of an IPv6 address had an endpoint that the client cannot
// use.
func TestCCTestConnIPv6(t *testing.T) {
	ns := nsTNew(t, "ccconn6")
	for i, tc := range []struct{ host, want string }{
		{"::1", "tcp://[::1]:80"},
		{"[::1]", "tcp://[::1]:80"},
		{"10.0.0.1", "tcp://10.0.0.1:80"},
	} {
		runCmdOK(t, ns, "cc test-conn tcp "+tc.host+" 80 wait 1s")
		got := ns.ccServer.GetCommand(i + 1).ConnTest.Endpoint
		if got != tc.want {
			t.Errorf("endpoint of %v = %q, want %q", tc.host, got, tc.want)
		}
		if u, err := url.Parse(got); err != nil || u.Host != strings.TrimPrefix(tc.want, "tcp://") {
			t.Errorf("host of %v = %v, %v", got, u, err)
		}
	}
}

// Bug: in a namespace with no hosts, a cc command that posts a command, and "cc
// rtunnel", succeeded and did nothing.
func TestCCPostNoHosts(t *testing.T) {
	ns := nsTNew(t, "ccnohosts")
	ns.setHosts(map[string]bool{})

	for _, cmd := range []string{
		"cc send f", "cc recv f", "cc exec a", "cc exec-once a", "cc background a", "cc background-once a", "cc process kill 1",
		"cc process killall a", "cc log level info", "cc test-conn tcp h 1 wait 1s", "cc rtunnel 1 h 2",
	} {
		if diff := cmp.Diff([]string{"|namespace has no hosts"}, cliTFlat(runCmd(t, ns, cmd))); diff != "" {
			t.Errorf("%v (-want +got):\n%s", cmd, diff)
		}
	}
	for _, cmd := range []string{"cc", "cc commands", "cc clients", "cc process list all", "cc filter a=b", "cc responses all"} {
		if got := cliTFlat(runCmd(t, ns, cmd)); got != nil {
			t.Errorf("%v = %q, want no responses", cmd, got)
		}
	}

	// a host that gets the command from another host posts it
	c := minicli.MustCompile("cc exec a")
	c.SetNamespace(ns.Name)
	c.SetSource(ns.Name)
	if err := consume(runCommands(c)); err != nil || len(ns.ccServer.GetCommands()) != 1 {
		t.Errorf("cc exec from another host: %v, commands %v", err, ns.ccServer.GetCommands())
	}
}

func TestCCCommandErrors(t *testing.T) {
	ns := nsTNew(t, "ccerr")
	vm := ccTVM(t, ns, 1, "vm", nil)

	for cmd, want := range map[string]string{
		"cc exec stdout=x":                "missing command",
		"cc exec-once stdout=x":           "missing command",
		"cc background stdout=x":          "missing command",
		"cc background-once stdout=x":     "missing command",
		"cc process kill x":               "invalid PID: `x`",
		"cc process list nosuch":          "vm not found: nosuch",
		"cc process list vm":              "no client with uuid: " + vm.UUID,
		"cc test-conn tcp h x wait 5s":    `invalid port x: strconv.Atoi: parsing "x": invalid syntax`,
		"cc test-conn tcp h 80 wait x":    `invalid wait duration x: time: invalid duration "x"`,
		"cc test-conn udp h 80 wait 5s !": "unable to decode base64 packet string: illegal base64 data at input byte 0",
		"cc responses nosuch":             "no such prefix: `nosuch`",
		"cc responses 9":                  "no responses for 9",
		"cc exitcode x vm":                "invalid command ID provided",
		"cc exitcode 1 vm":                "unable to get exit code: no client " + vm.UUID,
		"cc exitcode 1 nosuch":            "vm not found: nosuch",
		"cc delete command 9":             "command 9 not found",
		"cc delete command nosuch":        "no such prefix: `nosuch`",
		"cc delete response nosuch":       "no such prefix: `nosuch`",
		"cc filter name":                  "malformed id=value pair: name",
		"cc filter vlan=DMZ tag=vlan":     "filter has tag=vlan and also a value for vlan",
		"cc filter tag=vlan vlan=DMZ":     "filter has tag=vlan and also a value for vlan",
		"cc listen x":                     `strconv.Atoi: parsing "x": invalid syntax`,
		"cc tunnel nosuch 1 h 2":          "vm not found: nosuch",
		"cc tunnel vm x h 2":              `non-integer src: x : strconv.Atoi: parsing "x": invalid syntax`,
		"cc tunnel vm 1 h x":              `non-integer dst: x : strconv.Atoi: parsing "x": invalid syntax`,
		"cc tunnel vm 1 h 2":              "no such client: " + vm.UUID,
		"cc tunnel close nosuch 1":        "vm not found: nosuch",
		"cc tunnel close vm x":            "invalid format for tunnel ID",
		"cc tunnel close vm 1":            "no such client: " + vm.UUID,
		"cc tunnel list nosuch":           "vm not found: nosuch",
		"cc tunnel list vm":               "no such client: " + vm.UUID,
		"cc rtunnel x h 2":                `non-integer src: x : strconv.Atoi: parsing "x": invalid syntax`,
		"cc rtunnel 1 h x":                `non-integer dst: x : strconv.Atoi: parsing "x": invalid syntax`,
		"cc rtunnel 1 h 2":                "no clients connected",

		// Bug: these were posted, and the result was always fail
		"cc test-conn udp h 80 wait 5s":    "a udp test needs a base64 udp packet",
		`cc test-conn udp h 80 wait 5s ""`: "a udp test needs a base64 udp packet",
	} {
		if got := runCmdErr(t, ns, cmd); got != want {
			t.Errorf("%v: error = %q, want %q", cmd, got, want)
		}
	}
	if n := len(ns.ccServer.GetCommands()); n != 0 {
		t.Errorf("%d commands after the errors, want 0", n)
	}
}

// A command goes through a client: the filter, the responses, and the exit code.
func TestCCResponseFlow(t *testing.T) {
	ns := nsTNew(t, "ccflow")
	answer := func(c *ron.Command) *ron.Response {
		return &ron.Response{Stdout: "out " + strings.Join(c.Command, " "), Stderr: "err", ExitCode: 3, RecordExitCode: true}
	}
	one, two := &ccTGuest{answer: answer}, &ccTGuest{answer: answer}
	vm1 := ccTVM(t, ns, 1, "vm1", one)
	vm2 := ccTVM(t, ns, 2, "vm2", two)

	if got := ccTTable(t, ns, "cc"); !slices.Equal(got[0], []string{"2"}) {
		t.Errorf("cc = %v, want 2 clients", got)
	}

	runCmdOK(t, ns, "cc filter name=vm1")
	runCmdOK(t, ns, "cc prefix a")
	runCmdOK(t, ns, "cc exec a")
	runCmdOK(t, ns, "cc exec a")
	runCmdOK(t, ns, "clear cc filter")
	runCmdOK(t, ns, "cc prefix b")
	runCmdOK(t, ns, "cc exec b")
	if got := runCmdOK(t, ns, "cc prefix")[0].Response; got != "b" {
		t.Errorf("cc prefix = %q, want b", got)
	}

	row := func(id, prefix, n, filter string) []string {
		return []string{id, prefix, "[" + prefix + "]", n, n, "false", "false", "[]", "[]", "", "", filter}
	}
	want := [][]string{row("1", "a", "1", "name=vm1"), row("2", "a", "1", "name=vm1"), row("3", "b", "2", "")}
	polltest.Until(t, "cc commands has the responses", func() bool { return cmp.Equal(want, ccTTable(t, ns, "cc commands")) })
	if got := two.got(); len(got) != 1 || got[0].ID != 3 {
		t.Errorf("vm2 got the commands %v, want only 3", got)
	}
	var ids []int
	for _, c := range runCmdOK(t, ns, "cc commands")[0].Data.([]ron.Command) {
		ids = append(ids, c.ID)
	}
	if !slices.Equal(ids, []int{1, 2, 3}) {
		t.Errorf("Data of cc commands has the IDs %v, want 1 to 3", ids)
	}

	uuids := map[int][]string{1: {vm1.UUID}, 2: {vm1.UUID}, 3: {vm1.UUID, vm2.UUID}}
	slices.Sort(uuids[3])
	text := func(id int, out string) (s string) {
		for _, uuid := range uuids[id] {
			s += fmt.Sprintf("%d/%s/stderr:\nerr\n%d/%s/stdout:\nout %s\n", id, uuid, id, uuid, out)
		}
		return s
	}
	data := func(id int, out string) (rs []ron.ClientResponse) {
		for _, uuid := range uuids[id] {
			rs = append(rs, ron.ClientResponse{ID: id, UUID: uuid, Stdout: "out " + out, Stderr: "err"})
		}
		return rs
	}
	for _, tc := range []struct {
		cmd, text string
		data      []ron.ClientResponse
	}{
		{"cc responses 1", text(1, "a"), data(1, "a")},
		{"cc responses 1 raw", "err\nout a\n", data(1, "a")},
		{"cc responses a", text(1, "a") + "\n" + text(2, "a") + "\n", slices.Concat(data(1, "a"), data(2, "a"))},
		{"cc responses b", text(3, "b") + "\n", data(3, "b")},
		{"cc responses all", text(1, "a") + text(2, "a") + text(3, "b"), slices.Concat(data(1, "a"), data(2, "a"), data(3, "b"))},
	} {
		r := runCmdOK(t, ns, tc.cmd)[0]
		if diff := cmp.Diff(tc.text, r.Response); diff != "" {
			t.Errorf("%v (-want +got):\n%s", tc.cmd, diff)
		}
		if diff := cmp.Diff(tc.data, r.Data); diff != "" {
			t.Errorf("Data of %v (-want +got):\n%s", tc.cmd, diff)
		}
	}

	for _, vm := range []string{"vm1", vm1.UUID} {
		if got := runCmdOK(t, ns, "cc exitcode 1 "+vm)[0].Response; got != "3" {
			t.Errorf("cc exitcode 1 %v = %q, want 3", vm, got)
		}
	}

	// deletes: one, a prefix, and all
	folders := func() []string {
		entries, _ := os.ReadDir(filepath.Join(*f_iomBase, ns.Name, ron.RESPONSE_PATH))
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		return names
	}
	for _, tc := range []struct {
		cmd      string
		commands []int
		folders  []string
	}{
		{"cc delete response 1", []int{1, 2, 3}, []string{"2", "3"}},
		{"cc delete response b", []int{1, 2, 3}, []string{"2"}},
		{"cc delete command 1", []int{2, 3}, []string{"2"}},
		{"cc delete command a", []int{3}, []string{"2"}},
		{"cc delete response all", []int{3}, nil},
		{"cc delete command all", nil, nil},
	} {
		runCmdOK(t, ns, tc.cmd)
		if got := slices.Sorted(maps.Keys(ns.ccServer.GetCommands())); !slices.Equal(got, tc.commands) {
			t.Errorf("commands after %v = %v, want %v", tc.cmd, got, tc.commands)
		}
		if got := folders(); !slices.Equal(got, tc.folders) {
			t.Errorf("responses after %v = %v, want %v", tc.cmd, got, tc.folders)
		}
	}
}

// Each namespace has its own clients, command IDs, and responses, and "clear
// cc" clears only its own.
func TestCCNamespaces(t *testing.T) {
	nsTRegistry(t)
	type state struct {
		Clients, Commands [][]string
		Responses         []ron.ClientResponse
	}
	get := func(ns *Namespace) state {
		t.Helper()
		s := state{
			Clients:  slices.Concat(ccTTable(t, ns, "cc"), ccTTable(t, ns, ".columns uuid,hostname cc clients")),
			Commands: ccTTable(t, ns, ".columns id,command,responses,issued cc commands"),
		}
		s.Responses, _ = runCmdOK(t, ns, "cc responses all")[0].Data.([]ron.ClientResponse)
		return s
	}

	var spaces []*Namespace
	var want []state
	for i, cmds := range [][]string{{"a1", "a2"}, {"b1"}} {
		ns := GetOrCreateNamespace(fmt.Sprint("ccspace", i))
		g := &ccTGuest{answer: func(c *ron.Command) *ron.Response { return &ron.Response{Stdout: ns.Name + c.Command[0]} }}
		g.client.Hostname = "guest" + strconv.Itoa(i)
		uuid := ccTVM(t, ns, 1, "vm", g).UUID

		w := state{Clients: [][]string{{"1"}, {uuid, g.client.Hostname}}}
		for j, cmd := range cmds {
			runCmdOK(t, ns, "cc exec "+cmd)
			w.Commands = append(w.Commands, []string{strconv.Itoa(j + 1), "[" + cmd + "]", "1", "1"})
			w.Responses = append(w.Responses, ron.ClientResponse{ID: j + 1, UUID: uuid, Stdout: ns.Name + cmd})
		}
		spaces, want = append(spaces, ns), append(want, w)
	}

	for i, ns := range spaces {
		polltest.Until(t, ns.Name+" has its responses", func() bool { return cmp.Equal(want[i].Commands, get(ns).Commands) })
		if diff := cmp.Diff(want[i], get(ns)); diff != "" {
			t.Errorf("%v (-want +got):\n%s", ns.Name, diff)
		}
	}

	runCmdOK(t, spaces[0], "clear cc")
	want[0].Commands, want[0].Responses = nil, nil
	for i, ns := range spaces {
		if diff := cmp.Diff(want[i], get(ns), cmpopts.EquateEmpty()); diff != "" {
			t.Errorf("%v after the clear of %v (-want +got):\n%s", ns.Name, spaces[0].Name, diff)
		}
	}
}

// Bug: "cc responses <prefix>" failed when one command had no response yet, and
// the responses had no fixed order.
func TestCCResponsesPrefix(t *testing.T) {
	ns := nsTNew(t, "ccprefix")
	runCmdOK(t, ns, "cc prefix none")
	runCmdOK(t, ns, "cc exec true")
	runCmdOK(t, ns, "cc exec true")
	runCmdOK(t, ns, "cc prefix p")
	for range 10 {
		runCmdOK(t, ns, "cc exec true")
	}

	var text string
	var data []ron.ClientResponse
	for _, id := range []int{3, 5, 10, 11} {
		dir := filepath.Join(*f_iomBase, ns.Name, ron.RESPONSE_PATH, strconv.Itoa(id), "u")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		cliTWrite(t, dir, "stdout", "x")
		text += fmt.Sprintf("%d/u/stdout:\nx\n\n", id)
		data = append(data, ron.ClientResponse{ID: id, UUID: "u", Stdout: "x"})
	}

	r := runCmdOK(t, ns, "cc responses p")[0]
	if diff := cmp.Diff(text, r.Response); diff != "" {
		t.Errorf("cc responses p (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff(data, r.Data); diff != "" {
		t.Errorf("Data of cc responses p (-want +got):\n%s", diff)
	}

	if got, want := runCmdErr(t, ns, "cc responses none"), "no responses for 1"; got != want {
		t.Errorf("prefix with no response: error = %q, want %q", got, want)
	}
}

// A response folder that cannot be read is an error, not an empty response.
func TestCCResponsesUnreadable(t *testing.T) {
	ns := nsTNew(t, "ccunread")
	runCmdOK(t, ns, "cc prefix p")
	runCmdOK(t, ns, "cc exec true")

	folder := filepath.Join(*f_iomBase, ns.Name)
	file := func(path string) {
		t.Helper()
		if err := os.RemoveAll(folder); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		cliTWrite(t, filepath.Dir(path), filepath.Base(path), "x")
	}
	for _, tc := range []struct{ file, cmd string }{
		{folder, "cc responses all"},
		{filepath.Join(folder, ron.RESPONSE_PATH), "cc responses all"},
		{filepath.Join(folder, ron.RESPONSE_PATH, "1"), "cc responses 1"},
		{filepath.Join(folder, ron.RESPONSE_PATH), "cc responses p"},
		{filepath.Join(folder, ron.RESPONSE_PATH, "1"), "cc responses p"},
	} {
		file(tc.file)
		if got := runCmdErr(t, ns, tc.cmd); !strings.HasSuffix(got, "not a directory") {
			t.Errorf("%v with a file at %v: error = %q, want not a directory", tc.cmd, tc.file, got)
		}
	}
}

func TestCCFilterCommand(t *testing.T) {
	ns := nsTNew(t, "ccfilter")

	if got := ccTTable(t, ns, "cc filter"); got != nil {
		t.Errorf("cc filter without a filter = %v, want no rows", got)
	}
	for _, tc := range []struct {
		args string
		want []string
	}{
		{"uuid=AB hostname=H arch=amd64 os=Linux ip=10.0.0.0/8 mac=00:11", []string{"ab", "H", "amd64", "Linux", "10.0.0.0/8", "00:11", "{}"}},
		{"UUID=x OS=y", []string{"x", "", "", "y", "", "", "{}"}},
		{"tag=k:v name=vm a=b=c", []string{"", "", "", "", "", "", `{"a":"b=c","k":"v","name":"vm"}`}},
		{"tag=k=v:w", []string{"", "", "", "", "", "", `{"k":"v:w"}`}},
		// Bug: the key a:b became a, with the value b
		{"a:b=c tag=d:e=f", []string{"", "", "", "", "", "", `{"a:b":"c","d:e":"f"}`}},
		{"tag=k tag=l= tag=m: n=", []string{"", "", "", "", "", "", `{"k":"","l":"","m":"","n":""}`}},
	} {
		runCmdOK(t, ns, "cc filter "+tc.args)
		if diff := cmp.Diff([][]string{tc.want}, ccTTable(t, ns, "cc filter")); diff != "" {
			t.Errorf("cc filter %v (-want +got):\n%s", tc.args, diff)
		}
	}

	// a bad pair keeps the filter
	runCmdErr(t, ns, "cc filter os=x bad")
	if got := ccTTable(t, ns, "cc filter"); got == nil || got[0][3] != "" {
		t.Errorf("filter after a bad pair = %v, want the old one", got)
	}
}

// Bug: "cc filter tag=<key>" matched the clients that do not have the tag.
func TestCCFilterTagKey(t *testing.T) {
	ns := nsTNew(t, "ccfiltertag")
	guests := map[string]*ccTGuest{"a": {}, "b": {}, "none": {}}
	for i, name := range slices.Sorted(maps.Keys(guests)) {
		ccTVM(t, ns, i+1, name, guests[name])
	}
	runCmdOK(t, ns, "vm tag a k v")
	runCmdOK(t, ns, "vm tag b k w")
	runCmdOK(t, ns, "vm tag b state x")

	reached := func(id int) (got []string) {
		for _, name := range slices.Sorted(maps.Keys(guests)) {
			if slices.ContainsFunc(guests[name].got(), func(c *ron.Command) bool { return c.ID == id }) {
				got = append(got, name)
			}
		}
		return got
	}
	tests := []struct {
		args, filter string // filter is the column of cc commands
		want         []string
	}{
		{"tag=k", "tag=k", []string{"a", "b"}},
		{"tag=k name=b", "", []string{"b"}},
		// a field of vm info is not a tag
		{"tag=name", "tag=name", nil},
		{"tag=state", "tag=state", []string{"b"}},
		{"state=PAUSED", "state=PAUSED", []string{"a", "b", "none"}},
		{"tag=k=v", "k=v", []string{"a"}},
		{"tag=k=v tag=k:w", "k=w", []string{"b"}},
		{"tag=k tag=k", "tag=k", []string{"a", "b"}},
		// an empty value is not a key with no value
		{"tag=k=", "k=", []string{"none"}},
		{"k=", "k=", []string{"none"}},
	}
	for i, tc := range tests {
		runCmdOK(t, ns, "cc filter "+tc.args)
		runCmdOK(t, ns, "cc exec true")
		row := ccTTable(t, ns, "cc commands")[i]
		if got := row[len(row)-1]; tc.filter != "" && got != tc.filter {
			t.Errorf("cc filter %v: filter of the command = %q, want %q", tc.args, got, tc.filter)
		}
		polltest.Until(t, fmt.Sprintf("cc filter %v reaches only %v", tc.args, tc.want), func() bool {
			issued := ccTTable(t, ns, "cc commands")[i][4]
			return slices.Equal(reached(i+1), tc.want) && issued == strconv.Itoa(len(tc.want))
		})
	}

	// each guest has a later command now, so no command can come late
	runCmdOK(t, ns, "clear cc filter")
	runCmdOK(t, ns, "cc exec true")
	polltest.Until(t, "each guest has the last command", func() bool { return len(reached(len(tests)+1)) == len(guests) })
	for i, tc := range tests {
		if got := reached(i + 1); !slices.Equal(got, tc.want) {
			t.Errorf("cc filter %v reached %v, want %v", tc.args, got, tc.want)
		}
	}
}

// Bug: a filter with an IP that is not valid was accepted, and matched no client.
func TestCCFilterInvalidIP(t *testing.T) {
	ns := nsTNew(t, "ccfilterip")
	for _, ip := range []string{"10.0.0.1", "10.0.0.0/8", "fd00::1", "fd00::/8", ""} {
		runCmdOK(t, ns, "cc filter ip="+ip)
		if got := ccTTable(t, ns, "cc filter")[0][4]; got != ip {
			t.Errorf("IP of the filter = %q, want %q", got, ip)
		}
	}

	runCmdOK(t, ns, "cc filter os=x")
	for _, ip := range []string{"nonsense", "10.0.0", "10.0.0.0/33", "10.0.0.1/", "fe80::1%eth0", "[fd00::1]"} {
		if got, want := runCmdErr(t, ns, "cc filter ip="+ip), "invalid IP or CIDR: `"+ip+"`"; got != want {
			t.Errorf("cc filter ip=%v: error = %q, want %q", ip, got, want)
		}
		if got := ccTTable(t, ns, "cc filter")[0]; got[3] != "x" || got[4] != "" {
			t.Errorf("filter after the error = %v, want the old one", got)
		}
	}
}

func TestCCProcessList(t *testing.T) {
	ns := nsTNew(t, "ccproc")
	g := &ccTGuest{}
	vm := ccTVM(t, ns, 1, "vm", g)
	if err := g.report(map[int]*ron.Process{
		9: {PID: 9, Command: []string{"b"}},
		5: {PID: 5, Command: []string{"a", "-x"}},
	}); err != nil {
		t.Fatal(err)
	}

	want := [][]string{{"vm", vm.UUID, "5", "a -x"}, {"vm", vm.UUID, "9", "b"}}
	for _, cmd := range []string{"cc process list all", "cc process list vm", "cc process list " + vm.UUID} {
		polltest.Until(t, cmd+" shows the processes", func() bool { return cmp.Equal(want, ccTTable(t, ns, cmd)) })
	}

	ns.VMs.mu.Lock()
	delete(ns.VMs.m, 1)
	ns.VMs.mu.Unlock()
	for _, cmd := range []string{"cc process list all", "cc tunnel list all"} {
		if got := runCmdErr(t, ns, cmd); !isVMNotFound(got) {
			t.Errorf("%v for a client with no VM: error = %q, want vm not found", cmd, got)
		}
	}
}

func TestCCTunnelCommands(t *testing.T) {
	ns := nsTNew(t, "cctunnel")
	vm := ccTVM(t, ns, 1, "vm", &ccTGuest{tunnel: true})

	dest, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer dest.Close()
	go func() {
		if c, err := dest.Accept(); err == nil {
			io.Copy(c, c)
			c.Close()
		}
	}()
	port := strconv.Itoa(dest.Addr().(*net.TCPAddr).Port)

	first, second := strconv.Itoa(freeTCPPort(t)), strconv.Itoa(freeTCPPort(t))
	for second == first {
		second = strconv.Itoa(freeTCPPort(t))
	}
	runCmdOK(t, ns, "cc tunnel vm "+first+" 127.0.0.1 "+port)
	runCmdOK(t, ns, "cc tunnel vm "+second+" localhost 81")
	want := [][]string{{"vm", "1", first, "127.0.0.1", port}, {"vm", "2", second, "localhost", "81"}}
	// Bug: with a UUID, the column vm had the UUID and not the name
	for _, cmd := range []string{"cc tunnel list vm", "cc tunnel list " + vm.UUID, "cc tunnel list all"} {
		polltest.Until(t, cmd+" shows the tunnels", func() bool { return cmp.Equal(want, ccTTable(t, ns, cmd)) })
	}

	conn, err := net.Dial("tcp", "127.0.0.1:"+first)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := io.WriteString(conn, "echo"); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4)
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != "echo" {
		t.Errorf("answer through the tunnel = %q, %v, want echo", buf, err)
	}

	runCmdOK(t, ns, "cc tunnel close vm 1")
	if diff := cmp.Diff(want[1:], ccTTable(t, ns, "cc tunnel list vm")); diff != "" {
		t.Errorf("tunnels after the close (-want +got):\n%s", diff)
	}
	if got, want := runCmdErr(t, ns, "cc tunnel close vm 9"), "forwarder with ID 9 not found"; got != want {
		t.Errorf("close of an unknown tunnel: error = %q, want %q", got, want)
	}
	runCmdOK(t, ns, "cc tunnel close vm 2")
}

// Bug: "cc tunnel list all" failed when one client had not opened its tunnel.
func TestCCTunnelListClientWithoutTunnel(t *testing.T) {
	ns := nsTNew(t, "cctunnelold")
	ccTVM(t, ns, 1, "new", &ccTGuest{tunnel: true})
	old := ccTVM(t, ns, 2, "old", &ccTGuest{})
	port := strconv.Itoa(freeTCPPort(t))
	runCmdOK(t, ns, "cc tunnel new "+port+" h 80")

	want := [][]string{{"new", "1", port, "h", "80"}}
	polltest.Until(t, "cc tunnel list all shows the tunnel", func() bool { return cmp.Equal(want, ccTTable(t, ns, "cc tunnel list all")) })
	if got, want := runCmdErr(t, ns, "cc tunnel list old"), "tunnel has not been initialized for "+old.UUID; got != want {
		t.Errorf("cc tunnel list old: error = %q, want %q", got, want)
	}
}

// Bug: "cc tunnel list" split an IPv6 destination at its first colon.
func TestCCTunnelListIPv6(t *testing.T) {
	ns := nsTNew(t, "cctunnel6")
	ccTVM(t, ns, 1, "vm", &ccTGuest{tunnel: true})
	port := strconv.Itoa(freeTCPPort(t))
	runCmdOK(t, ns, "cc tunnel vm "+port+" [fd00::1] 80")

	want := [][]string{{"vm", "1", port, "[fd00::1]", "80"}}
	polltest.Until(t, "the tunnel is there", func() bool { return len(ccTTable(t, ns, "cc tunnel list vm")) == 1 })
	if diff := cmp.Diff(want, ccTTable(t, ns, "cc tunnel list vm")); diff != "" {
		t.Errorf("cc tunnel list (-want +got):\n%s", diff)
	}
}

// Bug: a cc command for one VM also had an error from each other host.
func TestCCVMCommandsOnTwoHosts(t *testing.T) {
	ns := nsTNew(t, "cctwohosts")
	responses := filepath.Join(*f_iomBase, ns.Name, ron.RESPONSE_PATH)
	net := meshTStart(t)
	ns.setHosts(map[string]bool{hostname: true, "b": true})
	// b runs the commands in a namespace that does not have the VM
	remote := meshTRemote("b")
	meshTPeer(t, net, "b", func(m *meshage.Message) interface{} {
		c := m.Body.(meshageCommand)
		c.Original = strings.Replace(c.Original, ns.Name, "onb", 1)
		m.Body = c
		return remote(m)
	})

	g := &ccTGuest{tunnel: true, answer: func(*ron.Command) *ron.Response { return &ron.Response{RecordExitCode: true, ExitCode: 7} }}
	g.client.Hostname = "guest"
	vm := ccTVM(t, ns, 1, "vm", g)
	ns.ccServer.NewCommand(&ron.Command{Command: []string{"true"}})
	polltest.Until(t, "the response is there", func() bool { return len(ns.ccServer.GetCommand(1).CheckedIn) == 1 })

	port := strconv.Itoa(freeTCPPort(t))
	ok := []string{hostname + "||"}
	exit := []string{hostname + "|7|"}
	for _, tc := range []struct {
		cmd  string
		want []string
	}{
		{"cc tunnel vm " + port + " h 80", ok},
		{"cc tunnel list vm", ok},
		{"cc rtunnel list vm", ok},
		{"cc process list vm", ok},
		{"cc exitcode 1 vm", exit},
		{"cc exitcode 1 " + vm.UUID, exit},
		{"cc exitcode 1 guest", exit},
		{"cc tunnel list all", []string{"b||", hostname + "||"}},

		// an error of the host of the VM, and a VM that no host has
		{"cc exitcode 2 vm", []string{hostname + "||unable to get exit code: stat " + filepath.Join(responses, "2", vm.UUID, "exitcode") + ": no such file or directory"}},
		{"cc tunnel close vm 9", []string{hostname + "||forwarder with ID 9 not found"}},
		{"cc exitcode 1 nosuch", []string{hostname + "||vm not found: nosuch"}},
		{"cc process list nosuch", []string{hostname + "||vm not found: nosuch"}},
	} {
		if diff := cmp.Diff(tc.want, meshTRows(runCmd(t, ns, tc.cmd))); diff != "" {
			t.Errorf("%v (-want +got):\n%s", tc.cmd, diff)
		}
	}
	polltest.Until(t, "the tunnel is there", func() bool { return len(ccTTable(t, ns, "cc tunnel list vm")) == 1 })
	if diff := cmp.Diff(ok, meshTRows(runCmd(t, ns, "cc tunnel close vm 1"))); diff != "" {
		t.Errorf("cc tunnel close (-want +got):\n%s", diff)
	}

	// a host that does not answer can have the VM, so its error stays
	net.Join("silent", nil)
	ns.setHosts(map[string]bool{hostname: true, "b": true, "silent": true})
	meshTTimeout(t, 500*time.Millisecond)
	for cmd, want := range map[string][]string{
		"cc exitcode 1 vm":     {"silent||timed out", hostname + "|7|"},
		"cc exitcode 1 nosuch": {"silent||timed out"},
	} {
		if diff := cmp.Diff(want, meshTRows(runCmd(t, ns, cmd))); diff != "" {
			t.Errorf("%v with a silent host (-want +got):\n%s", cmd, diff)
		}
	}
}

func TestCCListenCommand(t *testing.T) {
	ns := nsTNew(t, "cclisten")
	port := strconv.Itoa(freeTCPPort(t))
	runCmdOK(t, ns, "cc listen "+port)
	conn, err := net.Dial("tcp", "127.0.0.1:"+port)
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
	if got, want := runCmdErr(t, ns, "cc listen "+port), "already listening on :"+port; got != want {
		t.Errorf("second listen: error = %q, want %q", got, want)
	}
}

func TestCCAutoUpdateCommand(t *testing.T) {
	for _, tc := range []struct{ ns, file string }{{"ccupdate", "ccupdate/miniccc"}, {DefaultNamespace, "miniccc.exe"}} {
		t.Run(tc.ns, func(t *testing.T) {
			ns := nsTNew(t, tc.ns)
			ccTIOM(t)
			if got, want := runCmdErr(t, ns, "cc auto-update true"), "no miniccc binaries found on the mesh"; got != want {
				t.Errorf("error = %q, want %q", got, want)
			}
			path := filepath.Join(*f_iomBase, tc.file)
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			cliTWrite(t, filepath.Dir(path), filepath.Base(path), "x")
			for _, set := range []string{"true", "false"} {
				runCmdOK(t, ns, "cc auto-update "+set)
				if got := runCmdOK(t, ns, "cc auto-update")[0].Response; got != set {
					t.Errorf("cc auto-update = %q, want %v", got, set)
				}
			}
		})
	}
}

func TestClearCCParts(t *testing.T) {
	ns := nsTNew(t, "ccclear")
	response := filepath.Join(*f_iomBase, ns.Name, ron.RESPONSE_PATH, "1", "u")

	for _, tc := range []struct {
		cmd  string
		left []string
	}{
		{"clear cc commands", []string{"filter", "prefix", "responses"}},
		{"clear cc filter", []string{"commands", "prefix", "responses"}},
		{"clear cc prefix", []string{"commands", "filter", "responses"}},
		{"clear cc responses", []string{"commands", "filter", "prefix"}},
		{"clear cc", nil},
	} {
		runCmdOK(t, ns, "cc filter os=x")
		runCmdOK(t, ns, "cc prefix p")
		runCmdOK(t, ns, "cc exec true")
		if err := os.MkdirAll(response, 0o755); err != nil {
			t.Fatal(err)
		}

		runCmdOK(t, ns, tc.cmd)
		var left []string
		if len(ccTTable(t, ns, "cc commands")) > 0 {
			left = append(left, "commands")
		}
		if ccTTable(t, ns, "cc filter") != nil {
			left = append(left, "filter")
		}
		if runCmdOK(t, ns, "cc prefix")[0].Response != "" {
			left = append(left, "prefix")
		}
		if _, err := os.Stat(response); err == nil {
			left = append(left, "responses")
		}
		if diff := cmp.Diff(tc.left, left); diff != "" {
			t.Errorf("state after %v (-want +got):\n%s", tc.cmd, diff)
		}
	}
}

// Each pattern of cc selects one sub handler. cliCC reads them from a map, so
// two would give a random one.
func TestCCSubHandlers(t *testing.T) {
	seen := map[string]bool{}
	for _, cmd := range []string{
		"cc listen 1", "cc auto-update", "cc auto-update true", "cc clients", "cc filter a=b", "cc commands", "cc prefix p",
		"cc send f", "cc recv f", "cc exec a", "cc exec-once a", "cc background a", "cc background-once a", "cc process list all",
		"cc process kill 1", "cc process killall a", "cc log level info", "cc responses 1 raw", "cc exitcode 1 v",
		"cc tunnel v 1 h 2", "cc tunnel close v 1", "cc tunnel list v", "cc rtunnel 1 h 2", "cc rtunnel list", "cc delete command 1",
		"cc delete response 1", "cc test-conn tcp h 1 wait 1s",
	} {
		var got []string
		for k := range minicli.MustCompile(cmd).BoolArgs {
			if ccCliSubHandlers[k] != nil {
				got = append(got, k)
			}
		}
		if len(got) != 1 {
			t.Errorf("%v selects the handlers %v, want one", cmd, got)
			continue
		}
		seen[got[0]] = true
	}
	for k := range ccCliSubHandlers {
		if !seen[k] {
			t.Errorf("no command selects the handler %v", k)
		}
	}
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

// Bug: "cc send" dropped the first error, so a failed transfer reported "file
// not found" for the copy in the namespace directory.
func TestFetchCCSendFile(t *testing.T) {
	missing := func(f string) error { return fmt.Errorf("get %v: %w", f, iomeshage.ErrNotFound) }
	full := errors.New("disk full")

	for _, tc := range []struct {
		name, ns string
		errs     map[string]error
		want     string
		wantErr  string
		tries    []string
	}{
		{"first", "ns", nil, "f", "", []string{"f"}},
		{"namespace", "ns", map[string]error{"f": missing("f")}, "ns/f", "", []string{"f", "ns/f"}},
		{"namespace after another error", "ns", map[string]error{"f": full}, "ns/f", "", []string{"f", "ns/f"}},
		{"missing", "ns", map[string]error{"f": missing("f"), "ns/f": missing("ns/f")}, "", "get ns/f: file not found", []string{"f", "ns/f"}},
		{"both", "ns", map[string]error{"f": full, "ns/f": missing("ns/f")}, "", "disk full\nget ns/f: file not found", []string{"f", "ns/f"}},
		{"file of a folder", "ns", map[string]error{"f": missing("f/link"), "ns/f": missing("ns/f")}, "", "get f/link: file not found\nget ns/f: file not found", []string{"f", "ns/f"}},
		{"default namespace", DefaultNamespace, map[string]error{"f": full}, "", "disk full", []string{"f"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var tries []string
			got, err := fetchCCSendFile(tc.ns, "f", func(f string) error {
				tries = append(tries, f)
				return tc.errs[f]
			})
			if got != tc.want || (err != nil || tc.wantErr != "") && fmt.Sprint(err) != tc.wantErr {
				t.Errorf("got %q, %v, want %q, %q", got, err, tc.want, tc.wantErr)
			}
			if !slices.Equal(tries, tc.tries) {
				t.Errorf("tried %v, want %v", tries, tc.tries)
			}
		})
	}

	// the error of the mesh has the clean name
	_, err := fetchCCSendFile("ns", "d/../f", func(f string) error { return missing(filepath.Clean(f)) })
	if got, want := fmt.Sprint(err), "get ns/f: file not found"; got != want {
		t.Errorf("missing file with a name that is not clean: got %q, want %q", got, want)
	}
}

// "cc send" sends the file that it fetched, which can be in the folder of the
// namespace.
func TestCCSendNamespaceFolder(t *testing.T) {
	old := ccSendFetch
	t.Cleanup(func() { ccSendFetch = old })

	for _, tc := range []struct{ ns, file, want, wantErr string }{
		{"ccsend", "f", "ccsend/f", ""},
		{"ccsend", "g", "", "unable to get file g via the mesh: get ccsend/g: file not found"},
		{DefaultNamespace, "f", "", "unable to get file f via the mesh: get f: file not found"},
	} {
		t.Run(tc.ns+" "+tc.file, func(t *testing.T) {
			ns := nsTNew(t, tc.ns)
			dir := filepath.Join(*f_iomBase, "ccsend")
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			cliTWrite(t, dir, "f", "data")
			ccSendFetch = func(file, _ string) (string, error) {
				if file != "ccsend/f" {
					return "", fmt.Errorf("get %v: %w", file, iomeshage.ErrNotFound)
				}
				return filepath.Join(*f_iomBase, file), nil
			}

			if got := runCmd(t, ns, "cc send "+tc.file)[0].Error; got != tc.wantErr {
				t.Errorf("error = %q, want %q", got, tc.wantErr)
			}
			var got, want []string
			for _, c := range ns.ccServer.GetCommands() {
				got = append(got, c.FilesSend...)
			}
			if tc.want != "" {
				want = []string{tc.want}
			}
			if !slices.Equal(got, want) {
				t.Errorf("files to send = %v, want %v", got, want)
			}
		})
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
		func(int) { runCmd(t, ns, "cc rtunnel 1 h 2") },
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

func FuzzCCCommandPreProcess(f *testing.F) {
	f.Add("stdin=a\nstdout=b\nstderr=c\nsession=user\ntimeout=1s\ncat\nx=y")
	f.Add("timeout=-1s\ncat")
	f.Add("a=b")
	f.Fuzz(func(t *testing.T, s string) {
		args := strings.Split(s, "\n")
		cmd, err := ccCommandPreProcess(args)
		if err != nil {
			if cmd != nil {
				t.Fatalf("got %v with the error %v", cmd, err)
			}
			return
		}

		// the command is the end of the arguments, and the options before it
		// give the fields
		n := len(args) - len(cmd.Command)
		if len(cmd.Command) == 0 || !slices.Equal(cmd.Command, args[n:]) {
			t.Fatalf("command = %q, want the end of %q", cmd.Command, args)
		}
		want := ron.Command{Command: cmd.Command}
		for _, a := range args[:n] {
			k, v, _ := strings.Cut(a, "=")
			switch k {
			case "stdin":
				want.Stdin = v
			case "stdout":
				want.Stdout = v
			case "stderr":
				want.Stderr = v
			case "session":
				want.Session = ron.Session(v)
			case "timeout":
				want.Timeout, _ = time.ParseDuration(v)
			default:
				t.Fatalf("%q is not an option, but the command starts after it", a)
			}
		}
		if diff := cmp.Diff(&want, cmd, cmpopts.IgnoreUnexported(ron.Command{})); diff != "" {
			t.Fatalf("command (-want +got):\n%s", diff)
		}
		if k, _, ok := strings.Cut(cmd.Command[0], "="); ok && slices.Contains([]string{"stdin", "stdout", "stderr", "session", "timeout"}, k) {
			t.Fatalf("the option %q is in the command", cmd.Command[0])
		}
	})
}
