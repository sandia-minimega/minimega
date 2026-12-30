// Copyright 2015-2023 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package ron

import (
	"encoding/gob"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/miniplumber"
	"github.com/sandia-minimega/minimega/v2/internal/minitunnel"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// CapAutoUpdate is the capability that a client advertises when it can replace
// its own binary with one that the server sends.
const CapAutoUpdate = "auto-update"

type Client struct {
	UUID     string
	Arch     string
	OS       string
	Version  string
	Hostname string
	IPs      []string
	MACs     []string

	// Capabilities lists the optional features that the client supports.
	// Servers ignore names that they do not know.
	Capabilities []string

	// SHA256 is the hex-encoded SHA-256 hash of the client binary.
	SHA256 string

	// Processes that are running in the background
	Processes map[int]*Process

	// Tags set via the command socket since the last heartbeat. Also used by
	// the server to determine whether the client matches a given filter.
	Tags map[string]string

	// Responses for commands processed since the last heartbeat
	Responses []*Response

	// LastCommandID is the last command ID that the client processed.
	LastCommandID int
}

// ClientInfo is the serializable summary of a Client reported to users.
type ClientInfo struct {
	UUID     string
	Hostname string
	Arch     string
	OS       string
	Version  string
	IPs      []string
	MACs     []string
}

type client struct {
	*Client    // embed
	sync.Mutex // embed

	// uuid is the client UUID. The handshake sets it once, before the client
	// joins the client list. Use it where clientLock is not held, because
	// updateClient replaces the embedded Client under clientLock.
	uuid string

	checkin time.Time // when the client last checked in

	tunnel *minitunnel.Tunnel

	// reversePending is true while a Tunnel.Reverse call for this client has
	// not returned, protected by Server.clientLock
	reversePending bool

	// writeMu serializes calls to enc.Encode
	writeMu sync.Mutex

	// writeTimeout limits one write to the client. Zero means the package
	// writeTimeout.
	writeTimeout time.Duration

	conn  io.ReadWriteCloser
	enc   *gob.Encoder
	dec   *gob.Decoder
	limit *limitReader // caps the size of each message read by dec

	// maxCommandID is the highest command ID that we have processed for this
	// client. Should be reset if the command counter is reset.
	maxCommandID int

	// mangled is true if qemu flipped octets on us
	mangled bool

	// Namespace for the VM, set during handshake
	Namespace string

	// policy is the cc policy of the client's VM, set during handshake
	policy string

	// recvTmps holds the base name of the temporary file of each upload that is
	// in progress, by the path of the final file. Only clientHandler uses it.
	recvTmps map[string]string

	// refused holds the reasons for the files that the server refused, by the
	// ID of the command, until the response to the command arrives. Only
	// clientHandler uses it.
	refused map[int][]string

	// reverse tunnel destinations that the operator created for this client
	reverseLock sync.Mutex
	reverses    map[string]int

	// pipe readers and writers; pipesClosed is set once the client is
	// dropped so late pipe messages are ignored
	pipeLock    sync.Mutex
	pipeReaders map[string]*miniplumber.Reader
	pipeWriters map[string]chan<- string
	pipesClosed bool

	ufsListener net.Listener
	ufsConn     net.Conn

	// used to stop the server --> client heartbeat Goroutine, to cancel a
	// pipe write blocked in pipeHandler, and to close the tunnel, when the
	// client is dropped
	cancelHeartbeat chan struct{}

	// updating is true while the server holds commands for the client during
	// an auto-update. Protected by Server.clientLock.
	updating bool

	shutdownOnce sync.Once
}

// sendMessage sends m to the client. A client that stops reading must not block
// the writer for ever, so the write has a time limit.
func (c *client) sendMessage(m *Message) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	return c.encode(m)
}

// encode writes m to the client in c.writeTimeout, or in writeTimeout when that
// is zero. The caller must hold writeMu.
func (c *client) encode(m *Message) error {
	limit := c.writeTimeout
	if limit == 0 {
		limit = time.Duration(writeTimeout.Load())
	}

	return c.encodeWithin(m, limit)
}

// encodeWithin writes m to the client. The write fails after limit, and a timed
// out write leaves a partial message on the wire, so it closes the connection.
// The caller must hold writeMu.
func (c *client) encodeWithin(m *Message, limit time.Duration) error {
	d, ok := c.conn.(interface{ SetWriteDeadline(time.Time) error })
	if ok {
		d.SetWriteDeadline(time.Now().Add(limit))
	}

	err := c.enc.Encode(m)
	if errors.Is(err, os.ErrDeadlineExceeded) {
		warnLimited(c.uuid+":write", "closing cc client %v: write timed out", c.uuid)
		c.conn.Close()
	} else if ok {
		d.SetWriteDeadline(time.Time{})
	}

	return err
}

// decode reads the next message from the client, enforcing the size limits
// of limit.
func (c *client) decode(m *Message) error {
	if c.limit != nil {
		c.limit.reset()
		defer c.limit.release()
	}

	return c.dec.Decode(m)
}

// closeConn closes the connection and the heartbeat of the client. Closing
// the heartbeat also releases a PIPE_DATA write blocked in pipeHandler, and a
// tunnel write blocked in handleMessage. It is safe to call more than once, and
// it does not wait for pipeLock, so the caller can hold Server.clientLock.
func (c *client) closeConn() {
	c.shutdownOnce.Do(func() {
		c.conn.Close()

		if c.cancelHeartbeat != nil {
			close(c.cancelHeartbeat)
		}
	})
}

// shutdown closes the connection, the heartbeat, and the pipes of the client.
// It is safe to call more than once. The caller must not hold
// Server.clientLock, see Server.dropClient.
func (c *client) shutdown() {
	c.closeConn()
	c.closePipes()
}

// HasCapability reports whether the client advertises the capability.
func (c *Client) HasCapability(name string) bool {
	return slices.Contains(c.Capabilities, name)
}

// Matches tests whether all the filters match the client.
func (c *Client) Matches(f *Filter) bool {
	if f == nil {
		return true
	}

	if f.UUID != "" && f.UUID != c.UUID {
		log.Debug("failed match on UUID: %v != %v", f.UUID, c.UUID)
		return false
	}
	if f.Hostname != "" && f.Hostname != c.Hostname {
		log.Debug("failed match on hostname: %v != %v", f.Hostname, c.Hostname)
		return false
	}
	if f.Arch != "" && f.Arch != c.Arch {
		log.Debug("failed match on arch: %v != %v", f.Arch, c.Arch)
		return false
	}
	if f.OS != "" && f.OS != c.OS {
		log.Debug("failed match on os: %v != %v", f.OS, c.OS)
		return false
	}

	for k, v := range f.Tags {
		if c.Tags[k] != v {
			log.Debug("failed match on tag %v, %v != %v", k, v, c.Tags[k])
			return false
		}
	}

	return c.matchesIP(f) && c.matchesMAC(f)
}

// matchesIP tests whether the IP or CIDR specified in the filter matches at
// least one of the client's IPs.
func (c *Client) matchesIP(f *Filter) bool {
	if f.IP == "" {
		return true
	}

	// special case, IPs can match on CIDRs as well as full IPs
	if strings.Contains(f.IP, "/") {
		_, ipnet, err := net.ParseCIDR(f.IP)
		if err != nil {
			log.Error("invalid CIDR %v: %v", f.IP, err)
			return false
		}

		for _, ip := range c.IPs {
			if ipnet.Contains(net.ParseIP(ip)) {
				return true
			}
			log.Debug("failed match on CIDR %v %v", f.IP, ip)
		}

		return false
	}

	i := net.ParseIP(f.IP)
	if i == nil {
		log.Error("invalid IP: %v", f.IP)
		return false
	}

	for _, ip := range c.IPs {
		if i.Equal(net.ParseIP(ip)) {
			return true
		}
		log.Debug("failed match on ip %v %v", f.IP, ip)
	}

	return false
}

// matchesMAC tests whether the MAC specified in the filter matches at least
// one of the client's MACs.
func (c *Client) matchesMAC(f *Filter) bool {
	if f.MAC == "" {
		return true
	}

	for _, mac := range c.MACs {
		if f.MAC == mac {
			return true
		}

		log.Debug("failed match on mac %v %v", f.MAC, mac)
	}

	return false
}

// closePipes closes the client's plumbing and ignores later pipe messages. It
// also closes the UFS listener and connection, so they do not outlive the
// client.
func (c *client) closePipes() {
	c.Lock()
	l, conn := c.ufsListener, c.ufsConn
	c.ufsListener, c.ufsConn = nil, nil
	c.Unlock()

	if l != nil {
		l.Close()
	}
	if conn != nil {
		conn.Close()
	}

	c.pipeLock.Lock()
	defer c.pipeLock.Unlock()

	c.pipesClosed = true

	// the reader goroutines delete their own entries
	for _, p := range c.pipeReaders {
		p.Close()
	}
	for k, p := range c.pipeWriters {
		close(p)
		delete(c.pipeWriters, k)
	}
}

// pipeHandler handles a pipe message from the client. It returns an error
// only for a malformed message. A refused name is not an error: the client
// sends its pipes and runs its commands again on each new connection.
func (c *client) pipeHandler(plumber *miniplumber.Plumber, m *Message) error {
	if !ValidPipeName(m.Pipe) {
		warnLimited(c.uuid+":pipe", "cc client %v: refused pipe name %q", c.uuid, truncate(m.Pipe, maxErrorLog))
		return nil
	}
	if m.PipeMode < PIPE_NEW_READER || m.PipeMode > PIPE_DATA {
		return invalidf("pipe mode %v", m.PipeMode)
	}
	if plumber == nil {
		warnLimited(c.uuid+":pipe", "cc client %v: pipes are not available", c.uuid)
		return nil
	}

	c.pipeLock.Lock()
	defer c.pipeLock.Unlock()

	if c.pipesClosed {
		return nil
	}

	pipe := m.Pipe
	if c.Namespace != "" {
		pipe = fmt.Sprintf("%v//%v", c.Namespace, m.Pipe)
	}

	full := func() bool {
		if len(c.pipeReaders)+len(c.pipeWriters) < MaxPipes {
			return false
		}
		warnLimited(c.uuid+":pipe", "cc client %v: refused pipe %v: more than %d open pipes", c.uuid, m.Pipe, MaxPipes)
		return true
	}

	switch m.PipeMode {
	case PIPE_NEW_READER:
		// register a new reader, if the client doesn't already have a
		// reader on this pipe
		if _, ok := c.pipeReaders[pipe]; !ok && !full() {
			p := plumber.NewReader(pipe)
			c.pipeReaders[pipe] = p
			go func() {
				for {
					select {
					case v := <-p.C:
						c.sendMessage(&Message{
							Type:     MESSAGE_PIPE,
							Pipe:     m.Pipe, // use the non-namespace pipe name for downstream
							PipeMode: PIPE_DATA,
							PipeData: v,
						})
					case <-p.Done:
						// If p is still registered, miniplumber closed it
						// on its own: drop it and signal the close
						// downstream. Otherwise the guest closed it and
						// may already have opened a new reader on this
						// pipe, which a close signal would kill.
						c.pipeLock.Lock()
						mine := c.pipeReaders[pipe] == p
						if mine {
							delete(c.pipeReaders, pipe)
						}
						c.pipeLock.Unlock()

						if mine {
							c.sendMessage(&Message{
								Type:     MESSAGE_PIPE,
								Pipe:     m.Pipe, // use the non-namespace pipe name for downstream
								PipeMode: PIPE_CLOSE_READER,
							})
						}
						return
					}
				}
			}()
		}
	case PIPE_NEW_WRITER:
		if _, ok := c.pipeWriters[pipe]; !ok && !full() {
			p := plumber.NewWriter(pipe)
			c.pipeWriters[pipe] = p
		}
	case PIPE_CLOSE_READER:
		if p, ok := c.pipeReaders[pipe]; ok {
			// unregister now so that a PIPE_NEW_READER right behind
			// this gets a fresh reader. The reader goroutine cleans
			// up readers that miniplumber closes on its own.
			delete(c.pipeReaders, pipe)
			p.Close()
		}
	case PIPE_CLOSE_WRITER:
		if p, ok := c.pipeWriters[pipe]; ok {
			close(p)
			delete(c.pipeWriters, pipe)
		}
	case PIPE_DATA:
		// incoming data to the server is a write. The corresponding
		// data message in the miniccc client is a read.
		if p, ok := c.pipeWriters[pipe]; ok {
			// a consumer that never reads must not hold pipeLock forever
			select {
			case p <- m.PipeData:
			case <-c.cancelHeartbeat:
			}
		} else {
			warnLimited(c.uuid+":nopipe", "no such pipe: %v", pipe)
		}
	}

	return nil
}
