// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package ron

import (
	"encoding/gob"
	"errors"
	"fmt"
	"io"
	"net"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/minitunnel"
	"github.com/sandia-minimega/minimega/v2/internal/polltest"
)

func freePort(t *testing.T) int {
	t.Helper()

	ln, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	return ln.Addr().(*net.TCPAddr).Port
}

// newTestTunnel returns the minimega end of a tunnel whose miniccc end is a
// real minitunnel server.
func newTestTunnel(t *testing.T) *minitunnel.Tunnel {
	t.Helper()

	guest, host := net.Pipe()
	t.Cleanup(func() {
		guest.Close()
		host.Close()
	})

	errs := make(chan error, 1)
	go func() {
		errs <- minitunnel.ListenAndServe(guest)
	}()

	tunnel, err := minitunnel.Dial(host)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	if err := <-errs; err != nil {
		t.Fatalf("ListenAndServe: %v", err)
	}

	return tunnel
}

// newSilentTunnel returns the minimega end of a tunnel whose miniccc end
// answers the handshake and then drops every message without an ACK. forward
// gets a value each time the miniccc end gets a FORWARD message.
func newSilentTunnel(t *testing.T, forward chan<- struct{}) *minitunnel.Tunnel {
	t.Helper()

	guest, host := net.Pipe()
	t.Cleanup(func() {
		guest.Close()
		host.Close()
	})

	type message struct {
		Type int
		Ack  bool
	}

	go func() {
		enc, dec := gob.NewEncoder(guest), gob.NewDecoder(guest)

		var m message
		if err := dec.Decode(&m); err != nil {
			return
		}
		if err := enc.Encode(&message{Type: minitunnel.HANDSHAKE, Ack: true}); err != nil {
			return
		}

		for {
			var m message
			if err := dec.Decode(&m); err != nil {
				return
			}
			if m.Type == minitunnel.FORWARD {
				forward <- struct{}{}
			}
		}
	}()

	tunnel, err := minitunnel.Dial(host)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}

	return tunnel
}

// serveOnce accepts one connection on a new listener, expects "hello", and
// answers "world". It returns the listener's port and a channel that gets the
// result.
func serveOnce(t *testing.T) (int, <-chan error) {
	t.Helper()

	dest, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { dest.Close() })

	served := make(chan error, 1)
	go func() {
		conn, err := dest.Accept()
		if err != nil {
			served <- err
			return
		}
		defer conn.Close()

		buf := make([]byte, len("hello"))
		if _, err := io.ReadFull(conn, buf); err != nil {
			served <- err
			return
		}
		if string(buf) != "hello" {
			served <- fmt.Errorf("destination got %q, want %q", buf, "hello")
			return
		}

		_, err = conn.Write([]byte("world"))
		served <- err
	}()

	return dest.Addr().(*net.TCPAddr).Port, served
}

// checkReverse sends "hello" through the reverse tunnel on src and expects
// "world" back from the destination.
func checkReverse(t *testing.T, src int, served <-chan error) {
	t.Helper()

	conn, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", src))
	if err != nil {
		t.Fatalf("dial reverse tunnel: %v", err)
	}
	defer conn.Close()

	if _, err := conn.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}

	buf := make([]byte, len("world"))
	if _, err := io.ReadFull(conn, buf); err != nil {
		t.Fatal(err)
	}
	if string(buf) != "world" {
		t.Fatalf("client got %q, want %q", buf, "world")
	}

	if err := <-served; err != nil {
		t.Fatal(err)
	}
}

func TestReverseTunnelsMatchingClients(t *testing.T) {
	dst, served := serveOnce(t)

	s := &Server{
		clients: map[string]*client{
			"match": {Client: &Client{UUID: "match", OS: "linux"}, tunnel: newTestTunnel(t)},
			// Reverse fails on this client's nil tunnel unless the filter skips it
			"other": {Client: &Client{UUID: "other", OS: "windows"}},
		},
	}

	src := freePort(t)

	if err := s.Reverse(&Filter{OS: "linux"}, src, "127.0.0.1", dst); err != nil {
		t.Fatalf("Reverse: %v", err)
	}

	checkReverse(t, src, served)
}

func TestReverseNoMatchingClients(t *testing.T) {
	s := &Server{
		clients: map[string]*client{
			"other": {Client: &Client{UUID: "other", OS: "windows"}},
		},
	}

	err := s.Reverse(&Filter{OS: "linux"}, freePort(t), "127.0.0.1", 80)
	if err == nil || err.Error() != "no clients match filter: os=linux" || !errors.Is(err, ErrNoClients) {
		t.Fatalf("Reverse with filter = %v, want no clients match filter", err)
	}

	s = &Server{clients: map[string]*client{}}

	err = s.Reverse(nil, freePort(t), "127.0.0.1", 80)
	if err == nil || err.Error() != "no clients connected" || !errors.Is(err, ErrNoClients) {
		t.Fatalf("Reverse without clients = %v, want no clients connected", err)
	}
}

func TestReverseContinuesAfterFailedClients(t *testing.T) {
	dst, served := serveOnce(t)

	s := &Server{
		clients: map[string]*client{
			"a-uninitialized": {Client: &Client{UUID: "a-uninitialized"}},
			"b-working":       {Client: &Client{UUID: "b-working"}, tunnel: newTestTunnel(t)},
			"c-uninitialized": {Client: &Client{UUID: "c-uninitialized"}},
		},
	}

	src := freePort(t)

	err := s.Reverse(nil, src, "127.0.0.1", dst)
	if err == nil {
		t.Fatal("Reverse succeeded, want an error for each uninitialized client")
	}

	want := "a-uninitialized: tunnel has not been initialized\n" +
		"c-uninitialized: tunnel has not been initialized"
	if err.Error() != want {
		t.Fatalf("Reverse error = %q, want %q", err, want)
	}

	checkReverse(t, src, served)
}

func TestReverseTimesOutWithoutHoldingClientLock(t *testing.T) {
	defer func(d time.Duration) { reverseTimeout = d }(reverseTimeout)
	reverseTimeout = 100 * time.Millisecond

	forward := make(chan struct{}, 1)

	s := &Server{
		clients: map[string]*client{
			"silent": {Client: &Client{UUID: "silent"}, tunnel: newSilentTunnel(t, forward)},
		},
	}

	src := freePort(t)

	errs := make(chan error, 1)
	go func() {
		errs <- s.Reverse(nil, src, "127.0.0.1", 80)
	}()

	select {
	case <-forward:
	case <-time.After(5 * time.Second):
		t.Fatal("client did not get the FORWARD message")
	}

	if !s.clientLock.TryLock() {
		t.Error("Reverse holds clientLock while it waits for the client")
	} else {
		s.clientLock.Unlock()
	}

	select {
	case err := <-errs:
		if err == nil || !strings.HasPrefix(err.Error(), "silent: no response from client") {
			t.Fatalf("Reverse error = %v, want a timeout for client silent", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Reverse did not time out")
	}
}

func TestListReversesRecordsOpenedTunnels(t *testing.T) {
	s := &Server{
		clients: map[string]*client{
			"uninitialized": {Client: &Client{UUID: "uninitialized"}},
			"working":       {Client: &Client{UUID: "working"}, tunnel: newTestTunnel(t)},
		},
	}

	src := freePort(t)

	err := s.Reverse(nil, src, "127.0.0.1", 80)
	if err == nil || err.Error() != "uninitialized: tunnel has not been initialized" {
		t.Fatalf("Reverse error = %v, want an error for client uninitialized", err)
	}

	// src is in use on the working client now, so its second tunnel fails
	err = s.Reverse(&Filter{UUID: "working"}, src, "127.0.0.1", 81)
	if err == nil || !strings.HasPrefix(err.Error(), "working: ") {
		t.Fatalf("Reverse error = %v, want an error for client working", err)
	}

	got, err := s.ListReverses("working")
	if err != nil {
		t.Fatalf("ListReverses(working): %v", err)
	}
	want := []minitunnel.ReverseTunnel{{Source: src, Host: "127.0.0.1", Dest: 80}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ListReverses(working) = %v, want %v", got, want)
	}

	got, err = s.ListReverses("uninitialized")
	if err != nil || len(got) != 0 {
		t.Fatalf("ListReverses(uninitialized) = %v, %v, want no tunnels", got, err)
	}

	if _, err := s.ListReverses("missing"); err == nil || err.Error() != "no such client: missing" {
		t.Fatalf("ListReverses(missing) = %v, want no such client", err)
	}
}

func TestListReversesSkipsSilentClient(t *testing.T) {
	defer func(d time.Duration) { reverseTimeout = d }(reverseTimeout)
	reverseTimeout = 100 * time.Millisecond

	s := &Server{
		clients: map[string]*client{
			"silent": {Client: &Client{UUID: "silent"}, tunnel: newSilentTunnel(t, make(chan struct{}, 1))},
		},
	}

	if err := s.Reverse(nil, freePort(t), "127.0.0.1", 80); err == nil {
		t.Fatal("Reverse succeeded, want a timeout for client silent")
	}

	got, err := s.ListReverses("silent")
	if err != nil || len(got) != 0 {
		t.Fatalf("ListReverses(silent) = %v, %v, want no tunnels", got, err)
	}
}

// newHeldTunnel returns the minimega end of a tunnel whose miniccc end answers
// the handshake, sends the TID of each FORWARD message to forward, and sends an
// ACK for each TID that the test sends to the returned channel.
func newHeldTunnel(t *testing.T, forward chan<- int) (*minitunnel.Tunnel, chan<- int) {
	t.Helper()

	guest, host := net.Pipe()
	t.Cleanup(func() {
		guest.Close()
		host.Close()
	})

	type message struct {
		Type int
		Ack  bool
		TID  int
	}

	answers := make(chan int)
	t.Cleanup(func() { close(answers) })

	go func() {
		enc, dec := gob.NewEncoder(guest), gob.NewDecoder(guest)

		var m message
		if err := dec.Decode(&m); err != nil {
			return
		}
		if err := enc.Encode(&message{Type: minitunnel.HANDSHAKE, Ack: true}); err != nil {
			return
		}

		go func() {
			for tid := range answers {
				if err := enc.Encode(&message{Type: minitunnel.DATA, Ack: true, TID: tid}); err != nil {
					return
				}
			}
		}()

		for {
			var m message
			if err := dec.Decode(&m); err != nil {
				return
			}
			if m.Type == minitunnel.FORWARD {
				forward <- m.TID
			}
		}
	}()

	tunnel, err := minitunnel.Dial(host)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}

	return tunnel, answers
}

// nextForward returns the TID of the next FORWARD message that the miniccc end of
// a newHeldTunnel gets.
func nextForward(t *testing.T, forward <-chan int) int {
	t.Helper()

	select {
	case tid := <-forward:
		return tid
	case <-time.After(5 * time.Second):
		t.Fatal("client did not get the FORWARD message")
		return 0
	}
}

func TestReverseSkipsClientWithPendingRequest(t *testing.T) {
	forward := make(chan int, 1)
	tunnel, answers := newHeldTunnel(t, forward)
	s := &Server{clients: map[string]*client{"held": {Client: &Client{UUID: "held"}, tunnel: tunnel}}}

	errs := make(chan error, 1)
	go func() {
		errs <- s.Reverse(nil, 4444, "127.0.0.1", 80)
	}()
	tid := nextForward(t, forward)

	err := s.Reverse(nil, 4445, "127.0.0.1", 81)
	if err == nil || err.Error() != "held: a reverse request is already pending" {
		t.Fatalf("second Reverse error = %v, want a pending request for client held", err)
	}
	select {
	case <-forward:
		t.Fatal("client got a FORWARD message while a request was pending")
	default:
	}

	answers <- tid
	if err := <-errs; err != nil {
		t.Fatalf("first Reverse: %v", err)
	}
}

// Bug: a client that did not answer in time kept its request pending, so each
// later Reverse skipped the client.
func TestReverseAfterTimeout(t *testing.T) {
	defer func(d time.Duration) { reverseTimeout = d }(reverseTimeout)
	reverseTimeout = 100 * time.Millisecond

	forward := make(chan int, 1)
	tunnel, answers := newHeldTunnel(t, forward)
	c := &client{Client: &Client{UUID: "held"}, tunnel: tunnel}
	s := &Server{clients: map[string]*client{"held": c}}

	err := s.Reverse(nil, 4444, "127.0.0.1", 80)
	if err == nil || !strings.HasPrefix(err.Error(), "held: no response from client") {
		t.Fatalf("first Reverse error = %v, want a timeout for client held", err)
	}
	late := nextForward(t, forward)

	reverseTimeout = time.Minute
	errs := make(chan error, 1)
	go func() {
		errs <- s.Reverse(nil, 4445, "127.0.0.1", 81)
	}()
	var tid int
	select {
	case tid = <-forward:
	case err := <-errs:
		t.Fatalf("second Reverse error = %v, want a new request", err)
	}

	// the late answer still counts, and it does not end the second request
	want := []minitunnel.ReverseTunnel{{Source: 4444, Host: "127.0.0.1", Dest: 80}}
	answers <- late
	polltest.Until(t, "the first tunnel is listed", func() bool {
		got, err := s.ListReverses("held")
		return err == nil && reflect.DeepEqual(got, want)
	})
	s.clientLock.Lock()
	pending := c.reversePending
	s.clientLock.Unlock()
	if !pending {
		t.Error("the late answer ended the second request")
	}

	answers <- tid
	if err := <-errs; err != nil {
		t.Fatalf("second Reverse: %v", err)
	}
	want = append(want, minitunnel.ReverseTunnel{Source: 4445, Host: "127.0.0.1", Dest: 81})
	if got, err := s.ListReverses("held"); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("ListReverses(held) = %v, %v, want %v", got, err, want)
	}
}

type fakeVM struct {
	uuid string
	name string
	tags map[string]string
}

func (vm *fakeVM) GetNamespace() string { return "" }
func (vm *fakeVM) GetUUID() string      { return vm.uuid }
func (vm *fakeVM) SetCCActive(bool)     {}
func (vm *fakeVM) SetTag(k, v string)   { vm.tags[k] = v }

func (vm *fakeVM) GetTags() map[string]string {
	res := map[string]string{}
	for k, v := range vm.tags {
		res[k] = v
	}
	return res
}

func (vm *fakeVM) Info(k string) (string, error) {
	if k == "name" {
		return vm.name, nil
	}
	return "", fmt.Errorf("invalid info field: %v", k)
}

func TestReverseMatchesVMNameAndTags(t *testing.T) {
	dst, served := serveOnce(t)

	s := &Server{
		UseVMs: true,
		clients: map[string]*client{
			"named":  {Client: &Client{UUID: "named"}, tunnel: newTestTunnel(t)},
			"tagged": {Client: &Client{UUID: "tagged"}},
			// only the guest reports this tag, and the VM tags replace it
			"other":        {Client: &Client{UUID: "other", Tags: map[string]string{"role": "web"}}},
			"unregistered": {Client: &Client{UUID: "unregistered"}},
		},
		vms: map[string]VM{
			"named":  &fakeVM{uuid: "named", name: "server", tags: map[string]string{}},
			"tagged": &fakeVM{uuid: "tagged", name: "web", tags: map[string]string{"role": "web"}},
			"other":  &fakeVM{uuid: "other", name: "client", tags: map[string]string{}},
		},
	}

	src := freePort(t)

	if err := s.Reverse(&Filter{Tags: map[string]string{"name": "server"}}, src, "127.0.0.1", dst); err != nil {
		t.Fatalf("Reverse with name=server: %v", err)
	}

	checkReverse(t, src, served)

	err := s.Reverse(&Filter{Tags: map[string]string{"role": "web"}}, freePort(t), "127.0.0.1", 80)
	if err == nil || err.Error() != "tagged: tunnel has not been initialized" {
		t.Fatalf("Reverse with role=web error = %v, want an error for client tagged only", err)
	}
}

func TestForwardListClose(t *testing.T) {
	dst, served := serveOnce(t)
	src := freePort(t)

	s := &Server{clients: map[string]*client{
		"guest": {Client: &Client{UUID: "guest"}, tunnel: newTestTunnel(t)},
	}}

	if err := s.Forward("guest", src, "127.0.0.1", dst); err != nil {
		t.Fatalf("Forward: %v", err)
	}

	// Forward returns before the forward is in the list
	var forwards map[int]string
	polltest.Until(t, "the forward is in the list", func() bool {
		var err error
		if forwards, err = s.ListForwards("guest"); err != nil {
			t.Fatalf("ListForwards: %v", err)
		}
		return len(forwards) > 0
	})

	var id int
	for id = range forwards {
	}
	if want := fmt.Sprintf("%d:127.0.0.1:%d", src, dst); len(forwards) != 1 || forwards[id] != want {
		t.Fatalf("ListForwards = %v, want only %v", forwards, want)
	}

	checkReverse(t, src, served)

	if err := s.CloseForward("guest", id); err != nil {
		t.Fatalf("CloseForward: %v", err)
	}
	if got, err := s.ListForwards("guest"); err != nil || len(got) != 0 {
		t.Errorf("ListForwards after the close = %v, %v; want none", got, err)
	}
	if conn, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", src)); err == nil {
		conn.Close()
		t.Error("the closed forward still listens")
	}
	if err := s.CloseForward("guest", id); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("second CloseForward error = %v, want not found", err)
	}
}

func TestForwardErrors(t *testing.T) {
	s := &Server{clients: map[string]*client{"no-tunnel": {Client: &Client{UUID: "no-tunnel"}}}}

	for uuid, want := range map[string]string{
		"missing":   "no such client: missing",
		"no-tunnel": "tunnel has not been initialized for no-tunnel",
	} {
		_, listErr := s.ListForwards(uuid)

		for call, err := range map[string]error{
			"Forward":      s.Forward(uuid, 0, "127.0.0.1", 80),
			"ListForwards": listErr,
			"CloseForward": s.CloseForward(uuid, 1),
		} {
			if err == nil || err.Error() != want {
				t.Errorf("%v(%v) error = %v, want %v", call, uuid, err, want)
			}
		}
	}
}

func TestTrunkLogsReadError(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want int
	}{
		{errors.New("disk on fire"), 1},
		{io.EOF, 0},
		{io.ErrClosedPipe, 0},
	} {
		t.Run(tc.err.Error(), func(t *testing.T) {
			warnings := captureWarnings(t)

			Trunk(io.NopCloser(iotest.ErrReader(tc.err)), "guest", func(*Message) error {
				t.Error("Trunk sent a message without data")
				return nil
			})

			got := warnings()
			if len(got) != tc.want {
				t.Fatalf("log = %q, want %d lines", got, tc.want)
			}
			if tc.want == 1 && !strings.Contains(got[0], "trunk failed for guest: disk on fire") {
				t.Errorf("log = %q, want the client and the error", got)
			}
		})
	}
}
