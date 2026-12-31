package minitunnel

import (
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

type chans struct {
	sync.Mutex // embed

	// maps of transaction id/incoming channel pairs for routing multiple tunnels
	chans map[int]*registration

	// stall is stallLimit when the tunnel started
	stall time.Duration
}

// registration is one TID's incoming channel. done is closed by remove so a
// mux send blocked on a full, abandoned channel gives up.
type registration struct {
	c     chan *tunnelMessage
	done  chan struct{}
	conn  net.Conn     // set by attach
	taken atomic.Int64 // when transfer took the last message, or when the ID was added
}

// take records that the connection took its data so far.
func (r *registration) take() { r.taken.Store(time.Now().UnixNano()) }

// stallLimit is how long a connection can take no data while its channel is
// full. It is below the 30 s after which the ends of a cc connection give up.
var stallLimit = 20 * time.Second

// writeBuffer is the send buffer of a connection. The kernel wakes a blocked
// write only after it sent about a third of the buffer, so a large buffer makes
// a slow connection look stalled. At this size, 16 KB/s or more does not.
const writeBuffer = 128 << 10

var (
	errStalled    = errors.New("connection stalled")
	errInvalidTID = errors.New("invalid TID")
)

func makeChans() chans {
	return chans{
		chans: make(map[int]*registration),
		stall: stallLimit,
	}
}

func (c *chans) add(ID int) chan *tunnelMessage {
	c.Lock()
	defer c.Unlock()

	if _, ok := c.chans[ID]; ok {
		log.Fatal("ID %v already exists!", ID)
	}

	r := &registration{
		c:    make(chan *tunnelMessage, 1024),
		done: make(chan struct{}),
	}
	r.take()
	c.chans[ID] = r

	return r.c
}

// attach gives conn to the ID whose channel is in, so that a stall closes it.
// It returns nil if the ID is gone.
func (c *chans) attach(ID int, in chan *tunnelMessage, conn net.Conn) *registration {
	c.Lock()
	defer c.Unlock()

	r, ok := c.chans[ID]
	if !ok || r.c != in {
		return nil
	}
	r.conn = conn
	r.take()

	return r
}

// remove removes the ID whose channel is in. It returns false if the ID is gone.
func (c *chans) remove(ID int, in chan *tunnelMessage) bool {
	c.Lock()
	defer c.Unlock()

	// don't close the channel: the mux may still hold it and be about to send.
	// Only the mux closes channels, in dropAll. Closing done releases a send
	// that is blocked on it.
	r, ok := c.chans[ID]
	if !ok || r.c != in {
		return false
	}
	close(r.done)
	delete(c.chans, ID)

	return true
}

func (c *chans) has(ID int) bool {
	c.Lock()
	defer c.Unlock()

	_, ok := c.chans[ID]
	return ok
}

// send routes m to ID's channel, giving up if ID is removed while the
// channel is full. On errStalled, it has removed ID and the caller closes the
// returned connection, if any.
func (c *chans) send(ID int, m *tunnelMessage) (net.Conn, error) {
	c.Lock()
	r := c.chans[ID]
	c.Unlock()

	if r == nil {
		return nil, errInvalidTID
	}

	// an idle connection is not a stalled one
	if len(r.c) == 0 {
		r.take()
	}

	select {
	case r.c <- m:
		return nil, nil
	default:
	}

	// not from now, so that connections that stall together end together
	stalled := time.NewTimer(c.stall - time.Since(time.Unix(0, r.taken.Load())))
	defer stalled.Stop()

	select {
	case r.c <- m:
	case <-r.done:
	case <-stalled.C:
		if c.remove(ID, r.c) {
			// attach does not set r.conn after the remove
			return r.conn, errStalled
		}
	}

	return nil, nil
}

func (c *chans) dropAll() []chan *tunnelMessage {
	c.Lock()
	defer c.Unlock()

	res := []chan *tunnelMessage{}

	for k, r := range c.chans {
		if r.conn != nil {
			// a writer blocked in a write does not see its channel close.
			// transfer sets a new deadline for each later write.
			r.conn.SetWriteDeadline(time.Now().Add(c.stall))
		}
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
		var m tunnelMessage
		if err = t.dec.Decode(&m); err != nil {
			break
		}

		log.Debug("new message: %v", m.Type)

		// create new session if necessary
		if t.dialed && (m.Type == FORWARD || m.Type == CONNECT && !t.wasRequested(m.Host, m.Port)) {
			t.refuse(&m)
		} else if m.Type == CONNECT {
			t.handleRemote(&m)
		} else if m.Type == FORWARD {
			t.handleReverse(&m)
		} else if conn, err := t.chans.send(m.TID, &m); err == errStalled {
			// in the background, because the peer can wait for this end too
			go func() {
				t.closeTID(m.TID, err)
				// after the answer, because transfer then sends its own error
				if conn != nil {
					conn.Close()
				}
			}()
		} else if err != nil {
			// route the message to the handler by TID
			log.Info("%v: %v", err, m.TID)
		}
	}

	close(t.quit) // signal to all listeners that this tunnel is outa here
	t.transport.Close()
	t.clearReverses()

	for _, ch := range t.chans.dropAll() {
		close(ch)
	}

	// a clean EOF is the normal end of every cc client connection, so only
	// unexpected decode errors are logged above debug level
	if errors.Is(err, io.EOF) {
		log.Debug("mux exit: %v", err)
	} else {
		log.Info("mux exit: %v", err)
	}
}

// netDial is read by a tunnel when it starts. Tests replace it.
var netDial = net.Dial

// closeTID tells the peer that the connection of TID ended with err.
func (t *Tunnel) closeTID(TID int, err error) {
	log.Errorln(err)

	resp := &tunnelMessage{
		Type:  CLOSED,
		TID:   TID,
		Error: err.Error(),
	}

	if err := t.sendMessage(resp); err != nil {
		log.Errorln(err)
	}
}

func (t *Tunnel) handleRemote(m *tunnelMessage) {
	host := m.Host
	port := m.Port
	TID := m.TID

	// the peer picks TID, and add is fatal on one that is in use
	if t.chans.has(TID) {
		log.Error("tunnel ID %v is already in use", TID)
		return
	}

	// attempt to connect to the host/port. This can take minutes, so do not
	// block mux: in buffers the data that arrives before the connection.
	in := t.chans.add(TID)
	go func() {
		conn, err := t.dial("tcp", fmt.Sprintf("%v:%v", host, port))
		if err != nil {
			// after a stall, the peer already has an answer
			if t.chans.remove(TID, in) {
				t.closeTID(TID, err)
			}
			return
		}

		t.transfer(in, conn, TID)
	}()
}

func (t *Tunnel) wasRequested(host string, port int) bool {
	t.reverseLock.Lock()
	defer t.reverseLock.Unlock()

	return t.requested[net.JoinHostPort(host, strconv.Itoa(port))]
}

// refuse answers a guest that asks the host to connect or to listen on its own.
func (t *Tunnel) refuse(m *tunnelMessage) {
	log.Error("refused tunnel message type %v for %v:%v from a guest", m.Type, m.Host, m.Port)

	resp := &tunnelMessage{Type: CLOSED, TID: m.TID, Error: "refused"}
	if m.Type == FORWARD {
		resp = &tunnelMessage{Type: DATA, TID: m.TID, Ack: true, Error: "refused"}
	}

	if err := t.sendMessage(resp); err != nil {
		log.Errorln(err)
	}
}

// reverse tunnels are made by simply asking the remote end to invoke 'Forward'
func (t *Tunnel) handleReverse(m *tunnelMessage) {
	resp := &tunnelMessage{
		Type: DATA,
		TID:  m.TID,
		Ack:  true,
	}
	if err := t.Forward(m.Source, m.Host, m.Port); err != nil {
		resp.Error = err.Error()
	}

	if err := t.sendMessage(resp); err != nil {
		log.Errorln(err)
	}
}

func (t *Tunnel) sendMessage(m *tunnelMessage) error {
	t.sendLock.Lock()
	defer t.sendLock.Unlock()

	return t.enc.Encode(m)
}
