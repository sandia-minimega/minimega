// Copyright 2015-2023 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package ron

import (
	"errors"
	"fmt"
	"net"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// ListenUFS starts a listener to connect to UFS running on the VM specified by
// the UUID. Returns the TCP port or an error.
func (s *Server) ListenUFS(uuid string) (int, error) {
	s.clientLock.Lock()
	c, ok := s.clients[uuid]
	s.clientLock.Unlock()

	// the send can block, so it runs without clientLock
	if !ok {
		return 0, fmt.Errorf("no such client: %v", uuid)
	}

	m := &Message{
		Type:    MESSAGE_UFS,
		UUID:    uuid,
		UfsMode: UFS_OPEN,
	}
	if err := c.sendMessage(m); err != nil {
		return 0, err
	}

	// Listen on random tcp port
	l, err := net.Listen("tcp4", ":0")
	if err != nil {
		return 0, err
	}

	c.Lock()
	select {
	case <-c.cancelHeartbeat:
		// the client is dropped, so closePipes does not see l
		c.Unlock()
		l.Close()
		return 0, fmt.Errorf("client disconnected: %v", uuid)
	default:
	}
	old, oldConn := c.ufsListener, c.ufsConn
	done := make(chan struct{})
	c.ufsListener, c.ufsConn, c.ufsDone = l, nil, done
	c.Unlock()

	if old != nil {
		old.Close()
	}
	if oldConn != nil {
		oldConn.Close()
	}

	addr := l.Addr().(*net.TCPAddr)

	go func() {
		defer close(done)
		defer l.Close()
		log.Info("waiting for connections to ufs on %v", addr)

		for {
			conn, err := l.Accept()
			if err != nil {
				// the listener is closed by DisconnectUFS during teardown
				if errors.Is(err, net.ErrClosed) {
					log.Debug("ufs listener closed")
				} else {
					log.Error("accept failed: %v", err)
				}

				c.Lock()
				defer c.Unlock()

				// a newer ListenUFS may have replaced this listener
				if c.ufsListener == l {
					c.ufsListener = nil
				}
				return
			}

			log.Info("new connection from %v", conn.RemoteAddr())
			c.Lock()
			if c.ufsListener != l {
				// The session ended during Accept. Nothing would close a
				// tunnel on conn. The closed listener ends the loop.
				c.Unlock()
				conn.Close()
				continue
			}
			c.ufsConn = conn
			c.Unlock()

			// blocks until connection is done
			Trunk(conn, c.uuid, func(m *Message) error {
				m.Type = MESSAGE_UFS
				m.UfsMode = UFS_DATA

				return c.sendMessage(m)
			})

			// DisconnectUFS or a newer session may have replaced conn. Then
			// they already told the guest, so do not send UFS_CLOSE again.
			c.Lock()
			current := c.ufsConn == conn
			if current {
				c.ufsConn = nil
			}
			c.Unlock()

			conn.Close()

			if !current {
				continue
			}

			m := &Message{
				Type:    MESSAGE_UFS,
				UUID:    uuid,
				UfsMode: UFS_CLOSE,
			}
			if err := c.sendMessage(m); err != nil {
				log.Error("unable to close: %v", err)
			}
		}
	}()

	return addr.Port, nil
}

// DisconnectUFS stops the UFS session of the client and tells the guest to
// close it. Do not call DisconnectUFS and ListenUFS at the same time for one
// client: DisconnectUFS clears the session state before it sends UFS_CLOSE, so
// a session that ListenUFS starts during the send can receive that UFS_CLOSE.
func (s *Server) DisconnectUFS(uuid string) error {
	s.clientLock.Lock()
	c, ok := s.clients[uuid]
	s.clientLock.Unlock()

	if !ok {
		return fmt.Errorf("no such client: %v", uuid)
	}

	// release the locks before I/O so ufsMessage never waits on a blocked send
	c.Lock()
	l, conn, done := c.ufsListener, c.ufsConn, c.ufsDone
	c.ufsListener, c.ufsConn, c.ufsDone = nil, nil, nil
	c.Unlock()

	if l == nil {
		return errors.New("ufs is not running")
	}

	m := &Message{
		Type:    MESSAGE_UFS,
		UUID:    uuid,
		UfsMode: UFS_CLOSE,
	}
	if err := c.sendMessage(m); err != nil {
		log.Error("unable to close: %v", err)
	}

	l.Close()

	if conn != nil {
		conn.Close()
	}

	// The goroutine of the session can still send UFS_CLOSE, which must not
	// reach the guest after the UFS_OPEN of the next session.
	if done != nil {
		<-done
	}

	return nil
}

func (c *client) ufsMessage(m *Message) {
	c.Lock()
	conn := c.ufsConn
	c.Unlock()

	if conn == nil {
		log.Debug("dropping ufs message for %v: no active connection", c.uuid)
		return
	}

	conn.Write(m.Tunnel)
}
