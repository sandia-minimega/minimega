// Copyright 2015-2023 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"fmt"
	"math"
	"net"
	"sort"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/minitunnel"
	"github.com/sandia-minimega/minimega/v2/internal/ron"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// mux routes incoming messages from the server based on message type
func mux(done chan struct{}) {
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

			// An updated binary that gets here works, so the supervisor must
			// not restore the old one.
			clearUpdateMarker()

			go periodic(done)
			go commandHandler(done)
		case ron.MESSAGE_COMMAND:
			client.commandChan <- m.Commands
		case ron.MESSAGE_FILE:
			if m.File != nil && m.File.Update {
				if m.Error != "" {
					abortUpdate()
					log.Error("miniccc auto-update: %v", m.Error)
				} else if err := handleUpdateFile(m.File); err != nil {
					log.Error("miniccc auto-update: %v", err)
				}
			} else {
				client.fileChan <- &m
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
			// a newer server can send types that this agent does not know
			log.Warn("unknown message type: %v", m.Type)
		}
	}

	// Any read or tunnel error means that the connection is lost. A mux that
	// only returns leaves the agent connected to nothing.
	log.Warn("server connection lost (%v): resetting client", err)

	// A server that breaks each new connection must not make the agent dial
	// at full speed.
	time.Sleep(reconnectWait)
	resetClient()
}

// reconnectWait is the wait before the agent dials again after a lost
// connection.
var reconnectWait = time.Second

func commandHandler(done chan struct{}) {
	for {
		select {
		case commands := <-client.commandChan:
			var ids []int
			for k, _ := range commands {
				ids = append(ids, k)
			}
			sort.Ints(ids)

			for _, id := range ids {
				runGuarded(commands[id])
			}
		case <-done:
			log.Debug("command handler exit")
			return
		}
	}
}
