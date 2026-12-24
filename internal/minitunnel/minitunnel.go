// Copyright 2015-2023 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package minitunnel

import (
	"encoding/gob"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"strings"
	"sync"
	"sync/atomic"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

const BufferSize = 32768

// tunnel message types
const (
	HANDSHAKE = iota
	CONNECT
	CLOSED
	DATA
	FORWARD
)

type Tunnel struct {
	transport io.ReadWriteCloser // underlying transport

	enc   *gob.Encoder
	dec   *gob.Decoder
	quit  chan bool // tell the message pump to quit
	chans chans

	remotes  atomic.Int64 // connections that the peer asked for
	lastFID  atomic.Int64 // last forward ID, IDs start at 1
	forwards map[int]*forward

	// dialed is true for the end that called Dial. Only that end can ask for
	// tunnels, so it does not open tunnels that the remote end asks for.
	dialed bool

	// reverses that the remote end acknowledged, protected by reverseLock
	reverses []ReverseTunnel
	// requested are the reverses that this end asked for and that did not
	// fail, protected by reverseLock
	requested   []ReverseTunnel
	reverseLock sync.Mutex

	sendLock sync.Mutex
}

type tunnelMessage struct {
	Type   int
	Ack    bool
	TID    int
	Source int
	Host   string
	Port   int
	Error  string
	Data   []byte
}

func init() {
	gob.Register(tunnelMessage{})
}

// Listen for an incoming Tunnel connection. Only one tunnel connection is
// permitted. ListenAndServe will block indefinitely until an error occurs.
func ListenAndServe(transport io.ReadWriteCloser) error {
	enc := gob.NewEncoder(transport)
	dec := gob.NewDecoder(transport)

	// wait for an incoming handshake
	var handshake tunnelMessage
	err := dec.Decode(&handshake)
	if err != nil {
		return err
	}
	if handshake.Type != HANDSHAKE {
		return fmt.Errorf("did not receive handshake: %v", handshake)
	}

	// ack the handshake
	resp := &tunnelMessage{
		Type: HANDSHAKE,
		Ack:  true,
	}
	err = enc.Encode(&resp)
	if err != nil {
		return err
	}

	t := &Tunnel{
		transport: transport,

		enc:   enc,
		dec:   dec,
		quit:  make(chan bool),
		chans: makeChans(),

		forwards: make(map[int]*forward),
	}

	go t.mux()
	return nil
}

// Dial a listening minitunnel. Only one tunnel connection is permitted per
// transport. The remote end is not trusted: the returned Tunnel connects for
// the remote end only to the destination of a Reverse call, and does not
// listen on a port for the remote end.
func Dial(transport io.ReadWriteCloser) (*Tunnel, error) {
	t := &Tunnel{
		transport: transport,
		dialed:    true,

		enc:   gob.NewEncoder(transport),
		dec:   gob.NewDecoder(transport),
		quit:  make(chan bool),
		chans: makeChans(),

		forwards: make(map[int]*forward),
	}

	handshake := &tunnelMessage{
		Type: HANDSHAKE,
	}

	err := t.enc.Encode(handshake)
	if err != nil {
		return nil, err
	}

	err = t.dec.Decode(handshake)
	if err != nil {
		return nil, err
	}

	if !handshake.Ack {
		return nil, fmt.Errorf("did not receive handshake ack: %v", handshake)
	}

	// start the message mux
	go t.mux()

	return t, nil
}

// Forward a local port to a remote host and destination port
func (t *Tunnel) Forward(source int, host string, dest int) error {
	log.Info("forward %v -> %v:%v", source, host, dest)

	// start a goroutine that listens on the source port, and on every
	// accept, opens a new tunnel over the transport.
	ln, err := net.Listen("tcp", fmt.Sprintf(":%v", source))
	if err != nil {
		return err
	}

	go t.forward(ln, source, host, dest)
	return nil
}

// Create a reverse forwarded port from a source port on the remote end,
// destination host, and destination port on the local end.
func (t *Tunnel) Reverse(source int, host string, dest int) (err error) {
	// the remote end can connect before this end handles its ACK, so allow
	// the destination before the request is sent
	r := ReverseTunnel{Source: source, Host: host, Dest: dest}
	t.requestReverse(r)
	defer func() {
		if err != nil {
			t.cancelReverse(r)
		}
	}()

	// create a temporary TID registration in order to get an ACK back
	TID := rand.Int()
	in := t.chans.add(TID)
	defer t.chans.remove(TID, in)

	// send a message to invoke Forward() on the remote side
	m := &tunnelMessage{
		Type:   FORWARD,
		TID:    TID,
		Source: source,
		Host:   host,
		Port:   dest,
	}
	if err := t.sendMessage(m); err != nil {
		return err
	}

	m = <-in
	if m == nil {
		return errors.New("tunnel terminating")
	} else if m.Error != "" {
		return errors.New(m.Error)
	}

	t.addReverse(r)

	return nil
}

// listen on source port and start new remote connections for every Accept()
func (t *Tunnel) forward(ln net.Listener, source int, host string, dest int) {
	f := t.newForward(ln, source, host, dest)

	t.sendLock.Lock()
	t.forwards[f.fid] = f
	t.sendLock.Unlock()

	go func() {
		<-t.quit
		f.close()

		t.sendLock.Lock()
		delete(t.forwards, f.fid)
		t.sendLock.Unlock()
	}()

	for {
		conn, err := ln.Accept()
		if err != nil {
			if !strings.Contains(err.Error(), "use of closed network connection") {
				log.Errorln(err)
			}

			return
		}

		if f.addConnection(conn) {
			go t.createTunnel(conn, host, dest)
		}
	}
}

func (t *Tunnel) createTunnel(conn net.Conn, host string, dest int) {
	TID := rand.Int()
	in := t.chans.add(TID)

	log.Debug("create tunnel for %v:%v: %v", host, dest, TID)

	m := &tunnelMessage{
		Type: CONNECT,
		Host: host,
		Port: dest,
		TID:  TID,
	}

	if err := t.sendMessage(m); err != nil {
		log.Errorln(err)
		return
	}

	t.transfer(in, conn, TID)

	log.Debug("tunnel quit for %v:%v: %v", host, dest, TID)
}

func (t *Tunnel) transfer(in chan *tunnelMessage, conn net.Conn, TID int) {
	reg := t.chans.attach(TID, in, conn)
	if reg == nil {
		conn.Close()
		return
	}
	defer t.chans.remove(TID, in)

	if tcp, ok := conn.(*net.TCPConn); ok {
		tcp.SetWriteBuffer(writeBuffer)
	}

	// stops the writer when we return, remove() does not close in
	done := make(chan struct{})
	defer close(done)

	// begin forwarding until an error occurs
	go func() {
		defer conn.Close()

		for {
			var m *tunnelMessage
			var ok bool
			select {
			case m, ok = <-in:
			case <-done:
				// the reader is finished, but DATA queued before it may
				// still be buffered: deliver it, then stop on idle
				select {
				case m, ok = <-in:
				default:
					return
				}
			}
			if !ok {
				return
			}

			if m.Type == CLOSED {
				// the peer is done, with or without an error
				if m.Error != "" {
					log.Errorln(m.Error)
				}
				break
			}

			reg.took(m)
			if _, err := conn.Write(m.Data); err != nil {
				log.Errorln(err)
				conn.Close()

				m := &tunnelMessage{
					Type:  CLOSED,
					TID:   TID,
					Error: err.Error(),
				}
				if err := t.sendMessage(m); err != nil {
					log.Errorln(err)
				}
				return
			}
		}
	}()

	var n int
	var err error

	buf := make([]byte, BufferSize)

	for err == nil {
		n, err = conn.Read(buf)

		if err == nil {
			m := &tunnelMessage{
				Type: DATA,
				TID:  TID,
				Data: buf[:n],
			}

			err = t.sendMessage(m)
		}
	}

	// tell the peer we are done; a clean EOF has no error
	m := &tunnelMessage{
		Type: CLOSED,
		TID:  TID,
	}

	if err != io.EOF {
		if !strings.Contains(err.Error(), "use of closed network connection") {
			log.Errorln(err)
		}

		m.Error = err.Error()
	}

	if err := t.sendMessage(m); err != nil {
		log.Errorln(err)
	}
}
