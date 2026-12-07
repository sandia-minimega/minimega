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

		if errors.Is(err, errTimeout) || errors.Is(err, io.EOF) {
			log.Warn("server connection lost: resetting client")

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

			go periodic(done)
			go commandHandler(done)
		case ron.MESSAGE_COMMAND:
			dispatchCommands(m.Commands)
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
			err = fmt.Errorf("unknown message type: %v", m.Type)
		}
	}

	log.Info("mux exit: %v", err)
}

// killOnly reports whether a command only kills processes. It does no other
// work that must keep its place in the queue.
func killOnly(c *ron.Command) bool {
	return (c.PID != 0 || c.KillAll != "") &&
		len(c.Command) == 0 && len(c.FilesSend) == 0 && len(c.FilesRecv) == 0 && c.ConnTest == nil
}

// dispatchCommands queues the commands that the server sent. A command that
// only kills processes runs at once, in its own goroutine, so that a command
// that does not end cannot hold it back. A kill keeps its place in the queue
// if the same message has a command with a lower ID, because that command can
// start the process that the kill must find. The other commands keep their
// order.
func dispatchCommands(commands map[int]*ron.Command) {
	first := -1 // lowest ID of the commands that must wait
	for id, c := range commands {
		if !killOnly(c) && (first == -1 || id < first) {
			first = id
		}
	}

	queue := make(map[int]*ron.Command)
	for id, c := range commands {
		if killOnly(c) && (first == -1 || id < first) {
			go processCommand(c)
		} else {
			queue[id] = c
		}
	}

	if len(queue) != 0 {
		client.commandChan <- queue
	}
}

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
				processCommand(commands[id])
			}
		case <-done:
			log.Debug("command handler exit")
			return
		}
	}
}
