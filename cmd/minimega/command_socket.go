// Copyright (2012) Sandia Corporation.
// Under the terms of Contract DE-AC04-94AL85000 with Sandia Corporation,
// the U.S. Government retains certain rights in this software.

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	"github.com/sandia-minimega/minimega/v2/pkg/miniclient"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// acceptRetryDelay is the pause after a failed accept on the command socket.
var acceptRetryDelay = time.Second

// commandSocketListen makes the command socket.
var commandSocketListen = net.Listen

// commandSocket is the listener of the command socket.
var commandSocket net.Listener

// commandSocketClosed refuses the new commands of the clients that are connected,
// and the next line of each script that runs.
var commandSocketClosed atomic.Bool

var errShuttingDown = errors.New("minimega is shutting down")

// socketQueueLimit is the size in bytes of the responses that can wait for a client
// of the command socket. Above it, the command waits for the client.
var socketQueueLimit = 64 << 20

func commandSocketStart() {
	l, err := commandSocketListen("unix", filepath.Join(*f_base, "minimega"))
	if err != nil {
		log.Fatal("commandSocketStart: %v", err)
	}

	commandSocket = l
	go commandSocketAccept(l)
}

// commandSocketClose refuses new clients and new commands. The clients that are
// connected see the end of minimega by the end of their connection, so it stays open.
func commandSocketClose() {
	commandSocketClosed.Store(true)

	if l, ok := commandSocket.(*net.UnixListener); ok {
		// the file keeps a second minimega from starting until commandSocketRemove
		l.SetUnlinkOnClose(false)
		l.Close()
	}
}

// commandSocketAccept handles each client of l until l closes.
func commandSocketAccept(l net.Listener) {
	for {
		conn, err := l.Accept()
		if errors.Is(err, net.ErrClosed) {
			return
		} else if err != nil {
			// without free descriptors, Accept fails at once each time
			log.Error("commandSocketStart: accept: %v", err)
			time.Sleep(acceptRetryDelay)
			continue
		}
		log.Debugln("client connected")

		go commandSocketHandle(conn)
	}
}

func commandSocketRemove() {
	f := filepath.Join(*f_base, "minimega")
	// nuke removes the base folder before the teardown
	if err := os.Remove(f); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Errorln(err)
	}
}

func commandSocketHandle(c net.Conn) {
	defer c.Close()

	// mu guards enc and inflight. The status goroutine checks inflight and
	// encodes under one hold, and the handler clears inflight and sends the
	// final response under one hold, so a status can never land after the
	// final response.
	var mu sync.Mutex
	var inflight bool
	enc := json.NewEncoder(c)
	dec := json.NewDecoder(c)
	done := make(chan struct{})

	// One status channel per connection, forwarded only while a command is
	// running so that stale updates don't corrupt the response stream.
	name := fmt.Sprintf("cmdsocket-%p", c)
	status := make(chan string, 16)
	addStatusMessageChannel(name, status)
	defer delStatusMessageChannel(name)

	go func() {
		for {
			select {
			case <-done:
				return
			case s := <-status:
				mu.Lock()
				if inflight {
					sendLocalStatus(enc, s)
				}
				mu.Unlock()
			}
		}
	}()

	var err error

	for err == nil {
		var r *miniclient.Request
		var cmd *minicli.Command

		r, err = readLocalRequest(dec)
		if err != nil {
			break
		}

		// check the plumbing
		if r.PlumbPipe != "" {
			reader := plumber.NewReader(r.PlumbPipe)
			writer := plumber.NewWriter(r.PlumbPipe)

			go func() {
				for {
					select {
					case <-reader.Done:
						return
					case line := <-reader.C:
						if err := enc.Encode(line); err != nil {
							if !strings.Contains(err.Error(), "write: broken pipe") {
								log.Errorln(err)
							}
							break
						}
					}
				}

			}()

			for err == nil {
				var line string
				err = dec.Decode(&line)
				if err != nil {
					break
				}

				if line != "" {
					writer <- line
				}
			}

			// stop the reader
			reader.Close()
			close(writer)

			break
		}

		// should have a command or suggestion but not both
		if (r.Command == "") == (r.Suggest == "") {
			resp := &minicli.Response{
				Host:  hostname,
				Error: "must specify either command or suggest",
			}
			err = sendLocalResp(enc, minicli.Responses{resp}, r.TTY)
			continue
		}

		// client wants a suggestion
		if r.Suggest != "" {
			err = sendLocalSuggest(enc, cliCompleter(r.Suggest))
			continue
		}

		if commandSocketClosed.Load() {
			err = sendLocalResp(enc, errResp(errShuttingDown), r.TTY)
			continue
		}

		r.Command = minicli.ExpandAliases(r.Command)

		// client specified a command
		cmd, err = minicli.Compile(r.Command)
		if err != nil {
			resp := &minicli.Response{
				Host:  hostname,
				Error: err.Error(),
			}
			err = sendLocalResp(enc, minicli.Responses{resp}, r.TTY)
			continue
		}

		// No command was returned, must have been a blank line or a comment
		// line. Either way, don't try to run a nil command.
		if cmd == nil {
			err = sendLocalResp(enc, nil, r.TTY)
			continue
		}

		// HAX: Don't record the read command
		if hasCommand(cmd, "read") {
			cmd.SetRecord(false)
		}

		mu.Lock()
		inflight = true
		mu.Unlock()

		// HAX: Work around so that we can add the more boolean.
		var prev miniclient.Response

		// Keep sending until we hit the first error, then just consume the
		// channel to ensure that we release any locks acquired by cmd.
		for resp := range queueResponses(runCommands(cmd), r.TTY) {
			if prev.Resp != nil && err == nil {
				prev.More = true
				mu.Lock()
				err = enc.Encode(&prev)
				mu.Unlock()
			} else if err != nil && len(resp.Resp) > 0 {
				log.Info("dropping resp from %v", resp.Resp[0].Host)
			}

			prev = resp
		}

		mu.Lock()
		inflight = false
		if err == nil {
			err = enc.Encode(&prev)
		}
		mu.Unlock()
	}

	close(done)

	// finally, log the error, if there was one
	if err == nil || err == io.EOF {
		log.Debugln("command client disconnected")
	} else if err != nil && strings.Contains(err.Error(), "write: broken pipe") {
		log.Infoln("command client disconnected without waiting for responses")
	} else if err != nil {
		log.Errorln(err)
	}
}

// queueResponses returns the responses of in, in order. Up to socketQueueLimit, it
// does not wait for the reader of the result: a client that stops reading must not
// block a command, which can hold locks. It makes the text of a response before the
// response waits, because a later command can change the output format.
func queueResponses(in <-chan minicli.Responses, tty bool) <-chan miniclient.Response {
	out := make(chan miniclient.Response)

	go func() {
		defer close(out)

		var queue []miniclient.Response
		var size int // of queue, in bytes
		for in != nil || len(queue) > 0 {
			recv := in
			if size > socketQueueLimit {
				recv = nil // blocks
			}

			var first miniclient.Response
			var send chan<- miniclient.Response // nil, which blocks, for an empty queue
			if len(queue) > 0 {
				first, send = queue[0], out
			}

			select {
			case resp, ok := <-recv:
				if ok {
					r := localResp(resp, tty)
					queue = append(queue, r)
					size += responseSize(r)
				} else {
					in = nil
				}
			case send <- first:
				queue = queue[1:]
				size -= responseSize(first)
			}
		}
	}()

	return out
}

// responseSize returns the size in bytes of the text and the file data of r.
func responseSize(r miniclient.Response) int {
	n := len(r.Rendered)
	for _, v := range r.Resp {
		if b, ok := v.Data.([]byte); ok {
			n += len(b)
		}
	}

	return n
}

func readLocalRequest(dec *json.Decoder) (*miniclient.Request, error) {
	var r miniclient.Request

	if err := dec.Decode(&r); err != nil {
		return nil, err
	}

	log.Debug("got request over socket: %v", r)

	return &r, nil
}

// localResp returns resp and its text for the client. Column width limits only
// apply when the client prints to a terminal.
func localResp(resp minicli.Responses, tty bool) miniclient.Response {
	var r miniclient.Response
	if resp != nil {
		r.Resp = resp
		if tty {
			r.Rendered = resp.String()
		} else {
			r.Rendered = resp.FullString()
		}
	}

	return r
}

// sendLocalResp sends resp to the client as the only response to its request.
func sendLocalResp(enc *json.Encoder, resp minicli.Responses, tty bool) error {
	r := localResp(resp, tty)

	return enc.Encode(&r)
}

func sendLocalSuggest(enc *json.Encoder, suggest []string) error {
	r := miniclient.Response{
		Suggest: suggest,
	}

	return enc.Encode(&r)
}

func sendLocalStatus(enc *json.Encoder, status string) error {
	r := miniclient.Response{
		Rendered: status,
		Status:   true,
	}

	return enc.Encode(&r)
}
