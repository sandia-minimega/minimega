package minitunnel

import (
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

type chans struct {
	sync.Mutex // embed

	// maps of transaction id/incoming channel pairs for routing multiple tunnels
	chans map[int]*registration
}

// registration is one TID's incoming channel. done is closed by remove so a
// mux send blocked on a full, abandoned channel gives up.
type registration struct {
	c     chan *tunnelMessage
	done  chan struct{}
	conn  net.Conn     // set by attach
	taken atomic.Int64 // when transfer took the last message, or when the ID was added

	queued atomic.Int64  // bytes in c
	room   chan struct{} // gets a value when transfer took a message
}

// take records that the connection took its data so far.
func (r *registration) take() { r.taken.Store(time.Now().UnixNano()) }

// took is take after transfer took m from c.
func (r *registration) took(m *tunnelMessage) {
	r.take()
	r.queued.Add(-m.size())
	select {
	case r.room <- struct{}{}:
	default:
	}
}

// A guest is not trusted, so there are limits for what minimega keeps for it.
const (
	maxQueue   = 1 << 20 // bytes that wait for one connection
	maxRemotes = 512     // connections that the guest asked for
)

// size returns the bytes of m that the peer chooses.
func (m *tunnelMessage) size() int64 { return int64(len(m.Host) + len(m.Error) + len(m.Data)) }

// stallLimit is how long a connection can take no data while its channel is full.
// It is shorter than the 30 s after which the ends of a cc connection give up. It
// is a variable so that tests can shorten it.
var stallLimit = 20 * time.Second

// writeBuffer is the send buffer of a connection. The kernel wakes a blocked
// write after it sent about a third of the buffer. A large buffer hides the
// progress of a slow connection for longer than stallLimit. With this one, a
// connection that takes 16 KB/s or more does not look stalled.
const writeBuffer = 128 << 10

var (
	errStalled    = errors.New("the connection takes no data")
	errInvalidTID = errors.New("invalid TID")
	errRemotes    = errors.New("too many connections")
	errTooLarge   = errors.New("the message is too large")
)

func makeChans() chans {
	return chans{
		chans: make(map[int]*registration),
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
		room: make(chan struct{}, 1),
	}
	r.take()
	c.chans[ID] = r

	return r.c
}

// attach gives conn to the ID whose channel is in, so that a stall closes it. It
// returns nil if the ID is gone.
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

// has returns true if ID is registered.
func (c *chans) has(ID int) bool {
	c.Lock()
	defer c.Unlock()

	_, ok := c.chans[ID]
	return ok
}

// send routes m to ID's channel, giving up if ID is removed while the
// channel is full. If the connection took no data for stallLimit, or if m does not
// fit in an empty queue, send removes ID and returns errStalled or errTooLarge and
// the connection, if there is one. The caller closes it. One stalled connection
// must not stop the others.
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

	size := m.size()
	if size > maxQueue {
		if c.remove(ID, r.c) {
			return r.conn, errTooLarge
		}
		return nil, nil
	}

	for {
		in := r.c
		if r.queued.Load()+size > maxQueue {
			in = nil // no room
		}
		select {
		case in <- m:
			r.queued.Add(size)
			return nil, nil
		default:
		}

		// not from now, so that connections that stall together end together
		stalled := time.NewTimer(stallLimit - time.Since(time.Unix(0, r.taken.Load())))
		select {
		case in <- m:
			stalled.Stop()
			r.queued.Add(size)
			return nil, nil
		case <-r.room:
			stalled.Stop()
		case <-r.done:
			stalled.Stop()
			return nil, nil
		case <-stalled.C:
			if c.remove(ID, r.c) {
				// attach does not set r.conn after the remove
				return r.conn, errStalled
			}
			return nil, nil
		}
	}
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
		var m tunnelMessage
		if err = t.dec.Decode(&m); err != nil {
			break
		}

		log.Debug("new message: %v", m.Type)

		// create new session if necessary
		if m.Type == CONNECT {
			t.handleRemote(&m)
		} else if m.Type == FORWARD {
			t.handleReverse(&m)
		} else if conn, err := t.chans.send(m.TID, &m); err == errStalled || err == errTooLarge {
			// in the background, because the peer can wait for this end too
			go func() {
				t.refuse(m.TID, err)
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

// netDial is a variable so that tests can replace it.
var netDial = net.Dial

// refuse tells the peer that the connection of TID ended with err.
func (t *Tunnel) refuse(TID int, err error) {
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

	if t.dialed && !t.reverseRequested(host, port) {
		t.refuse(TID, fmt.Errorf("no reverse tunnel to %v:%v", host, port))
		return
	}
	if t.chans.has(TID) {
		// chans.add stops the process when the TID is in use
		t.refuse(TID, fmt.Errorf("TID %v is in use", TID))
		return
	}

	// the peer of the other end is minimega
	if t.remotes.Add(1) > maxRemotes && t.dialed {
		t.remotes.Add(-1)
		t.refuse(TID, errRemotes)
		return
	}

	// attempt to connect to the host/port. This can take minutes, so mux goes
	// on. in keeps the data that arrives before the connection, up to its size.
	in := t.chans.add(TID)
	go func() {
		defer t.remotes.Add(-1)

		conn, err := netDial("tcp", fmt.Sprintf("%v:%v", host, port))
		if err != nil {
			// after a stall, the peer has an answer
			if t.chans.remove(TID, in) {
				t.refuse(TID, err)
			}
			return
		}

		t.transfer(in, conn, TID)
	}()
}

// reverse tunnels are made by simply asking the remote end to invoke 'Forward'
func (t *Tunnel) handleReverse(m *tunnelMessage) {
	resp := &tunnelMessage{
		Type: DATA,
		TID:  m.TID,
		Ack:  true,
	}
	if t.dialed {
		// only the end that called Dial can ask for a reverse tunnel
		resp.Error = "reverse tunnel request not allowed"
	} else if err := t.Forward(m.Source, m.Host, m.Port); err != nil {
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
