// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bytes"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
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

func (n *meshTNode) BroadcastRecipients() []string {
	return slices.DeleteFunc(slices.Sorted(maps.Keys(n.Mesh())), func(s string) bool { return s == n.Name() })
}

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

// meshTTimeout sets the mesh timeout until the test ends.
func meshTTimeout(t *testing.T, d time.Duration) {
	t.Helper()

	old := meshageTimeout.Swap(int64(d))
	t.Cleanup(func() { meshageTimeout.Store(old) })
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

	const limits = "it must be from 0 to 9223372036 seconds"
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
		meshageVMLaunch{TID: 4, From: "kn1", QueuedVMs: &QueuedVMs{}, Namespace: "bad name!"},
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
// failure.
func TestMeshLaunchTimeout(t *testing.T) {
	net := meshTStart(t)
	net.Join("kn1", nil)
	meshTTimeout(t, 100*time.Millisecond)

	want := []string{hostname + "||timed out waiting for kn1 to launch VMs"}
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
