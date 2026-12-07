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

		if connLost(err) {
			log.Warn("server connection lost: resetting client")

			backoffIfRejected(tunnelStarted)

			// server connection lost, so reset client
			resetClient()
			return
		}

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
				go ron.Trunk(remote, client.UUID, sendMessage)
				tunnelStarted = true
			}
			log.Debug("handshake complete")

			// the server knows nothing of the old connection
			ufsReset()
			// replayPipes can block on a slow server. mux must go on reading
			// and keep its timeout, or it cannot see a lost connection.
			go replayPipes(s.done)

			go periodic(s.done)
			go commandHandler(s)
		case ron.MESSAGE_COMMAND:
			s.commands <- m.Commands
		case ron.MESSAGE_FILE:
			if m.File != nil && m.File.Update {
				if m.Error != "" {
					abortUpdate()
					log.Error("miniccc auto-update: %v", m.Error)
				} else if err := handleUpdateFile(m.File); err != nil {
					log.Error("miniccc auto-update: %v", err)
				}
			} else {
				s.files <- &m
			}
		case ron.MESSAGE_TUNNEL:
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
			err = fmt.Errorf("unknown message type: %v", m.Type)
		}
	}

	log.Info("mux exit: %v", err)
}

// connLost reports whether a read error means that the server connection is
// gone. sendMessage closes the connection when a write times out, so a closed
// connection counts too.
func connLost(err error) bool {
	return errors.Is(err, errTimeout) || errors.Is(err, io.EOF) ||
		errors.Is(err, net.ErrClosed) || errors.Is(err, os.ErrClosed)
}

func commandHandler(s *session) {
	for {
		// select picks at random among ready cases. A handler of a lost
		// connection stops before it takes a command that cannot get its files.
		select {
		case <-s.done:
			log.Debug("command handler exit")
			return
		default:
		}

		select {
		case commands := <-s.commands:
			var ids []int
			for k, _ := range commands {
				ids = append(ids, k)
			}
			sort.Ints(ids)

			for _, id := range ids {
				processCommand(commands[id], s)
			}
		case <-s.done:
			log.Debug("command handler exit")
			return
		}
	}
}
