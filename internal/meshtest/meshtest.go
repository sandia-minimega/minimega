// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

// Package meshtest is an in-process mesh for the tests of packages that send
// messages through internal/meshage. It has no socket and no goroutine. It is
// imported only by tests, as net/http/httptest is.
package meshtest

import (
	"bytes"
	"encoding/gob"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sync"

	"github.com/sandia-minimega/minimega/v2/internal/meshage"
)

// queueLen is the length of the message queue of a node, as in the packages
// that read from the mesh.
const queueLen = 1024

// Hook sees each message before its delivery. If deliver is false, the message
// is lost and the sender does not know. An error goes back to the sender, as a
// missing ACK does in the real mesh, and the message is lost too.
type Hook func(from, to string, body interface{}) (deliver bool, err error)

// Net is a mesh in which each node reaches each other node.
type Net struct {
	mu    sync.Mutex
	nodes map[string]*Node
	hook  Hook
}

// Node has the methods of meshage.Node that the users of the mesh call.
type Node struct {
	net  *Net
	name string
	recv chan *meshage.Message
}

// New returns a mesh with no nodes.
func New() *Net {
	return &Net{nodes: make(map[string]*Node)}
}

// SetHook replaces the hook. A nil hook delivers each message.
func (n *Net) SetHook(h Hook) {
	n.mu.Lock()
	defer n.mu.Unlock()

	n.hook = h
}

// Join adds a node. Its messages go to recv. If recv is nil, the node gets a
// queue of its own, which Receive returns: a test uses such a node to play a
// peer by hand.
func (n *Net) Join(name string, recv chan *meshage.Message) *Node {
	n.mu.Lock()
	defer n.mu.Unlock()

	if _, ok := n.nodes[name]; ok {
		panic("meshtest: two nodes with the name " + name)
	}
	if recv == nil {
		recv = make(chan *meshage.Message, queueLen)
	}

	node := &Node{net: n, name: name, recv: recv}
	n.nodes[name] = node

	return node
}

// Leave removes a node, as a node that stops or a cut link does.
func (n *Net) Leave(name string) {
	n.mu.Lock()
	defer n.mu.Unlock()

	delete(n.nodes, name)
}

// Name returns the name of the node.
func (n *Node) Name() string {
	return n.name
}

// Receive returns the queue of the node.
func (n *Node) Receive() <-chan *meshage.Message {
	return n.recv
}

// Deliver sends the later messages of the node to recv, for a user that makes
// its queue after it has its node.
func (n *Node) Deliver(recv chan *meshage.Message) {
	n.net.mu.Lock()
	defer n.net.mu.Unlock()

	n.recv = recv
}

// Mesh returns the nodes and their links. It always has the node itself.
func (n *Node) Mesh() map[string][]string {
	n.net.mu.Lock()
	defer n.net.mu.Unlock()

	ret := map[string][]string{n.name: nil}
	if _, ok := n.net.nodes[n.name]; !ok {
		return ret
	}

	names := slices.Sorted(maps.Keys(n.net.nodes))
	for _, name := range names {
		ret[name] = slices.DeleteFunc(slices.Clone(names), func(s string) bool { return s == name })
	}

	return ret
}

// Broadcast sends body to each other node.
func (n *Node) Broadcast(body interface{}) ([]string, error) {
	var to []string
	for name := range n.Mesh() {
		if name != n.name {
			to = append(to, name)
		}
	}
	slices.Sort(to)

	return n.Set(to, body)
}

// Set sends body to the recipients and returns the ones that have a route, as
// meshage.Node.Set does: it skips an unknown node with no error. The body goes
// through gob, so a receiver gets a copy with only the fields that a real mesh
// carries. Set blocks while the queue of a recipient is full.
func (n *Node) Set(recipients []string, body interface{}) ([]string, error) {
	if len(recipients) == 1 && recipients[0] == n.name {
		return nil, errors.New("cannot mesh send yourself")
	}

	sent := []string{}
	var errs string
	for _, to := range recipients {
		if to == n.name {
			continue
		}

		n.net.mu.Lock()
		hook := n.net.hook
		_, joined := n.net.nodes[n.name]
		peer, ok := n.net.nodes[to]
		var recv chan *meshage.Message
		if ok {
			recv = peer.recv
		}
		n.net.mu.Unlock()

		if !joined || !ok {
			continue
		}
		sent = append(sent, to)

		if hook != nil {
			deliver, err := hook(n.name, to, body)
			if err != nil {
				errs += err.Error() + "\n"
				continue
			}
			if !deliver {
				continue
			}
		}

		m, err := roundTrip(&meshage.Message{
			Recipients:   []string{to},
			Source:       n.name,
			CurrentRoute: []string{n.name},
			Command:      meshage.MESSAGE,
			Body:         body,
		})
		if err != nil {
			return sent, err
		}
		recv <- m
	}

	if errs != "" {
		return sent, errors.New(errs)
	}

	return sent, nil
}

// roundTrip returns a copy of m that went through gob.
func roundTrip(m *meshage.Message) (*meshage.Message, error) {
	// as minimega does, register the value type also when the body is a pointer
	gob.Register(reflect.Indirect(reflect.ValueOf(m.Body)).Interface())

	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(m); err != nil {
		return nil, fmt.Errorf("meshtest: encode a %T: %w", m.Body, err)
	}

	var ret meshage.Message
	if err := gob.NewDecoder(&buf).Decode(&ret); err != nil {
		return nil, fmt.Errorf("meshtest: decode a %T: %w", m.Body, err)
	}

	return &ret, nil
}
