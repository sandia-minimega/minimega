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

	// writeTimeout limits one write to the client. Zero means sendTimeout.
	writeTimeout time.Duration

	conn io.ReadWriteCloser
	enc  *gob.Encoder
	dec  *gob.Decoder

	// maxCommandID is the highest command ID that we have processed for this
	// client. Should be reset if the command counter is reset.
	maxCommandID int

	// mangled is true if qemu flipped octets on us
	mangled bool

	// Namespace for the VM, set during handshake
	Namespace string

	// pipe readers and writers; pipesClosed is set once the client is
	// dropped so late pipe messages are ignored
	pipeLock    sync.Mutex
	pipeReaders map[string]*miniplumber.Reader
	pipeWriters map[string]chan<- string
	pipesClosed bool

	ufsListener net.Listener
	ufsConn     net.Conn
	ufsDone     chan struct{} // closed when the goroutine of ufsListener ends

	// used to stop the server --> client heartbeat Goroutine, and to cancel
	// a pipe write blocked in pipeHandler, when the client is dropped
	cancelHeartbeat chan struct{}

	// updating is true while the server holds commands for the client during
	// an auto-update. Protected by Server.clientLock.
	updating bool
}

// sendTimeout is how long one write to a client can take.
const sendTimeout = 30 * time.Second

func (c *client) sendMessage(m *Message) error {
	limit := c.writeTimeout
	if limit == 0 {
		limit = sendTimeout
	}

	return c.sendMessageWithin(m, limit)
}

// sendMessageWithin sends the message. The write fails after limit.
func (c *client) sendMessageWithin(m *Message, limit time.Duration) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	// A client that stops reading must not block the writer for ever, for
	// example route, which holds clientLock. A timed out write leaves a
	// partial message on the wire, so close the connection to drop the client.
	if conn, ok := c.conn.(interface{ SetWriteDeadline(time.Time) error }); ok {
		conn.SetWriteDeadline(time.Now().Add(limit))
	}

	err := c.enc.Encode(m)
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		c.conn.Close()
	}

	return err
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

	// "cc filter" writes the UUID in lower case, and a VM can have upper case
	if f.UUID != "" && !strings.EqualFold(f.UUID, c.UUID) {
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
		got, ok := c.Tags[k]
		if f.HasTags[k] && !ok || !f.HasTags[k] && got != v {
			log.Debug("failed match on tag %v, %v != %v", k, v, got)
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
// one of the client's MACs. Letter case does not matter.
func (c *Client) matchesMAC(f *Filter) bool {
	if f.MAC == "" {
		return true
	}

	for _, mac := range c.MACs {
		if strings.EqualFold(f.MAC, mac) {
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

func (c *client) pipeHandler(plumber *miniplumber.Plumber, m *Message) {
	c.pipeLock.Lock()
	defer c.pipeLock.Unlock()

	if c.pipesClosed {
		return
	}

	pipe := m.Pipe
	if c.Namespace != "" {
		pipe = fmt.Sprintf("%v//%v", c.Namespace, m.Pipe)
	}

	switch m.PipeMode {
	case PIPE_NEW_READER:
		// register a new reader, if the client doesn't already have a
		// reader on this pipe
		if _, ok := c.pipeReaders[pipe]; !ok {
			p := plumber.NewReader(pipe)
			c.pipeReaders[pipe] = p
			go func() {
				in := p.C
				for {
					select {
					case v, ok := <-in:
						if !ok {
							// p.Done is closed too: wait for that case
							in = nil
							continue
						}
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
		if _, ok := c.pipeWriters[pipe]; !ok {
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
			log.Error("no such pipe: %v", pipe)
		}
	default:
		log.Error("unknown message type: %v", m.PipeMode)
		return
	}
}
