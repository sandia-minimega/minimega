// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package harness

import (
	"encoding/gob"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/minitunnel"
)

// RonType is the type of a message between a ron server and a client.
type RonType int

// The message types that a RonPeer uses, with the values of internal/ron.
const (
	RonClientMessage RonType = 1
	ronTunnelMessage RonType = 2
	RonFileMessage   RonType = 3
)

// ronMessage, ronClient and ronFile have the fields that a RonPeer uses of
// the Message, Client and File of internal/ron. gob matches the fields by
// name. The harness does not import internal/ron, because that package needs
// the generated internal/version package to compile.
type ronMessage struct {
	Type    RonType
	UUID    string
	Error   string
	Client  *ronClient
	File    *ronFile
	Tunnel  []byte
	Version string
}

type ronClient struct {
	UUID     string
	Arch     string
	OS       string
	Hostname string
	Tags     map[string]string
}

type ronFile struct {
	ID     int
	Name   string
	Perm   os.FileMode
	Data   []byte
	Offset int64
	EOF    bool
}

// RonPeer is a client of a ron server (the server of "cc") that does not run
// miniccc. A guest is not trusted, so tests use a RonPeer to send the server
// values that miniccc never sends, and to see how the server answers.
type RonPeer struct {
	conn net.Conn
	dec  *gob.Decoder

	// sendMu serializes the messages to the server
	sendMu sync.Mutex
	enc    *gob.Encoder

	// files gets each file message from the server
	files chan *ronMessage

	// closed is closed when the server closes the connection
	closed chan struct{}

	// tunMu serializes the calls of TunnelConnect
	tunMu    sync.Mutex
	tun      *tunnelStream
	tunReady bool
	tid      int
}

// tunnelMessage has the fields of the messages that the ends of a minitunnel
// exchange.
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

// tunnelStream is one end of the gob stream of a minitunnel. ron carries the
// stream in tunnel messages.
type tunnelStream struct {
	in  *byteQueue
	enc *gob.Encoder
	dec *gob.Decoder
}

// newTunnelStream returns a stream that sends its bytes with send. The caller
// writes the bytes that it receives to in.
func newTunnelStream(send func([]byte) error) *tunnelStream {
	in := newByteQueue()

	return &tunnelStream{
		in:  in,
		enc: gob.NewEncoder(writerFunc(send)),
		dec: gob.NewDecoder(in),
	}
}

type writerFunc func([]byte) error

func (f writerFunc) Write(b []byte) (int, error) {
	if err := f(b); err != nil {
		return 0, err
	}
	return len(b), nil
}

// byteQueue is a stream of bytes with a reader that does not block the
// writer.
type byteQueue struct {
	ch   chan []byte
	buf  []byte
	done chan struct{}
	once sync.Once

	// deadline is the time that Read stops waiting, if it is not zero
	deadline time.Time
}

func newByteQueue() *byteQueue {
	return &byteQueue{ch: make(chan []byte, 1024), done: make(chan struct{})}
}

// Write adds a copy of b to the queue.
func (q *byteQueue) Write(b []byte) {
	select {
	case q.ch <- append([]byte(nil), b...):
	case <-q.done:
	}
}

// Close makes Read return io.EOF after the bytes that are in the queue.
func (q *byteQueue) Close() {
	q.once.Do(func() { close(q.done) })
}

func (q *byteQueue) Read(b []byte) (int, error) {
	if len(q.buf) == 0 {
		var timeout <-chan time.Time
		if !q.deadline.IsZero() {
			timer := time.NewTimer(time.Until(q.deadline))
			defer timer.Stop()
			timeout = timer.C
		}

		select {
		case q.buf = <-q.ch:
		default:
			select {
			case q.buf = <-q.ch:
			case <-q.done:
				return 0, io.EOF
			case <-timeout:
				return 0, os.ErrDeadlineExceeded
			}
		}
	}

	n := copy(b, q.buf)
	q.buf = q.buf[n:]

	return n, nil
}

// DialRonPeer connects to the ron server at addr (host:port, see "cc listen")
// and does the handshake of a client with the given UUID. The server accepts
// the UUID of a VM that it knows and that has no connected client.
func DialRonPeer(addr, uuid string) (*RonPeer, error) {
	conn, err := net.DialTimeout("tcp", addr, 10*time.Second)
	if err != nil {
		return nil, err
	}

	p := newRonPeer(conn)

	if err := p.handshake(uuid); err != nil {
		conn.Close()
		return nil, fmt.Errorf("ron handshake as %q: %w", uuid, err)
	}

	go p.read()

	return p, nil
}

func newRonPeer(conn net.Conn) *RonPeer {
	p := &RonPeer{
		conn:   conn,
		dec:    gob.NewDecoder(conn),
		enc:    gob.NewEncoder(conn),
		files:  make(chan *ronMessage, 1024),
		closed: make(chan struct{}),
	}

	p.tun = newTunnelStream(func(b []byte) error {
		return p.send(&ronMessage{Type: ronTunnelMessage, Tunnel: b})
	})

	return p
}

func (p *RonPeer) handshake(uuid string) error {
	p.conn.SetDeadline(time.Now().Add(10 * time.Second))
	defer p.conn.SetDeadline(time.Time{})

	if _, err := io.WriteString(p.conn, "RON"); err != nil {
		return err
	}

	var magic [3]byte
	if _, err := io.ReadFull(p.conn, magic[:]); err != nil {
		return err
	} else if string(magic[:]) != "RON" {
		return fmt.Errorf("magic bytes from the server = %q", magic)
	}

	m := &ronMessage{
		Type:    RonClientMessage,
		UUID:    uuid,
		Client:  &ronClient{UUID: uuid, Hostname: "ron-peer", OS: "linux", Arch: "amd64"},
		Version: "v1",
	}
	if err := p.enc.Encode(m); err != nil {
		return err
	}

	// the server answers a handshake that it accepts, and closes the
	// connection if it does not
	var reply ronMessage
	if err := p.dec.Decode(&reply); err != nil {
		return fmt.Errorf("no answer from the server: %w", err)
	}

	return nil
}

// read handles the messages from the server until the connection closes.
func (p *RonPeer) read() {
	defer close(p.closed)
	defer p.tun.in.Close()

	for {
		m := new(ronMessage)
		if err := p.dec.Decode(m); err != nil {
			return
		}

		switch m.Type {
		case RonFileMessage:
			p.files <- m
		case ronTunnelMessage:
			p.tun.in.Write(m.Tunnel)
		}
	}
}

// Close closes the connection to the server.
func (p *RonPeer) Close() {
	p.conn.Close()
}

// WaitClosed waits until the server closes the connection. It returns false
// if the connection is open after the timeout.
func (p *RonPeer) WaitClosed(timeout time.Duration) bool {
	select {
	case <-p.closed:
		return true
	case <-time.After(timeout):
		return false
	}
}

func (p *RonPeer) send(m *ronMessage) error {
	p.sendMu.Lock()
	defer p.sendMu.Unlock()

	p.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))

	return p.enc.Encode(m)
}

// SendWithoutPayload sends a message of the given type that has no client and
// no file, which miniccc never does.
func (p *RonPeer) SendWithoutPayload(t RonType) error {
	return p.send(&ronMessage{Type: t, Version: "v1"})
}

// Heartbeat reports the state of a client to the server, as miniccc does each
// few seconds, with tags to set on the VM of the client. uuid can be different
// from the UUID of the handshake.
func (p *RonPeer) Heartbeat(uuid string, tags map[string]string) error {
	return p.send(&ronMessage{
		Type:    RonClientMessage,
		UUID:    uuid,
		Client:  &ronClient{UUID: uuid, Hostname: "ron-peer", OS: "linux", Arch: "amd64", Tags: tags},
		Version: "v1",
	})
}

// SendFile sends a file to the server, as miniccc does for "cc recv". id is
// the ID of the command that the file is for.
func (p *RonPeer) SendFile(id int, name string, data []byte) error {
	return p.send(&ronMessage{
		Type: RonFileMessage,
		File: &ronFile{ID: id, Name: name, Perm: 0644, Data: data, EOF: true},
	})
}

// RequestFile asks the server for a file, as miniccc does for "cc send". It
// returns the content of the file, or the error that the server reported.
func (p *RonPeer) RequestFile(name string, timeout time.Duration) ([]byte, error) {
	if err := p.send(&ronMessage{Type: RonFileMessage, File: &ronFile{Name: name}}); err != nil {
		return nil, err
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	var data []byte

	for {
		select {
		case m := <-p.files:
			if m.Error != "" {
				return nil, errors.New(m.Error)
			}
			if m.File == nil {
				return nil, errors.New("file message from the server has no file")
			}

			data = append(data, m.File.Data...)
			if m.File.EOF {
				return data, nil
			}
		case <-p.closed:
			return nil, errors.New("server closed the connection")
		case <-timer.C:
			return nil, fmt.Errorf("no answer to the request for %v after %v", name, timeout)
		}
	}
}

// TunnelConnect asks the tunnel end of the server to connect to host and port,
// which only the server can reach, and sends payload on that connection. A
// server asks for such a connection of the client for "cc tunnel"; a client
// can ask only for the destination of a "cc rtunnel". TunnelConnect returns
// the first data from the destination, or an error that starts with "tunnel
// closed" when the server refused or could not connect.
func (p *RonPeer) TunnelConnect(host string, port int, payload []byte, timeout time.Duration) ([]byte, error) {
	p.tunMu.Lock()
	defer p.tunMu.Unlock()

	p.tun.in.deadline = time.Now().Add(timeout)

	if !p.tunReady {
		// the server starts the tunnel when the client connects
		var m tunnelMessage
		if err := p.tun.dec.Decode(&m); err != nil {
			return nil, fmt.Errorf("tunnel handshake: %w", err)
		} else if m.Type != minitunnel.HANDSHAKE {
			return nil, fmt.Errorf("tunnel handshake: message type = %v", m.Type)
		}
		if err := p.tun.enc.Encode(&tunnelMessage{Type: minitunnel.HANDSHAKE, Ack: true}); err != nil {
			return nil, fmt.Errorf("tunnel handshake: %w", err)
		}

		p.tunReady = true
	}

	p.tid++
	tid := p.tid

	for _, m := range []*tunnelMessage{
		{Type: minitunnel.CONNECT, TID: tid, Host: host, Port: port},
		{Type: minitunnel.DATA, TID: tid, Data: payload},
	} {
		if err := p.tun.enc.Encode(m); err != nil {
			return nil, err
		}
	}

	for {
		var m tunnelMessage
		if err := p.tun.dec.Decode(&m); err != nil {
			return nil, fmt.Errorf("no answer to the tunnel request for %v:%v: %w", host, port, err)
		}
		if m.TID != tid {
			continue
		}

		switch m.Type {
		case minitunnel.CLOSED:
			return nil, fmt.Errorf("tunnel closed: %v", m.Error)
		case minitunnel.DATA:
			return m.Data, nil
		}
	}
}
