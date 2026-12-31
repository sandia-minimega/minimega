// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package meshage

import (
	"encoding/gob"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// Class is the kind of traffic a message carries. A node has one link per
// class to each peer, so one kind of traffic never waits behind another.
type Class int

const (
	// Control carries the mesh state, commands, and small responses.
	Control Class = iota
	// Bulk carries files, VM launches, namespace capture packets, and large
	// responses.
	Bulk
	// Log carries forwarded log lines.
	Log

	numClasses
)

func (c Class) String() string {
	switch c {
	case Control:
		return "control"
	case Bulk:
		return "bulk"
	case Log:
		return "log"
	}

	return fmt.Sprintf("Class(%d)", int(c))
}

func (c Class) valid() bool {
	return c >= 0 && c < numClasses
}

const (
	// WINDOW is the most messages a link can have waiting for an ACK.
	WINDOW = 64

	// PROTOCOL is the version of the link handshake. Both peers must use the
	// same version.
	PROTOCOL = 2
)

const writeChunk = 64 << 10

// ackBurst is the most ACKs the writer sends ahead of a waiting message.
const ackBurst = WINDOW

var (
	errTimeout    = errors.New("timeout")
	errLinkClosed = errors.New("link closed")
	errRejected   = errors.New("peer rejected the link")
)

// hello is the first value that each side of a new connection sends.
type hello struct {
	Protocol  int
	Name      string
	Version   string
	MSA       time.Duration // MSA period, also the keepalive period of the links
	Solicited bool          // the acceptor is soliciting peers, or the dialer is answering a solicitation
	Class     Class         // set by the dialer
	Session   uint64        // set by the dialer, the same on all links to a peer
	Instance  uint64        // identifies the sender's process, new on every start
}

// accept ends the handshake. The acceptor sends it once it has added the
// link, or with Reject set if it refuses the link.
type accept struct {
	Reject string
}

// readHello decodes the peer's hello. A peer running an older meshage sends a
// string first, which gob cannot decode into a hello.
func readHello(dec *gob.Decoder) (hello, error) {
	var h hello
	if err := dec.Decode(&h); err != nil {
		if err != io.EOF && strings.Contains(err.Error(), "type mismatch") {
			err = fmt.Errorf("peer uses an older mesh protocol: %v", err)
		}
		return h, err
	}
	if h.Protocol != PROTOCOL {
		return h, fmt.Errorf("peer uses mesh protocol %d, want %d", h.Protocol, PROTOCOL)
	}
	if h.Name == "" {
		return h, errors.New("peer sent no name")
	}

	return h, nil
}

// deadlineWriter writes in chunks with a new write deadline for each one, so
// a large message only fails when the connection stalls. A write that times
// out partway through a chunk keeps going.
type deadlineWriter struct {
	conn    net.Conn
	timeout time.Duration
}

func (w *deadlineWriter) Write(p []byte) (int, error) {
	n := 0
	for n < len(p) {
		end := min(n+writeChunk, len(p))

		if err := w.conn.SetWriteDeadline(time.Now().Add(w.timeout)); err != nil {
			return n, err
		}

		m, err := w.conn.Write(p[n:end])
		n += m
		if err != nil && (m == 0 || !errors.Is(err, os.ErrDeadlineExceeded)) {
			return n, err
		}
	}

	return n, nil
}

// progressReader sets a new read deadline before each read, like
// deadlineWriter, and records when it last got data.
type progressReader struct {
	conn net.Conn

	// Set timeout before the first read.
	timeout func() time.Duration

	last atomic.Pointer[time.Time] // time of the last read that got data
}

func (r *progressReader) Read(p []byte) (int, error) {
	if err := r.conn.SetReadDeadline(time.Now().Add(r.timeout())); err != nil {
		return 0, err
	}

	n, err := r.conn.Read(p)
	if n > 0 {
		now := time.Now()
		r.last.Store(&now)
	}

	return n, err
}

func (r *progressReader) lastRead() time.Time {
	if t := r.last.Load(); t != nil {
		return *t
	}

	return time.Time{}
}

type pending struct {
	m     *Message
	errc  chan error
	timer *time.Timer
}

// link is one connection to a peer. Senders queue their messages and a writer
// goroutine encodes them, so up to WINDOW messages can be waiting for an ACK
// at once. The link's reader hands ACKs to the writer too, so it never blocks
// on a write. The owner of the link starts the writer after the handshake.
type link struct {
	class Class
	conn  net.Conn
	enc   *gob.Encoder
	dec   *gob.Decoder
	in    *progressReader // the reader of dec

	// how long a message can wait for its ACK while the link receives nothing
	timeout func() time.Duration

	// how long the link can be idle before the writer sends a keepalive
	keepalive func() time.Duration

	slots chan struct{} // one per message that a sender has queued
	out   chan *pending
	acks  chan uint64
	done  chan struct{}

	mu      sync.Mutex
	seq     uint64
	waiting map[uint64]*pending
	closing bool // set by close when it takes waiting
	err     error
	once    sync.Once

	// Hooks for tests.
	ackedHook   func()
	writerHook  func()
	timeoutHook func()
}

func newLink(class Class, conn net.Conn, enc *gob.Encoder, dec *gob.Decoder, in *progressReader, timeout, keepalive func() time.Duration) *link {
	l := &link{
		class:     class,
		conn:      conn,
		enc:       enc,
		dec:       dec,
		in:        in,
		timeout:   timeout,
		keepalive: keepalive,
		slots:     make(chan struct{}, WINDOW),
		out:       make(chan *pending),
		acks:      make(chan uint64, 2*WINDOW),
		done:      make(chan struct{}),
		waiting:   make(map[uint64]*pending),
	}

	return l
}

// send queues m and waits for the peer's ACK.
func (l *link) send(m *Message) error {
	select {
	case l.slots <- struct{}{}:
	case <-l.done:
		return l.closeErr()
	}
	defer func() { <-l.slots }()

	p := &pending{m: m, errc: make(chan error, 1)}

	select {
	case l.out <- p:
	case <-l.done:
		return l.closeErr()
	}

	select {
	case err := <-p.errc:
		return err
	case <-l.done:
		// the ACK can arrive at the same time as the close
		select {
		case err := <-p.errc:
			return err
		default:
			return l.closeErr()
		}
	}
}

// writer sends ACKs first so the peer does not wait for them behind a large
// message. On an idle link it sends an ACK with sequence number 0 as a
// keepalive, which lets the peer put a read deadline on every link.
func (l *link) writer() {
	idle := time.NewTimer(l.keepalive())
	defer idle.Stop()

	acks := 0 // ACKs since the last message
	for {
		var ack *Message
		var p *pending

		if acks >= ackBurst {
			select {
			case p = <-l.out:
			default:
				acks = 0
			}
		}

		if p == nil {
			select {
			case seq := <-l.acks:
				ack = &Message{Command: ACK, Seq: seq}
			case <-l.done:
				return
			default:
				select {
				case seq := <-l.acks:
					ack = &Message{Command: ACK, Seq: seq}
				case p = <-l.out:
				case <-idle.C:
					ack = &Message{Command: ACK}
				case <-l.done:
					return
				}
			}
		}

		idle.Reset(l.keepalive())

		if ack != nil {
			if err := l.write(ack); err != nil {
				l.close(fmt.Errorf("write ACK: %w", err))
				return
			}
			acks++
			continue
		}

		// ACKs that the reader queued while the writer took p go first
		if err := l.writeQueuedACKs(ackBurst - acks); err != nil {
			l.close(fmt.Errorf("write ACK: %w", err))
			return
		}

		// copy the message, since a flood sends the same one on several
		// links
		m := *p.m

		if l.writerHook != nil {
			l.writerHook()
		}

		l.mu.Lock()
		// a close that took waiting does not complete p
		if l.closing {
			err := l.err
			l.mu.Unlock()
			p.errc <- err
			return
		}
		l.seq++
		m.Seq = l.seq
		l.waiting[m.Seq] = p
		l.mu.Unlock()

		if err := l.write(&m); err != nil {
			l.close(err)
			return
		}
		acks = 0

		seq := m.Seq
		l.mu.Lock()
		if _, ok := l.waiting[seq]; ok {
			p.timer = time.AfterFunc(l.timeout(), func() { l.ackTimeout(seq) })
		}
		l.mu.Unlock()
	}
}

func (l *link) writeQueuedACKs(limit int) error {
	for i := 0; i < limit; i++ {
		select {
		case seq := <-l.acks:
			if err := l.write(&Message{Command: ACK, Seq: seq}); err != nil {
				return err
			}
		default:
			return nil
		}
	}

	return nil
}

// ackTimeout closes the link if message seq has no ACK and the link has
// received nothing for l.timeout(). The peer sends ACKs between messages, so a
// link that is receiving a large message waits longer for its ACK.
func (l *link) ackTimeout(seq uint64) {
	l.mu.Lock()
	// the ACK can arrive at the same time as the timeout
	p, ok := l.waiting[seq]
	if !ok {
		l.mu.Unlock()
		return
	}
	if wait := l.timeout() - time.Since(l.in.lastRead()); wait > 0 {
		p.timer.Reset(wait)
		l.mu.Unlock()
		return
	}
	// take p so a late ACK does not complete it
	delete(l.waiting, seq)
	p.timer.Stop()
	l.mu.Unlock()

	if l.timeoutHook != nil {
		l.timeoutHook()
	}

	err := fmt.Errorf("%w: no ACK for message %d", errTimeout, seq)
	l.close(err)
	p.errc <- err
}

// The link's encoder writes through a deadlineWriter.
func (l *link) write(m *Message) error {
	return l.enc.Encode(m)
}

// acked completes message seq. The result is sent while holding mu, so a close
// right after the ACK cannot fail the message.
func (l *link) acked(seq uint64) {
	l.mu.Lock()
	p, ok := l.waiting[seq]
	if ok {
		delete(l.waiting, seq)
		if p.timer != nil {
			p.timer.Stop()
		}
		p.errc <- nil
	}
	l.mu.Unlock()

	if l.ackedHook != nil {
		l.ackedHook()
	}

	if !ok {
		log.Debug("%v link: ACK for unknown message %d", l.class, seq)
	}
}

// ack queues an ACK for message seq. The peer has at most WINDOW messages
// waiting for an ACK, so the queue always has room.
func (l *link) ack(seq uint64) error {
	select {
	case l.acks <- seq:
		return nil
	case <-l.done:
		return l.closeErr()
	}
}

// close closes the link and fails every message still waiting for an ACK
// with err.
func (l *link) close(err error) {
	l.once.Do(func() {
		l.mu.Lock()
		l.err = err
		l.closing = true
		waiting := l.waiting
		l.waiting = map[uint64]*pending{}
		l.mu.Unlock()

		close(l.done)
		l.conn.Close()

		for _, p := range waiting {
			if p.timer != nil {
				p.timer.Stop()
			}
			p.errc <- err
		}
	})
}

func (l *link) closed() bool {
	select {
	case <-l.done:
		return true
	default:
		return false
	}
}

func (l *link) closeErr() error {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.err == nil {
		return errLinkClosed
	}
	return l.err
}
