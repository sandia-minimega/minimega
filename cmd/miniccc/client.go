// Copyright 2015-2023 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"encoding/gob"
	"errors"
	"io"
	"net"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/ron"
	"github.com/sandia-minimega/minimega/v2/internal/version"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

var errNotConnected = errors.New("not connected to server")

var client struct {
	ron.Client // embed
	sync.Mutex // embed

	Processes map[int]*Process

	lastHeartbeat time.Time

	writeMu sync.Mutex

	conn io.ReadWriteCloser
	enc  *gob.Encoder
	// wconn is the connection that enc writes to, guarded by writeMu
	wconn io.ReadWriteCloser
	dec   *gob.Decoder
}

// session holds what belongs to one server connection. A handler of a lost
// connection keeps its own session, so it cannot send on the next connection
// or take its commands and file chunks.
type session struct {
	done chan struct{} // closed when the connection is lost
	once sync.Once

	conn io.Closer // the connection, closed to give up a transfer

	commands chan map[int]*ron.Command
	files    chan *ron.Message
}

func newSession(conn io.Closer) *session {
	return &session{
		done:     make(chan struct{}),
		conn:     conn,
		commands: make(chan map[int]*ron.Command, 1024),
		files:    make(chan *ron.Message, 1024),
	}
}

// close ends the session. It is safe to call more than once.
func (s *session) close() {
	s.once.Do(func() { close(s.done) })
}

// send writes m to the connection of this session. It fails once the session
// is over, so it never writes to a later connection.
func (s *session) send(m *ron.Message) error {
	return sendOn(s.done, m)
}

// drop gives up a transfer that the server may still send. It ends the
// session and closes the connection, so the chunks cannot reach a later
// request. Then it empties the queue, so mux cannot block on a send to it.
func (s *session) drop() {
	s.close()
	if s.conn != nil {
		s.conn.Close()
	}
	s.drain()
}

// drain drops the file chunks that wait in the queue.
func (s *session) drain() {
	for {
		select {
		case <-s.files:
		default:
			return
		}
	}
}

type Process struct {
	PID     int
	Command []string
	process *os.Process
}

func NewClient() {
	client.UUID = resolveClientUUID(*f_uuid, getUUID)
	client.Arch = runtime.GOARCH
	client.OS = runtime.GOOS
	client.Version = version.Revision

	client.Processes = make(map[int]*Process)
	client.Tags = make(map[string]string)
}

func resolveClientUUID(configured string, discover func() string) string {
	if uuid := strings.ToLower(strings.TrimSpace(configured)); uuid != "" {
		return uuid
	}

	return discover()
}

// writeTimeout is the time limit to write one piece of a message to the
// server. writePiece is the size of a piece.
var writeTimeout = 30 * time.Second

const writePiece = 64 << 10

// deadlineConn is a connection that has write deadlines.
type deadlineConn interface {
	io.Writer
	SetWriteDeadline(time.Time) error
}

// progressWriter writes to the server in pieces, each with its own time
// limit. A large message on a slow link is then not a timeout while the
// server still reads.
type progressWriter struct{ conn deadlineConn }

func (w progressWriter) Write(p []byte) (int, error) {
	var sent int

	for len(p) > 0 {
		w.conn.SetWriteDeadline(time.Now().Add(writeTimeout))

		n, err := w.conn.Write(p[:min(len(p), writePiece)])
		sent += n
		if err != nil {
			return sent, err
		}
		p = p[n:]
	}

	return sent, nil
}

// setEncoder swaps the encoder used by sendMessage. nil means disconnected.
func setEncoder(enc *gob.Encoder) {
	client.writeMu.Lock()
	defer client.writeMu.Unlock()

	client.enc = enc
	client.wconn = nil
}

// setWriter makes sendMessage write to conn. If conn has write deadlines,
// the writes have a time limit.
func setWriter(conn io.ReadWriteCloser) {
	client.writeMu.Lock()
	defer client.writeMu.Unlock()

	var w io.Writer = conn
	if dc, ok := conn.(deadlineConn); ok {
		w = progressWriter{dc}
	}

	client.enc = gob.NewEncoder(w)
	client.wconn = conn
}

func sendMessage(m *ron.Message) error {
	return sendOn(nil, m)
}

// sendOn is sendMessage for the connection that done belongs to. It fails if
// done is closed. A nil done never closes. resetClient closes done before it
// installs the next writer, so a closed done and the write lock together mean
// that the writer is still the one of that connection.
func sendOn(done <-chan struct{}, m *ron.Message) error {
	client.writeMu.Lock()
	defer client.writeMu.Unlock()

	select {
	case <-done:
		return errNotConnected
	default:
	}

	if client.enc == nil {
		return errNotConnected
	}

	err := client.enc.Encode(m)
	if client.wconn != nil && errors.Is(err, os.ErrDeadlineExceeded) {
		// The server did not read for writeTimeout. Part of the message can
		// be on the wire, so the connection is of no use. Close it, and mux
		// sees the lost connection and connects again.
		log.Error("server did not read for %v: closing connection", writeTimeout)
		client.wconn.Close()
	}

	return err
}

// appendResponse allows a client to post a *Response to a given command. The
// response will be queued until the next heartbeat.
func appendResponse(r *ron.Response) {
	log.Debug("response: %v", r.ID)

	client.Lock()
	defer client.Unlock()

	client.LastCommandID = r.ID
	client.Responses = append(client.Responses, r)
}

func addTag(k, v string) {
	log.Debug("tag: %v %v", k, v)

	client.Lock()
	defer client.Unlock()

	client.Tags[k] = v
}

// updateNetworkInfo updates the hostname, IPs, and MACs for the client.
// Assumes that the client lock is held.
func updateNetworkInfo() {
	hostname, err := os.Hostname()
	if err != nil {
		log.Error("unable to get hostname: %v", err)
	}

	client.Hostname = hostname
	client.IPs = nil
	client.MACs = nil

	nics, err := net.Interfaces()
	if err != nil {
		log.Error("unable to get interfaces: %v", err)
	}

	for _, nic := range nics {
		if nic.HardwareAddr.String() == "" {
			// skip localhost and other weird interfaces
			continue
		}

		log.Debug("found mac: %v", nic.HardwareAddr)
		client.MACs = append(client.MACs, nic.HardwareAddr.String())

		addrs, err := nic.Addrs()
		if err != nil {
			log.Error("unable to get addrs for %v: %v", nic.HardwareAddr, err)
		}

		for _, addr := range addrs {
			switch addr := addr.(type) {
			case *net.IPNet:
				client.IPs = append(client.IPs, addr.IP.String())
			default:
				log.Debug("unknown network type: %v", addr)
			}
		}
	}
}
