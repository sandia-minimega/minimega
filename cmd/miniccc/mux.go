// Copyright 2015-2023 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"sort"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/minitunnel"
	"github.com/sandia-minimega/minimega/v2/internal/ron"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// mux routes incoming messages from the server based on message type
func mux(s *session) {
	// start piping data to minitunnel and trunking it over the ron
	local, remote := net.Pipe()
	defer local.Close()
	defer remote.Close()

	go func() {
		if err := minitunnel.ListenAndServe(local); err != nil {
			log.Error("ListenAndServe: %v", err)
			// nobody reads local now, so end a write to remote
			local.Close()
		}
	}()

	tunnelStarted := false

	// Read messages from gob, mux message to the correct place
	var err error

	log.Debug("starting mux")

	for err == nil {
		var (
			m ron.Message
			d = time.Duration(math.Round(2.5 * ron.HEARTBEAT_RATE))
		)

		err = timeout(d*time.Second, func() (err error) {
			err = client.dec.Decode(&m)
			if err != nil {
				err = fmt.Errorf("decoding cc message: %w", err)
			}

			return
		})

		if err != nil {
			break
		}

		log.Debug("new message: %v", m.Type)

		switch m.Type {
		case ron.MESSAGE_CLIENT:
			// ACK of the handshake
			if client.UUID == "" && m.Client != nil && m.Client.UUID != "" {
				client.UUID = m.Client.UUID
				log.Debug("adopted serial-bound UUID: %v", client.UUID)
			}
			if !tunnelStarted {
				go func(uuid string) {
					ron.Trunk(remote, uuid, s.send)
					// nobody reads remote now, so end the writes to both ends
					remote.Close()
				}(client.UUID)
				tunnelStarted = true
			}
			log.Debug("handshake complete")

			// the server knows nothing of the old connection
			ufsReset()
			// replayPipes can block on a slow server. mux must go on reading
			// and keep its timeout, or it cannot see a lost connection.
			go replayPipes(s.done)

			go periodic(s.done)
			s.startHandler()
		case ron.MESSAGE_COMMAND:
			dispatchCommands(s, m.Commands)
		case ron.MESSAGE_FILE:
			err = fileMessage(s, &m)
		case ron.MESSAGE_TUNNEL:
			// the tunnel waits for a connection that does not read
			remote.SetWriteDeadline(time.Now().Add(writeTimeout))
			_, err = remote.Write(m.Tunnel)
		case ron.MESSAGE_PIPE:
			pipeMessage(&m)
		case ron.MESSAGE_UFS:
			ufsMessage(&m)
		case ron.MESSAGE_HEARTBEAT:
			// Don't need to do anything with these... they just get sent by the
			// server on a known frequency so the client can detect a loss of
			// connection when using the virtual serial port.
		default:
			// a newer server can send types that this agent does not know
			log.Warn("unknown message type: %v", m.Type)
		}
	}

	// Any read or tunnel error ends this connection. A mux that only returns
	// leaves the agent connected to nothing, so reset the client in all cases.
	if connLost(err) {
		log.Warn("server connection lost: resetting client")
	} else {
		log.Warn("server connection failed (%v): resetting client", err)
	}

	waitToRedial(s, tunnelStarted)
	resetClient()
}

// fileMessage gives a chunk of a file to the update or to the command handler
// of s. It fails when no command takes the chunks, because mux must not wait for
// good.
func fileMessage(s *session, m *ron.Message) error {
	if m.File != nil && m.File.Update {
		if m.Error != "" {
			abortUpdate()
			log.Error("miniccc auto-update: %v", m.Error)
		} else if err := handleUpdateFile(m.File); err != nil {
			log.Error("miniccc auto-update: %v", err)
		}
		return nil
	}

	if m.File == nil {
		log.Error("file message without a file: %v", m.Error)
		return nil
	}

	select {
	case s.files <- m:
		return nil
	case <-time.After(fileIdleTimeout):
		return fmt.Errorf("no command takes the chunks of file %v", m.File.Name)
	}
}

// waitToRedial ends s, then waits before the agent dials again. acked is true
// when the server accepted the connection.
func waitToRedial(s *session, acked bool) {
	// Stop the heartbeat and the command handler of this session before the
	// wait, so they cannot send on the failed connection.
	s.close()

	backoffIfRejected(acked)
	if acked {
		// A server that breaks each new connection must not make the agent
		// dial at full speed.
		time.Sleep(reconnectWait)
	}
}

// reconnectWait is the wait before the agent dials again after a connection
// that the server accepted fails.
var reconnectWait = time.Second

// killOnly reports whether a command only kills processes. It does no other
// work that must keep its place in the queue.
func killOnly(c *ron.Command) bool {
	return (c.PID != 0 || c.KillAll != "") &&
		len(c.Command) == 0 && len(c.FilesSend) == 0 && len(c.FilesRecv) == 0 && c.ConnTest == nil
}

// startsProcess reports whether c can start a process that a kill in the same
// message must find.
func startsProcess(c *ron.Command) bool {
	return len(c.Command) != 0
}

// killsTracked reports whether c kills one process that already runs. A
// command of the same message cannot be the one that starts it. The process
// table holds no PID 0 or -1.
func killsTracked(c *ron.Command) bool {
	client.Lock()
	defer client.Unlock()

	_, ok := client.Processes[c.PID]
	return ok
}

// dispatchCommands queues the commands that the server sent. A command that
// only kills processes runs at once, in its own goroutine, so that a command
// that does not end cannot hold it back. A kill keeps its place in the queue
// if the same message has a command with a lower ID that can start a process,
// because that command can start the process that the kill must find. A kill
// of a process that already runs never waits. The queued commands start after
// the kills dispatched before them end, so a kill does not find a process
// that a later command started. The other commands keep their order.
func dispatchCommands(s *session, commands map[int]*ron.Command) {
	// A copy of a command that waits in the queue does not run again, but a
	// kill after it must still wait for the process that it starts.
	copies := s.resentCopies(commands)

	var ids []int
	for id := range commands {
		ids = append(ids, id)
	}
	sort.Ints(ids)

	var kills, rest []*ron.Command
	started := false // a command with a lower ID can start a process
	for _, id := range ids {
		c := commands[id]
		started = started || startsProcess(c)

		if copies[id] {
			continue
		}
		if killOnly(c) && (!started || killsTracked(c)) {
			kills = append(kills, c)
		} else {
			rest = append(rest, c)
		}
	}

	if len(kills) != 0 {
		done := make(chan struct{})
		go func() {
			defer close(done)
			for _, c := range kills {
				processCommand(c, s)
			}
		}()
		s.kills = bothDone(s.kills, done)
	}

	var q []queued
	for _, c := range rest {
		q = append(q, queued{cmd: c, after: s.kills})
	}
	if len(q) != 0 {
		s.queue(q...)
	}
}

// bothDone returns a channel that is closed when a and b are closed. A nil a
// counts as closed.
func bothDone(a, b chan struct{}) chan struct{} {
	if a == nil {
		return b
	}

	c := make(chan struct{})
	go func() {
		<-a
		<-b
		close(c)
	}()

	return c
}

// connLost reports whether a read error means that the server connection is
// gone. sendMessage closes the connection when a write times out, so a closed
// connection counts too.
func connLost(err error) bool {
	return errors.Is(err, errTimeout) || errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) || // closed inside a message
		errors.Is(err, net.ErrClosed) || errors.Is(err, os.ErrClosed)
}

// commandHandler runs the queued commands of s one at a time. It first waits
// for the handlers of earlier sessions to stop, so the commands keep their
// order across a lost connection. It takes no command after the connection is
// lost. The handler of the next session runs the commands that did not start.
func commandHandler(s *session) {
	if s.prev != nil {
		<-s.prev.idle
		s.prev = nil // let the old sessions go
	}

	for {
		q, ok := s.next()
		if !ok {
			select {
			case <-s.ready:
				continue
			case <-s.done:
				log.Debug("command handler exit")
				return
			}
		}

		processCommand(q.cmd, s)
	}
}
