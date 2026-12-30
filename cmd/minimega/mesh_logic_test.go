// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/internal/iomeshage"
	"github.com/sandia-minimega/minimega/v2/internal/meshage"
	"github.com/sandia-minimega/minimega/v2/internal/meshtest"
	"github.com/sandia-minimega/minimega/v2/internal/miniplumber"
	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// meshTNode is a node of a mesh in this process. It records the calls of the
// methods that meshtest does not have.
type meshTNode struct {
	*meshtest.Node

	err    error // Dial and Hangup return it
	degree uint
	dialed []string
	hungup []string
}

func (n *meshTNode) Dial(addr string) error {
	n.dialed = append(n.dialed, addr)
	return n.err
}

func (n *meshTNode) Hangup(host string) error {
	n.hungup = append(n.hungup, host)
	return n.err
}

func (n *meshTNode) GetDegree() uint       { return n.degree }
func (n *meshTNode) SetDegree(degree uint) { n.degree = degree }
func (n *meshTNode) Dot() string           { return "graph mesh {}" }

// meshTStart gives the test a mesh that has only this node, an empty files
// folder, and a plumber, and runs the loops that handle the messages.
func meshTStart(t *testing.T) *meshtest.Net {
	t.Helper()
	setTestHostname()

	messages := make(chan *meshage.Message, 1024)
	net := meshtest.New()
	node := &meshTNode{Node: net.Join(hostname, messages)}

	oldNode, oldIOM, oldPlumber, oldBase := meshageNode, iom, plumber, *f_iomBase
	oldCommand, oldResponse := meshageCommandChan, meshageResponseChan
	oldLaunch := meshageVMLaunchChan

	meshageNode = node
	*f_iomBase = filepath.Join(t.TempDir(), "files")
	meshageCommandChan, meshageResponseChan = make(chan *meshage.Message, 1024), make(chan *meshage.Message, 1024)
	meshageVMLaunchChan = make(chan *meshage.Message, 1024)
	if err := iomeshageStart(node); err != nil {
		t.Fatal(err)
	}
	plumberStart(node)

	var mux, handlers sync.WaitGroup
	mux.Add(1)
	go func() {
		defer mux.Done()
		meshageMux(messages)
	}()
	for _, loop := range []func(){meshageHandler, meshageVMLauncher} {
		handlers.Add(1)
		go func() {
			defer handlers.Done()
			loop()
		}()
	}

	t.Cleanup(func() {
		// a send can still run
		meshageCommandLock.Lock()
		defer meshageCommandLock.Unlock()

		net.Leave(hostname)
		close(messages)
		mux.Wait()
		close(meshageCommandChan)
		close(meshageVMLaunchChan)
		handlers.Wait()
		close(plumber.Messages)

		meshageNode, iom, plumber, *f_iomBase = oldNode, oldIOM, oldPlumber, oldBase
		meshageCommandChan, meshageResponseChan = oldCommand, oldResponse
		meshageVMLaunchChan = oldLaunch
	})

	return net
}

// meshTPeer adds a node that sends what answer returns for each message, or
// nothing for nil.
func meshTPeer(t *testing.T, net *meshtest.Net, name string, answer func(m *meshage.Message) interface{}) *meshtest.Node {
	t.Helper()

	node := net.Join(name, nil)
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)

		for {
			select {
			case m := <-node.Receive():
				if resp := answer(m); resp != nil {
					node.Set([]string{m.Source}, resp)
				}
			case <-stop:
				return
			}
		}
	}()
	t.Cleanup(func() {
		close(stop)
		<-done
	})

	return node
}

// meshTRemote is an answer for meshTPeer. It runs each command in this process,
// with the VMs and the files of this process, and answers as the node name.
func meshTRemote(name string) func(m *meshage.Message) interface{} {
	return func(m *meshage.Message) interface{} {
		c, ok := m.Body.(meshageCommand)
		if !ok {
			return nil
		}

		resp := meshageExec(c)
		resp.Host = name

		return resp
	}
}

// meshTHost adds the host name to the mesh and to ns. Its commands and launches
// for ns run in the returned namespace. The test needs its own registry.
func meshTHost(t *testing.T, net *meshtest.Net, ns *Namespace, name string) *Namespace {
	t.Helper()

	on, remote := GetOrCreateNamespace("on-"+name), meshTRemote(name)
	meshTPeer(t, net, name, func(m *meshage.Message) interface{} {
		switch body := m.Body.(type) {
		case meshageCommand:
			body.Original = strings.Replace(body.Original, ns.Name, on.Name, 1)
			m.Body = body

			resp := remote(m).(meshageResponse)
			switch data := resp.Data.(type) {
			case *HostStats:
				data.Name = name
			case []VM:
				for _, vm := range data {
					switch vm := vm.(type) {
					case *KvmVM:
						vm.Host = name
					case *ContainerVM:
						vm.Host = name
					}
				}
			}
			return resp
		case meshageVMLaunch:
			body.Namespace = on.Name
			m.Body = body
			return meshageVMReply(m)
		}
		return nil
	})

	hosts := maps.Clone(ns.hostSet())
	hosts[name] = true
	ns.setHosts(hosts)

	return on
}

// meshTTimeout sets the mesh timeout until the test ends.
func meshTTimeout(t *testing.T, d time.Duration) {
	t.Helper()

	old := meshageTimeout.Swap(int64(d))
	t.Cleanup(func() { meshageTimeout.Store(old) })
}

// meshTLog returns the messages at level and above since the call.
func meshTLog(t *testing.T, level log.Level) func() string {
	t.Helper()

	ring := log.NewRing(4096)
	log.AddLogRing("mesh:"+t.Name(), ring, level)
	t.Cleanup(func() { log.DelLogger("mesh:" + t.Name()) })

	return func() string { return strings.Join(ring.Dump(), "\n") }
}

// meshTRows returns the responses as "host|response|error", in the order of the
// text.
func meshTRows(resps minicli.Responses) []string {
	var res []string
	for _, r := range resps {
		res = append(res, r.Host+"|"+r.Response+"|"+r.Error)
	}
	slices.Sort(res)

	return res
}

// Bug: a negative timeout and one that does not fit in a time.Duration were
// accepted, and then each command that waits for the mesh timed out at once.
func TestMeshTimeout(t *testing.T) {
	setTestHostname()
	t.Cleanup(func() { runCmdOK(t, nil, "mesh timeout 0") })

	const limits = "must be from 0 to 9223372036 seconds"
	for _, tc := range []struct{ set, wantErr, want string }{
		{"", "", "unlimited"},
		{"5", "", "5s"},
		{"-1", "invalid mesh timeout -1: " + limits, "5s"},
		{"9223372037", "invalid mesh timeout 9223372037: " + limits, "5s"},
		{"x", `strconv.Atoi: parsing "x": invalid syntax`, "5s"},
		{"0", "", "unlimited"},
		{"9223372036", "", "2562047h47m16s"},
	} {
		if tc.set != "" {
			if diff := cmp.Diff([]string{"|" + tc.wantErr}, cliTFlat(runCmd(t, nil, "mesh timeout "+tc.set))); diff != "" {
				t.Errorf("mesh timeout %v (-want +got):\n%s", tc.set, diff)
			}
		}
		if got := runCmdOK(t, nil, "mesh timeout")[0].Response; got != tc.want {
			t.Errorf("after %q: mesh timeout = %q, want %q", tc.set, got, tc.want)
		}
	}
}

// Bug: commands run in parallel, and the timeout was a data race.
func TestMeshTimeoutParallel(t *testing.T) {
	setTestHostname()
	t.Cleanup(func() { runCmdOK(t, nil, "mesh timeout 0") })
	runCmdOK(t, nil, "mesh timeout 5")

	cliTParallel(20,
		func(int) { runCmdOK(t, nil, "mesh timeout 5") },
		func(int) {
			if got := runCmdOK(t, nil, "mesh timeout")[0].Response; got != "5s" {
				t.Errorf("mesh timeout = %q, want 5s", got)
			}
		},
	)
}

// Bug: the loops for the messages ran before iom and plumber existed, so a
// message that came early ended the daemon.
func TestMeshageServeEarlyMessages(t *testing.T) {
	ns := cliTNamespace(t, "mesh-early")

	oldNode, oldIOM, oldPlumber, oldBase := meshageNode, iom, plumber, *f_iomBase
	oldCommand, oldLaunch := meshageCommandChan, meshageVMLaunchChan
	messages := make(chan *meshage.Message, 1024)
	t.Cleanup(func() {
		close(messages)
		close(meshageCommandChan)
		close(meshageVMLaunchChan)
		close(plumber.Messages)

		meshageNode, iom, plumber, *f_iomBase = oldNode, oldIOM, oldPlumber, oldBase
		meshageCommandChan, meshageVMLaunchChan = oldCommand, oldLaunch
	})

	iom, plumber = nil, nil
	*f_iomBase = filepath.Join(t.TempDir(), "files")
	meshageCommandChan, meshageVMLaunchChan = make(chan *meshage.Message, 8), make(chan *meshage.Message, 8)

	net := meshtest.New()
	node, kn1 := &meshTNode{Node: net.Join(hostname, messages)}, net.Join("kn1", nil)
	for _, body := range []interface{}{
		miniplumber.Message{TID: 1, From: "kn1", Type: miniplumber.MESSAGE_QUERY, Pipe: "p"},
		iomeshage.Message{TID: 2, From: "kn1", Type: iomeshage.TYPE_INFO, Filename: "f"},
		meshageCommand{TID: 3, Command: minicli.Command{Original: "version", Source: SourceMeshage, Namespace: ns.Name}},
		meshageVMLaunch{TID: 4, From: "kn1", QueuedVMs: &QueuedVMs{}, Namespace: ns.Name},
	} {
		if _, err := kn1.Set([]string{hostname}, body); err != nil {
			t.Fatal(err)
		}
	}

	var snoop func(*meshage.Message)
	if err := meshageServe(node, &snoop, messages); err != nil {
		t.Fatal(err)
	}
	if snoop == nil {
		t.Error("the node has no function that snoops")
	}

	// the four answers also order the reads of the globals before their restore
	got := map[string]int64{}
	for range 4 {
		polltest.Within(t, "an answer to an early message", func() {
			switch m := (<-kn1.Receive()).Body.(type) {
			case miniplumber.Message:
				got["pipe"] = m.TID
			case iomeshage.Message:
				got["file"] = m.TID
			case meshageResponse:
				got["command"] = int64(m.TID)
			case meshageVMResponse:
				got["launch"] = int64(m.TID)
			}
		})
	}
	if diff := cmp.Diff(map[string]int64{"pipe": 1, "file": 2, "command": 3, "launch": 4}, got); diff != "" {
		t.Errorf("TIDs of the answers (-want +got):\n%s", diff)
	}
}

// Bug: a host that a list had two times counted as two hosts, so mesh send
// waited for a response that did not come.
func TestMeshSendDuplicateHost(t *testing.T) {
	net := meshTStart(t)
	ns := cliTNamespace(t, "mesh-duplicate")
	for _, name := range []string{"kn1", "kn2"} {
		meshTPeer(t, net, name, meshTRemote(name))
	}
	meshTTimeout(t, 900*time.Millisecond)

	got := meshTRows(runCmd(t, ns, "mesh send kn1,kn[1-2],kn1 echo hi"))
	if diff := cmp.Diff([]string{"kn1|hi|", "kn2|hi|"}, got); diff != "" {
		t.Errorf("responses (-want +got):\n%s", diff)
	}

	got = meshTRows(runCmd(t, ns, "mesh send all,all echo hi"))
	if diff := cmp.Diff([]string{hostname + "||wildcard included amongst list of recipients"}, got); diff != "" {
		t.Errorf("responses to all,all (-want +got):\n%s", diff)
	}
}

// mesh2TAway sets the poll interval of the mesh and the limit for a host that
// is away. Call it before meshTStart, whose cleanup waits for the last send.
func mesh2TAway(t *testing.T, poll, shortest time.Duration, msa uint) {
	t.Helper()

	oldPoll, oldMin, oldMSA := meshageAwayPoll, meshageAwayMin, *f_msaTimeout
	meshageAwayPoll, meshageAwayMin, *f_msaTimeout = poll, shortest, msa
	t.Cleanup(func() { meshageAwayPoll, meshageAwayMin, *f_msaTimeout = oldPoll, oldMin, oldMSA })
}

// mesh2TWaitSend waits until the send that runs has read each response before the
// call. The send logs the response of node, because it has another TID.
func mesh2TWaitSend(t *testing.T, node *meshtest.Node, logged func(string) int) {
	t.Helper()

	node.Set([]string{hostname}, meshageResponse{TID: 1})
	polltest.Until(t, "the send logs the response", func() bool {
		return logged("invalid TID from response channel: 1") == 1
	})
}

// Bug: mesh send waited with no end for a host that left the mesh after it got
// the command.
func TestMeshSendHostLeaves(t *testing.T) {
	mesh2TAway(t, 5*time.Millisecond, 50*time.Millisecond, 0)
	net := meshTStart(t)
	ns := cliTNamespace(t, "mesh-leave")
	logged := cliTLog(t)
	meshTTimeout(t, 5*time.Second)
	kn2 := net.Join("kn2", nil)
	var kn1 *meshtest.Node
	kn1 = meshTPeer(t, net, "kn1", func(m *meshage.Message) interface{} {
		defer net.Leave("kn2") // it did not answer
		defer net.Leave("kn1") // it answered, so its response stays

		kn1.Set([]string{m.Source}, meshTRemote("kn1")(m))
		mesh2TWaitSend(t, kn2, logged)
		return nil
	})
	meshTPeer(t, net, "kn3", meshTRemote("kn3"))

	got := meshTRows(runCmd(t, ns, "mesh send all echo hi"))
	if diff := cmp.Diff([]string{"kn1|hi|", "kn2||left the mesh before it answered", "kn3|hi|"}, got); diff != "" {
		t.Errorf("responses (-want +got):\n%s", diff)
	}
}

// TestMeshSendTimeoutWhilePolling checks that a response starts the mesh timeout
// again, and that a look at the mesh does not.
func TestMeshSendTimeoutWhilePolling(t *testing.T) {
	mesh2TAway(t, 5*time.Millisecond, 50*time.Millisecond, 0)
	net := meshTStart(t)
	ns := cliTNamespace(t, "mesh-poll")
	logged := cliTLog(t)
	meshTTimeout(t, 0)
	kn2 := net.Join("kn2", nil)
	defer time.AfterFunc(4*time.Second, func() { net.Leave("kn2") }).Stop() // ends a send that still waits
	meshTPeer(t, net, "kn1", func(m *meshage.Message) interface{} {
		// the send already waits with no limit, so only the answer gives it one
		mesh2TWaitSend(t, kn2, logged)
		meshageTimeout.Store(int64(100 * time.Millisecond))
		return meshTRemote("kn1")(m)
	})

	got := meshTRows(runCmd(t, ns, "mesh send all echo hi"))
	if diff := cmp.Diff([]string{"kn1|hi|", "kn2||timed out"}, got); diff != "" {
		t.Errorf("responses (-want +got):\n%s", diff)
	}
}

// Bug: the limit was one minute for each -msa, so a command gave up on a host that
// was back in the mesh, but not yet in the topology of this node.
func TestMeshageAwayLimit(t *testing.T) {
	const largest = uint(math.MaxInt64 / int64(2*time.Second)) // see meshageStart

	for msa, want := range map[uint]time.Duration{
		1:       time.Minute,
		12:      time.Minute,
		13:      65 * time.Second,
		120:     10 * time.Minute,
		largest: math.MaxInt64 / (5 * time.Second) * 5 * time.Second,
	} {
		mesh2TAway(t, meshageAwayPoll, meshageAwayMin, msa)
		if got := meshageAwayLimit(); got != want {
			t.Errorf("-msa=%d: limit = %v, want %v", msa, got, want)
		}
	}
}

// TestMeshageAway checks that only a host that is away for the full limit, here
// five MSA periods, has left.
func TestMeshageAway(t *testing.T) {
	mesh2TAway(t, time.Hour, 0, 720)
	in, out := map[string][]string{"kn1": nil}, map[string][]string{}

	a := meshageAway{}
	check := func(when string, mesh map[string][]string, want bool) {
		t.Helper()

		if got := a.left("kn1", mesh); got != want {
			t.Errorf("%s: left = %v, want %v", when, got, want)
		}
	}
	check("first look", out, false)
	a["kn1"] = a["kn1"].Add(-time.Hour)
	check("after the limit", out, true)
	check("back in the mesh", in, false)
	check("away again", out, false)
}

// Bug: "file stream" over the mesh gave only the first part of a file, with no
// error.
func TestMeshSendFileStream(t *testing.T) {
	net := meshTStart(t)
	ns := cliTNamespace(t, "mesh-stream")
	meshTPeer(t, net, "kn1", meshTRemote("kn1"))

	for _, tc := range []struct {
		name, wantErr string
		size          int
	}{
		{"one part", "", iomeshage.PART_SIZE},
		{"two parts", "the mesh sent only the first of 2 responses", iomeshage.PART_SIZE + 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := bytes.Repeat([]byte("0123456789abcde"), iomeshage.PART_SIZE/15+1)[:tc.size]
			cliTWrite(t, *f_iomBase, "f", string(data))

			resps := runCmd(t, ns, "mesh send kn1 file stream f")
			if diff := cmp.Diff([]string{"kn1||" + tc.wantErr}, meshTRows(resps)); diff != "" {
				t.Fatalf("responses (-want +got):\n%s", diff)
			}
			if got, _ := resps[0].Data.([]byte); !bytes.Equal(got, data[:iomeshage.PART_SIZE]) {
				t.Errorf("got %d bytes, want the first %d bytes of the file", len(got), iomeshage.PART_SIZE)
			}
		})
	}
}

// meshTLaunch launches n VMs on host and returns the responses.
func meshTLaunch(t *testing.T, host string, n int) []string {
	t.Helper()

	var resps minicli.Responses
	polltest.Within(t, "the launch", func() {
		for r := range meshageLaunch(host, "mesh-launch", &QueuedVMs{Names: make([]string, n)}) {
			resps = append(resps, r...)
		}
	})

	return meshTRows(resps)
}

// Bug: a launch that timed out gave no response, so the scheduler counted no
// failure. A look at the mesh does not start the timeout again.
func TestMeshLaunchTimeout(t *testing.T) {
	mesh2TAway(t, 5*time.Millisecond, 50*time.Millisecond, 0)
	net := meshTStart(t)
	net.Join("kn1", nil)
	defer time.AfterFunc(4*time.Second, func() { net.Leave("kn1") }).Stop() // ends a launch that still waits
	meshTTimeout(t, 100*time.Millisecond)

	want := []string{hostname + "||timed out waiting for kn1 to launch VMs"}
	if diff := cmp.Diff(want, meshTLaunch(t, "kn1", 1)); diff != "" {
		t.Errorf("responses (-want +got):\n%s", diff)
	}
}

// Bug: a launch waited with no end for a host that left the mesh.
func TestMeshLaunchHostLeaves(t *testing.T) {
	mesh2TAway(t, 5*time.Millisecond, 50*time.Millisecond, 0)
	net := meshTStart(t)
	meshTTimeout(t, 4*time.Second)
	meshTPeer(t, net, "kn1", func(*meshage.Message) interface{} {
		net.Leave("kn1")
		return nil
	})

	want := []string{hostname + "||kn1 left the mesh before it answered"}
	if diff := cmp.Diff(want, meshTLaunch(t, "kn1", 1)); diff != "" {
		t.Errorf("responses (-want +got):\n%s", diff)
	}
}

// Bug: a late response to an old launch went back into the channel again and
// again, which used a full CPU core, and no later launch timed out.
func TestMeshLaunchStaleResponse(t *testing.T) {
	net := meshTStart(t)
	logged := cliTLog(t)
	meshTTimeout(t, 300*time.Millisecond)

	kn1 := net.Join("kn1", nil)
	if _, err := kn1.Set([]string{hostname}, meshageVMResponse{TID: 1}); err != nil {
		t.Fatal(err)
	}

	want := []string{hostname + "||timed out waiting for kn1 to launch VMs"}
	if diff := cmp.Diff(want, meshTLaunch(t, "kn1", 1)); diff != "" {
		t.Errorf("responses (-want +got):\n%s", diff)
	}
	polltest.Until(t, "the stale response is in the log", func() bool {
		return logged("no launch waits for the response with TID 1") == 1
	})
}

// TestMeshLaunchParallel checks that each of the launches that wait at the same
// time gets its own response. The peer answers in the reverse order.
func TestMeshLaunchParallel(t *testing.T) {
	net := meshTStart(t)
	kn1 := net.Join("kn1", nil)

	const launches = 8
	answered := make(chan struct{})
	go func() {
		defer close(answered)

		var resps []meshageVMResponse
		for range launches {
			m := (<-kn1.Receive()).Body.(meshageVMLaunch)
			resps = append(resps, meshageVMResponse{TID: m.TID, Errors: []string{fmt.Sprint("for ", len(m.Names))}})
		}
		for _, resp := range slices.Backward(resps) {
			kn1.Set([]string{hostname}, resp)
		}
	}()

	cliTParallel(launches, func(i int) {
		n := i + 1
		if diff := cmp.Diff([]string{fmt.Sprintf("kn1|%d|for %d", n, n)}, meshTLaunch(t, "kn1", n)); diff != "" {
			t.Errorf("responses to the launch of %d VMs (-want +got):\n%s", n, diff)
		}
	})
	<-answered

	meshageVMWaitersLock.Lock()
	defer meshageVMWaitersLock.Unlock()
	if n := len(meshageVMWaiters); n != 0 {
		t.Errorf("%d launches wait after the last response, want 0", n)
	}
}

// TestMeshLaunchSecondResponse checks that a second response for a launch does
// not block and does not replace the first one.
func TestMeshLaunchSecondResponse(t *testing.T) {
	tid, answer := meshageVMWait()
	defer meshageVMForget(tid)

	polltest.Within(t, "the delivery of two responses", func() {
		for _, e := range []string{"first", "second"} {
			meshageVMDeliver(meshageVMResponse{TID: tid, Errors: []string{e}})
		}
	})
	if diff := cmp.Diff([]string{"first"}, (<-answer).Errors); diff != "" {
		t.Errorf("errors of the response (-want +got):\n%s", diff)
	}
	if n := len(answer); n != 0 {
		t.Errorf("%d more responses, want 0", n)
	}
}

// Bug: a command from a peer ended the daemon when it came before main set the
// active namespace.
func TestMeshageExecBeforeNamespace(t *testing.T) {
	nsTRegistry(t)
	namespaceLock.Lock()
	namespace = ""
	namespaceLock.Unlock()

	resp := meshageExec(meshageCommand{TID: 1, Command: minicli.Command{Original: "vm info", Source: SourceMeshage}})
	if resp.Error != "" || resp.TID != 1 {
		t.Errorf("got the error %q and TID %d, want no error and 1", resp.Error, resp.TID)
	}

	var names []string
	for _, ns := range allNamespaces() {
		names = append(names, ns.Name)
	}
	if diff := cmp.Diff([]string{DefaultNamespace}, names); diff != "" {
		t.Errorf("namespaces (-want +got):\n%s", diff)
	}
}

// meshTHostname sets the name of this node until the test ends. Call it before
// meshTStart.
func meshTHostname(t *testing.T, name string) {
	t.Helper()

	old := hostname
	hostname = name
	t.Cleanup(func() { hostname = old })
}

func TestMeshCommands(t *testing.T) {
	meshTHostname(t, "me")
	net := meshTStart(t)
	ns := cliTNamespace(t, "mesh-commands")
	for _, name := range []string{"kn2", "kn1"} {
		net.Join(name, nil)
	}
	node := meshageNode.(*meshTNode)
	dot := filepath.Join(t.TempDir(), "mesh.dot")

	for _, tc := range []struct{ cmd, want string }{
		{"mesh degree 3", "|"},
		{"mesh degree", "3|"},
		{"mesh degree x", `|strconv.ParseUint: parsing "x": invalid syntax`},
		{"mesh dial h1", "|"},
		{"mesh hangup h2", "|"},
		{"mesh dot " + dot, "|"},
		{"mesh dot /nonexistent/x", "|open /nonexistent/x: no such file or directory"},
		{"mesh list", "kn1\n |--kn2\n |--me\nkn2\n |--kn1\n |--me\nme\n |--kn1\n |--kn2\n|"},
		{"mesh list all", "kn[1-2],me|"},
		{"mesh list peers", "kn[1-2]|"},
	} {
		if diff := cmp.Diff([]string{tc.want}, cliTFlat(runCmd(t, ns, tc.cmd))); diff != "" {
			t.Errorf("%q: responses (-want +got):\n%s", tc.cmd, diff)
		}
	}

	if node.degree != 3 {
		t.Errorf("degree of the node = %d, want 3", node.degree)
	}
	if diff := cmp.Diff([][]string{{"h1"}, {"h2"}}, [][]string{node.dialed, node.hungup}); diff != "" {
		t.Errorf("hosts that the node dialed and hung up (-want +got):\n%s", diff)
	}
	if b, err := os.ReadFile(dot); err != nil || string(b) != node.Dot() {
		t.Errorf("dot file = %q, %v; want %q", b, err, node.Dot())
	}

	node.err = errors.New("refused")
	for _, cmd := range []string{"mesh dial h1", "mesh hangup h2"} {
		if got := runCmdErr(t, ns, cmd); got != "refused" {
			t.Errorf("%q: error %q, want the error of the node", cmd, got)
		}
	}

	for cmd, want := range map[string][]string{
		"mesh list all":   {"kn1", "kn2", "me"},
		"mesh list peers": {"kn1", "kn2"},
	} {
		if diff := cmp.Diff(want, runCmdOK(t, ns, cmd)[0].Data); diff != "" {
			t.Errorf("%q: data (-want +got):\n%s", cmd, diff)
		}
	}

	r := runCmdOK(t, ns, "mesh status")[0]
	want := [][]string{{"size", "degree", "peers", "context", "port"}, {"3", "3", "2", *f_context, strconv.Itoa(*f_port)}}
	if diff := cmp.Diff(want, append([][]string{r.Header}, r.Tabular...)); diff != "" {
		t.Errorf("mesh status (-want +got):\n%s", diff)
	}
}

func TestMeshSend(t *testing.T) {
	net := meshTStart(t)
	ns := cliTNamespace(t, "mesh-send")
	logged := cliTLog(t)
	for _, name := range []string{"kn1", "kn2"} {
		meshTPeer(t, net, name, meshTRemote(name))
	}
	silent := net.Join("silent", nil)
	send := func(cmd string) []string {
		var res []string
		for _, r := range runCmd(t, ns, cmd) {
			res = append(res, r.Host+"|"+r.Response+"|"+r.Error)
		}
		return res
	}

	// a response to a command of the past
	if _, err := silent.Set([]string{hostname}, meshageResponse{TID: 1, Response: minicli.Response{Host: "kn1", Response: "old"}}); err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff([]string{"kn2|hi|", "kn1|hi|"}, send("mesh send kn2,kn1 echo hi")); diff != "" {
		t.Errorf("responses of two peers (-want +got):\n%s", diff)
	}
	if n := logged("invalid TID from response channel: 1"); n != 1 {
		t.Errorf("the old response was logged %d times, want 1", n)
	}

	// kn1 answers while the wait for the silent peer goes on
	meshTTimeout(t, 900*time.Millisecond)
	if diff := cmp.Diff([]string{"silent||timed out", "kn1|hi|"}, send("mesh send silent,kn1 echo hi")); diff != "" {
		t.Errorf("responses with a silent peer (-want +got):\n%s", diff)
	}
	net.Leave("silent")
	got := send("mesh send all echo hi")
	slices.Sort(got)
	if diff := cmp.Diff([]string{"kn1|hi|", "kn2|hi|"}, got); diff != "" {
		t.Errorf("responses to all (-want +got):\n%s", diff)
	}

	net.SetHook(func(_, to string, _ interface{}) (bool, error) { return false, errors.New("no ACK from " + to) })
	for cmd, want := range map[string]string{
		"mesh send all,kn1 echo hi": "wildcard included amongst list of recipients",
		"mesh send kn[ echo hi":     "unterminated '['",
		"mesh send kn1 echo hi":     "no ACK from kn1\n",
	} {
		if diff := cmp.Diff([]string{hostname + "||" + want}, send(cmd)); diff != "" {
			t.Errorf("%q: responses (-want +got):\n%s", cmd, diff)
		}
	}
}

func TestMeshNamespaceFanOut(t *testing.T) {
	net := meshTStart(t)
	ns := cliTNamespace(t, "mesh-fan-out")
	ns.setHosts(map[string]bool{hostname: true, "kn1": true})
	ns.VMs = VMs{m: map[int]VM{1: nsTVM(1, ns.Name, "a")}}

	var got []string
	remote := meshTRemote("kn1")
	meshTPeer(t, net, "kn1", func(m *meshage.Message) interface{} {
		c := m.Body.(meshageCommand)
		got = append(got, c.Original+"|"+c.Source)
		return remote(m)
	})

	minicli.ClearHistory()
	rows := map[string]int{}
	for _, r := range runCmdOK(t, ns, "vm info") {
		rows[r.Host] += len(r.Tabular)
	}
	if diff := cmp.Diff(map[string]int{hostname: 1, "kn1": 1}, rows); diff != "" {
		t.Errorf("rows of each host (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff([]string{"namespace mesh-fan-out vm info|" + SourceMeshage}, got); diff != "" {
		t.Errorf("commands of the peer (-want +got):\n%s", diff)
	}
	if got := minicli.History(); got != "vm info" {
		t.Errorf("history = %q, want only vm info", got)
	}
}

func TestMeshLaunch(t *testing.T) {
	net := meshTStart(t)
	ns := cliTNamespace(t, "mesh-launch")

	var errs []string
	meshTPeer(t, net, "kn1", func(m *meshage.Message) interface{} {
		l := m.Body.(meshageVMLaunch)
		if diff := cmp.Diff([]string{"a", "b"}, l.Names); diff != "" || l.Namespace != ns.Name || l.From != hostname {
			t.Errorf("launch in %q from %q, names (-want +got):\n%s", l.Namespace, l.From, diff)
		}
		return meshageVMResponse{TID: l.TID, Errors: errs}
	})
	launch := func(host string) []string {
		out := make(chan minicli.Responses, 2)
		ns.hostLaunch(host, &QueuedVMs{Names: []string{"a", "b"}}, out)
		close(out)

		var resps minicli.Responses
		for r := range out {
			resps = append(resps, r...)
		}
		return meshTRows(resps)
	}
	check := func(when, host, want string) {
		t.Helper()

		if diff := cmp.Diff([]string{want}, launch(host)); diff != "" {
			t.Errorf("%s: responses (-want +got):\n%s", when, diff)
		}
	}

	check("no error", "kn1", "kn1|2|")
	errs = []string{"first", "second"}
	check("two errors", "kn1", "kn1|2|first\nsecond")
	check("unknown host", "kn2", hostname+"||no route to host: kn2")
	net.SetHook(func(_, _ string, _ interface{}) (bool, error) { return false, errors.New("no ACK") })
	check("no ACK", "kn1", hostname+"||no ACK\n")
}

func TestMeshageMux(t *testing.T) {
	net := meshTStart(t)
	kn1 := net.Join("kn1", nil)
	logs := meshTLog(t, log.INFO)

	open, full := make(chan string, 1), make(chan string, 1)
	full <- "old"
	for name, c := range map[string]chan string{"mesh-open": open, "mesh-full": full} {
		addStatusMessageChannel(name, c)
		t.Cleanup(func() { delStatusMessageChannel(name) })
	}

	for _, body := range []interface{}{
		meshageLogMessage{From: "kn1", Level: log.INFO, Log: "text 1"},
		meshageLogMessage{From: "kn1", Level: log.WARN, Log: "text 2"},
		meshageLogMessage{From: "kn1", Level: log.ERROR, Log: "text 3"},
		meshageLogMessage{From: "kn1", Level: log.FATAL, Log: "text 4"},
		meshageStatusMessage{From: "kn1", Status: "s"},
		"a string",
	} {
		if _, err := kn1.Set([]string{hostname}, body); err != nil {
			t.Fatal(err)
		}
	}
	// the mux handles the messages in order, so this is the end
	polltest.Until(t, "the last message is in the log", func() bool { return strings.Contains(logs(), "got invalid message!") })

	var got []string
	for _, line := range strings.Split(logs(), "\n") {
		if _, text, ok := strings.Cut(line, "[node: kn1] "); ok {
			got = append(got, strings.Fields(line)[2]+" "+strings.TrimSpace(text))
		}
	}
	if diff := cmp.Diff([]string{"INFO text 1", "WARN text 2", "ERROR text 3", "ERROR text 4"}, got); diff != "" {
		t.Errorf("messages of kn1 in the log (-want +got):\n%s", diff)
	}
	if got := []string{<-open, <-full}; !slices.Equal(got, []string{"[kn1]: s", "old"}) {
		t.Errorf("the status channels got %q, want the status and the old text", got)
	}
}

// TestMeshReplyError checks that a reply that the mesh does not take is in the
// log.
func TestMeshReplyError(t *testing.T) {
	net := meshTStart(t)
	ns := cliTNamespace(t, "mesh-reply")
	logged := cliTLog(t)
	kn1 := net.Join("kn1", nil)
	net.SetHook(func(from, _ string, body interface{}) (bool, error) {
		if from == hostname {
			return false, fmt.Errorf("no ACK for %T", body)
		}
		return true, nil
	})

	for _, body := range []interface{}{
		meshageCommand{TID: 1, Command: minicli.Command{Original: "version", Source: SourceMeshage, Namespace: ns.Name}},
		meshageVMLaunch{TID: 2, QueuedVMs: &QueuedVMs{}, Namespace: ns.Name},
	} {
		if _, err := kn1.Set([]string{hostname}, body); err != nil {
			t.Fatal(err)
		}
	}
	polltest.Until(t, "the two errors are in the log", func() bool {
		return logged("no ACK for main.meshageResponse") == 1 && logged("no ACK for main.meshageVMResponse") == 1
	})
}

func TestSendStatusMessage(t *testing.T) {
	net := meshTStart(t)
	kn1 := net.Join("kn1", nil)

	sendStatusMessage("half", "kn1")
	polltest.Within(t, "a status message", func() {
		m, ok := (<-kn1.Receive()).Body.(meshageStatusMessage)
		if !ok || m.From != hostname || m.Status != "half" || m.TID == 0 {
			t.Errorf("the peer got %+v, want the status half from %v with a TID", m, hostname)
		}
	})
}

func TestHostnameSuggestPeers(t *testing.T) {
	meshTHostname(t, "k-me")
	net := meshTStart(t)
	for _, name := range []string{"kn1", "kn2", "x"} {
		net.Join(name, nil)
	}

	for _, tc := range []struct {
		cmd  string
		want []string
	}{
		{"mesh hangup k", []string{"kn1", "kn2"}}, // direct peers
		{"mesh send k", []string{"kn1", "kn2"}},
		{"mesh send ", []string{"all", "kn1", "kn2", "x"}},
	} {
		got := minicli.Suggest(tc.cmd)
		for i := range got {
			got[i] = strings.TrimSpace(got[i])
		}
		slices.Sort(got)
		if diff := cmp.Diff(tc.want, got); diff != "" {
			t.Errorf("suggestions for %q (-want +got):\n%s", tc.cmd, diff)
		}
	}
}

// TestMeshageServeFilesError checks that no loop runs when the files folder
// cannot be made. A loop would be a goroutine leak.
func TestMeshageServeFilesError(t *testing.T) {
	oldNode, oldIOM, oldPlumber, oldBase := meshageNode, iom, plumber, *f_iomBase
	t.Cleanup(func() { meshageNode, iom, plumber, *f_iomBase = oldNode, oldIOM, oldPlumber, oldBase })

	plumber = nil
	*f_iomBase = filepath.Join(cliTWrite(t, t.TempDir(), "f", ""), "files")
	messages := make(chan *meshage.Message)
	node := &meshTNode{Node: meshtest.New().Join("me", messages)}
	var snoop func(*meshage.Message)
	if err := meshageServe(node, &snoop, messages); err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Errorf("meshageServe = %v, want an error for the files folder", err)
	}
	if plumber != nil || snoop != nil {
		t.Error("the plumber or the snooper, which needs iom, started after the error")
	}
}
