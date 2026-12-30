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
	"reflect"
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

	// claim is the UUID in the handshake: the -uuid flag or the guest's own
	// UUID. It is empty on a host-bound channel, so that the host sets the
	// UUID of the VM that the channel is bound to on every connection.
	claim string

	Processes map[int]*Process

	lastHeartbeat time.Time

	writeMu sync.Mutex

	conn io.ReadWriteCloser
	enc  *gob.Encoder
	// wconn is the connection that enc writes to, guarded by writeMu
	wconn io.ReadWriteCloser
	// greeted is false until the handshake went out on a new connection,
	// guarded by writeMu
	greeted bool
	dec     *gob.Decoder
}

// session holds what belongs to one server connection. A handler of a lost
// connection keeps its own session, so it cannot send on the next connection
// or take its commands and file chunks.
type session struct {
	done chan struct{} // closed when the connection is lost
	once sync.Once

	conn io.Closer // the connection, closed to give up a transfer

	files chan *ron.Message

	// uuid is the UUID of the client on this connection, guarded by
	// client.Lock. It is empty before the ack of the handshake.
	uuid string

	// mu guards pending. pending holds the commands that did not start, in
	// order. queue signals ready when it adds one.
	//
	// ponytail: pending has no limit, so that mux never waits for the
	// command handler. The server decides how many commands come.
	mu      sync.Mutex
	pending []queued
	ready   chan struct{}

	// kills is closed when every kill that mux dispatched so far ended, or
	// nil. Only mux uses it, and resetClient after mux called it.
	kills chan struct{}

	// resent holds the commands without Once that this session took from the
	// last one. The server sends them again in the first command message of
	// a new connection, and dispatch drops that copy. Only mux uses it.
	resent map[int]*ron.Command

	// prev is the session before s whose command handler can still run. The
	// handler of s waits for it, so the commands keep their order.
	prev *session
	// started is true once mux started the command handler of s. idle is
	// closed when that handler and the handlers before it have stopped.
	started bool
	idle    chan struct{}
}

// queued is a command that waits to run.
type queued struct {
	cmd *ron.Command
	// after is closed when the kills dispatched before the command ended,
	// or nil
	after chan struct{}
}

func newSession(conn io.Closer) *session {
	return &session{
		done:  make(chan struct{}),
		conn:  conn,
		files: make(chan *ron.Message, 1024),
		ready: make(chan struct{}, 1),
		idle:  make(chan struct{}),
	}
}

// queue adds commands to the commands that wait to run. It never blocks, so
// mux can always read the next message, such as a kill or a lost connection.
func (s *session) queue(commands ...queued) {
	s.mu.Lock()
	s.pending = append(s.pending, commands...)
	s.mu.Unlock()

	select {
	case s.ready <- struct{}{}:
	default:
	}
}

// next takes the first command that waits to run, after the kills before it
// ended. It takes none once the session ended, also while it waits for the
// kills, so a command that did not start stays for the next session. Only the
// command handler takes commands, so the first command stays the same while
// next waits.
func (s *session) next() (queued, bool) {
	s.mu.Lock()
	if s.ended() || len(s.pending) == 0 {
		s.mu.Unlock()
		return queued{}, false
	}
	q := s.pending[0]
	s.mu.Unlock()

	if q.after != nil {
		select {
		case <-q.after:
		case <-s.done:
			return queued{}, false
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	// takeCommands moves the queue only after the session ended
	if s.ended() {
		return queued{}, false
	}

	s.pending[0] = queued{} // let the command go once it ran
	s.pending = s.pending[1:]

	return q, true
}

// ended reports whether the session ended.
func (s *session) ended() bool {
	select {
	case <-s.done:
		return true
	default:
		return false
	}
}

// startHandler starts the command handler of s. mux calls it once the server
// acknowledged the handshake.
func (s *session) startHandler() {
	if s.started {
		return
	}
	s.started = true

	go func() {
		defer close(s.idle)
		commandHandler(s)
	}()
}

// takeCommands moves the commands that did not start on old to s, in order.
// The handler of old takes no command after old ended. If the handler of old
// still runs a command, the handler of s waits for it.
//
// The server sends every command without Once again on a new connection.
// The copy that it sends is dropped, see resent. The server does not send a
// Once command again, so before this, a Once command that waited was lost.
func (s *session) takeCommands(old *session) {
	if old == nil {
		return
	}

	if old.started {
		s.prev = old
	} else {
		s.prev = old.prev
	}
	s.kills = old.kills

	old.mu.Lock()
	taken := old.pending
	old.pending = nil
	old.mu.Unlock()

	// a command of old that old took from the session before it can still
	// wait for the copy that the server sends again
	s.resent = old.resent
	for _, q := range taken {
		if !q.cmd.Once {
			if s.resent == nil {
				s.resent = make(map[int]*ron.Command)
			}
			s.resent[q.cmd.ID] = q.cmd
		}
	}

	s.queue(taken...)
}

// forget drops the commands that did not start.
func (s *session) forget() {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.pending = nil
	s.resent = nil
}

// resentCopies returns the IDs of the commands that are copies of the
// commands in s.resent. The server sends the commands that it sends again in
// the first command message on a new connection, so resentCopies forgets
// s.resent after that.
func (s *session) resentCopies(commands map[int]*ron.Command) map[int]bool {
	copies := map[int]bool{}
	for id, c := range commands {
		if r := s.resent[id]; r != nil && sameCommand(r, c) {
			copies[id] = true
		}
	}

	s.resent = nil

	return copies
}

// sameCommand reports whether a and b are copies of the same command. It
// compares all fields but the ones that the server changes when it sends a
// command and the filter, which the client does not read. After cc clear
// commands, the server gives IDs again from 1, so a new command can have the
// ID and the content of an old one. Its Serial is new. An older server sends
// no serial, so then only the content tells them apart.
func sameCommand(a, b *ron.Command) bool {
	x, y := *a, *b
	x.CheckedIn, y.CheckedIn = nil, nil
	x.Issued, y.Issued = 0, 0
	x.Filter, y.Filter = nil, nil

	return reflect.DeepEqual(&x, &y)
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
	client.Lock()
	defer client.Unlock()

	client.claim = resolveClientUUID(*f_uuid, getUUID)
	client.UUID = client.claim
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

// ackHandshake returns the client UUID after the server acknowledged the
// handshake. A client that claimed no UUID takes the one in the ack. That UUID
// can change between connections, for example when a VM snapshot is restored
// into another VM. The queued state then belongs to the other VM: the commands
// of this one can have the same IDs. ackHandshake drops that state.
func ackHandshake(ack *ron.Client, s *session) string {
	client.Lock()
	defer client.Unlock()

	if client.claim == "" && ack != nil && ack.UUID != "" && ack.UUID != client.UUID {
		if client.UUID == "" {
			log.Debug("adopted host-bound UUID: %v", ack.UUID)
		} else {
			log.Info("cc channel now bound to %v", ack.UUID)

			client.Responses = nil
			clear(client.Tags)
			s.forget()
		}
		client.UUID = ack.UUID
	}
	s.uuid = client.UUID

	return client.UUID
}

// clientUUID returns the client UUID.
func clientUUID() string {
	client.Lock()
	defer client.Unlock()

	return client.UUID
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
	client.greeted = true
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
	client.greeted = false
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

	// The server reads the first message of a connection as the handshake and
	// rejects the connection if it is another message, such as the pipe output
	// of a command that still runs.
	if !client.greeted && m.Type != ron.MESSAGE_CLIENT {
		return errNotConnected
	}

	err := client.enc.Encode(m)
	client.greeted = client.greeted || err == nil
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
// response will be queued until the next heartbeat. s is the session that ran
// the command. If the client has another UUID now, the response is dropped.
func appendResponse(r *ron.Response, s *session) {
	log.Debug("response: %v", r.ID)

	client.Lock()
	defer client.Unlock()

	if s.uuid != "" && s.uuid != client.UUID {
		log.Info("dropped response %v: the command ran for %v", r.ID, s.uuid)
		return
	}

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
