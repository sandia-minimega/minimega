package minitunnel

import (
	"fmt"
	"net"
	"sync"
)

type forward struct {
	fid  int
	src  int
	host string
	dst  int

	listener net.Listener

	connLock    sync.Mutex // protects connections and closed
	connections []net.Conn
	closed      bool
}

// addConnection records c so that close closes it. After close, it closes c
// instead and returns false, so the caller must not tunnel c.
func (f *forward) addConnection(c net.Conn) bool {
	f.connLock.Lock()
	defer f.connLock.Unlock()

	if f.closed {
		c.Close()
		return false
	}

	f.connections = append(f.connections, c)
	return true
}

func (f *forward) close() {
	f.listener.Close()

	f.connLock.Lock()
	defer f.connLock.Unlock()

	f.closed = true
	for _, conn := range f.connections {
		conn.Close()
	}
}

func (f *forward) String() string {
	return fmt.Sprintf("%d:%s:%d", f.src, f.host, f.dst)
}

func (t *Tunnel) newForward(l net.Listener, src int, host string, dst int) *forward {
	return &forward{
		fid:  int(t.lastFID.Add(1)),
		src:  src,
		host: host,
		dst:  dst,

		listener: l,
	}
}

func (t *Tunnel) ListForwards() map[int]string {
	list := make(map[int]string)

	t.sendLock.Lock()
	defer t.sendLock.Unlock()

	for i, f := range t.forwards {
		list[i] = f.String()
	}

	return list
}

func (t *Tunnel) CloseForward(id int) error {
	t.sendLock.Lock()
	f, ok := t.forwards[id]
	delete(t.forwards, id)
	t.sendLock.Unlock()

	if !ok {
		return fmt.Errorf("forwarder with ID %d not found", id)
	}

	f.close()
	return nil
}

// ReverseTunnel is a reverse tunnel that the remote end opened: it listens on
// Source and tunnels each connection back to the local end, which connects to
// Host and Dest.
type ReverseTunnel struct {
	Source int
	Host   string
	Dest   int
}

// addReverse records r unless the tunnel has already quit.
func (t *Tunnel) addReverse(r ReverseTunnel) {
	t.reverseLock.Lock()
	defer t.reverseLock.Unlock()

	select {
	case <-t.quit:
	default:
		t.reverses = append(t.reverses, r)
	}
}

// requestReverse records that this end asked the remote end for r.
func (t *Tunnel) requestReverse(r ReverseTunnel) {
	t.reverseLock.Lock()
	defer t.reverseLock.Unlock()

	t.requested = append(t.requested, r)
}

// cancelReverse removes one record of a request for r.
func (t *Tunnel) cancelReverse(r ReverseTunnel) {
	t.reverseLock.Lock()
	defer t.reverseLock.Unlock()

	for i, v := range t.requested {
		if v == r {
			t.requested = append(t.requested[:i], t.requested[i+1:]...)
			return
		}
	}
}

// reverseRequested returns true if this end asked for a reverse tunnel to
// host and port.
func (t *Tunnel) reverseRequested(host string, port int) bool {
	t.reverseLock.Lock()
	defer t.reverseLock.Unlock()

	for _, r := range t.requested {
		if r.Host == host && r.Dest == port {
			return true
		}
	}

	return false
}

// clearReverses removes the records of all reverse tunnels. The mux calls it
// when the tunnel quits, because no reverse tunnel can work after that.
func (t *Tunnel) clearReverses() {
	t.reverseLock.Lock()
	defer t.reverseLock.Unlock()

	t.reverses = nil
	t.requested = nil
}

// ListReverses returns the reverse tunnels that the remote end acknowledged, in
// the order of the acknowledgments. It returns none after the tunnel quits.
func (t *Tunnel) ListReverses() []ReverseTunnel {
	t.reverseLock.Lock()
	defer t.reverseLock.Unlock()

	return append([]ReverseTunnel(nil), t.reverses...)
}
