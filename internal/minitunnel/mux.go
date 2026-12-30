package minitunnel

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"sync"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

var errTooManyStreams = errors.New("too many open tunnel streams")

type chans struct {
	sync.Mutex // embed

	// maps of transaction id/incoming channel pairs for routing multiple tunnels
	chans map[int]*registration

	// max is the maximum number of entries in chans, zero for no limit
	max int

	// ctx ends when stop is called. Then send gives up on a full channel, and
	// handleRemote stops to dial.
	ctx  context.Context
	stop context.CancelFunc
}

// registration is one TID's incoming channel. done is closed by remove so a
// mux send blocked on a full, abandoned channel gives up.
type registration struct {
	c    chan *tunnelMessage
	done chan struct{}
}

func makeChans() chans {
	ctx, stop := context.WithCancel(context.Background())

	return chans{
		chans: make(map[int]*registration),
		ctx:   ctx,
		stop:  stop,
	}
}

func (c *chans) add(ID int) (chan *tunnelMessage, error) {
	c.Lock()
	defer c.Unlock()

	if _, ok := c.chans[ID]; ok {
		return nil, fmt.Errorf("tunnel ID %v already exists", ID)
	}

	if c.max > 0 && len(c.chans) >= c.max {
		return nil, errTooManyStreams
	}

	r := &registration{
		c:    make(chan *tunnelMessage, 1024),
		done: make(chan struct{}),
	}
	c.chans[ID] = r

	return r.c, nil
}

func (c *chans) remove(ID int) {
	c.Lock()
	defer c.Unlock()

	// don't close the channel: the mux may still hold it and be about to send.
	// Only the mux closes channels, in dropAll. Closing done releases a send
	// that is blocked on it.
	if r, ok := c.chans[ID]; ok {
		close(r.done)
		delete(c.chans, ID)
	}
}

// send routes m to ID's channel, giving up if ID is removed or the tunnel is
// closed while the channel is full. Returns false if ID is not registered.
func (c *chans) send(ID int, m *tunnelMessage) bool {
	c.Lock()
	r := c.chans[ID]
	c.Unlock()

	if r == nil {
		return false
	}

	select {
	case r.c <- m:
	case <-r.done:
	case <-c.ctx.Done():
	}

	return true
}

func (c *chans) dropAll() []chan *tunnelMessage {
	c.Lock()
	defer c.Unlock()

	res := []chan *tunnelMessage{}

	for k, r := range c.chans {
		res = append(res, r.c)
		delete(c.chans, k)
	}

	return res
}

// mux to handle i/o over the transport. Data on channel out will be sent over
// the transport. Data coming in over the transport will be routed to the
// incoming channel as tagged be the message's TID. This allows us to trunk
// multiple tunnels over a single transport.
func (t *Tunnel) mux() {
	var err error

	log.Debug("starting minitunnel mux")

	for {
		m := new(tunnelMessage)
		if err = t.decode(m); err != nil {
			break
		}

		if err = t.dispatch(m); err != nil {
			break
		}
	}

	close(t.quit) // signal to all listeners that this tunnel is outa here
	t.transport.Close()
	t.clearReverses()

	for _, ch := range t.chans.dropAll() {
		close(ch)
	}

	// a clean EOF or a call to Close is the normal end of every cc client
	// connection, so only unexpected decode errors are logged above debug level
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrClosedPipe) {
		log.Debug("mux exit: %v", err)
	} else {
		log.Info("mux exit: %v", err)
	}
}

// dispatch handles one message from the remote end. A panic ends the tunnel
// instead of the process.
func (t *Tunnel) dispatch(m *tunnelMessage) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("minitunnel message handler panic: %v", r)
		}
	}()

	log.Debug("new message: %v", m.Type)

	// create new session if necessary
	if t.dialed && (m.Type == FORWARD || m.Type == CONNECT && !t.wasRequested(m.Host, m.Port)) {
		return t.refuse(m)
	} else if m.Type == CONNECT {
		return t.handleRemote(m)
	} else if m.Type == FORWARD {
		return t.handleReverse(m)
	} else if !t.chans.send(m.TID, m) {
		// route the message to the handler by TID
		log.Info("invalid TID: %v", m.TID)
	}

	return nil
}

// handleRemote connects to the host and port of a CONNECT message. It returns
// an error only when it cannot send its reply, which means the tunnel ended.
func (t *Tunnel) handleRemote(m *tunnelMessage) error {
	host := m.Host
	port := m.Port
	TID := m.TID

	var err error

	if t.policy.AllowConnect != nil && !t.policy.AllowConnect(host, port) {
		err = fmt.Errorf("connect to %v:%v refused by policy", host, port)
		t.refused(err.Error())
	} else {
		var in chan *tunnelMessage
		if in, err = t.chans.add(TID); err == nil {
			// attempt to connect to the host/port
			var conn net.Conn
			conn, err = new(net.Dialer).DialContext(t.chans.ctx, "tcp", fmt.Sprintf("%v:%v", host, port))
			if err == nil {
				go t.transfer(in, conn, TID)
				return nil
			}

			t.chans.remove(TID)
			log.Errorln(err)
		} else {
			t.refused(fmt.Sprintf("connect to %v:%v: %v", host, port, err))
		}
	}

	return t.sendMessage(&tunnelMessage{
		Type:  CLOSED,
		TID:   TID,
		Error: err.Error(),
	})
}

func (t *Tunnel) wasRequested(host string, port int) bool {
	t.reverseLock.Lock()
	defer t.reverseLock.Unlock()

	return t.requested[net.JoinHostPort(host, strconv.Itoa(port))]
}

// refuse answers a guest that asks the host to connect or to listen on its own.
// It returns an error only when it cannot send its reply.
func (t *Tunnel) refuse(m *tunnelMessage) error {
	t.refused(fmt.Sprintf("refused tunnel message type %v for %v:%v from a guest", m.Type, m.Host, m.Port))

	resp := &tunnelMessage{Type: CLOSED, TID: m.TID, Error: "refused"}
	if m.Type == FORWARD {
		resp = &tunnelMessage{Type: DATA, TID: m.TID, Ack: true, Error: "refused"}
	}

	return t.sendMessage(resp)
}

// reverse tunnels are made by simply asking the remote end to invoke 'Forward'.
// It returns an error only when it cannot send its reply.
func (t *Tunnel) handleReverse(m *tunnelMessage) error {
	resp := &tunnelMessage{
		Type: DATA,
		TID:  m.TID,
		Ack:  true,
	}

	if t.policy.DenyForward {
		resp.Error = fmt.Sprintf("forward of port %v to %v:%v refused by policy", m.Source, m.Host, m.Port)
		t.refused(resp.Error)
	} else if err := t.Forward(m.Source, m.Host, m.Port); err != nil {
		resp.Error = err.Error()
	}

	return t.sendMessage(resp)
}

func (t *Tunnel) sendMessage(m *tunnelMessage) error {
	t.sendLock.Lock()
	defer t.sendLock.Unlock()

	return t.enc.Encode(m)
}
