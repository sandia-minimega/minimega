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
	"time"

	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	"github.com/sandia-minimega/minimega/v2/pkg/miniclient"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// acceptRetryDelay is the pause after a failed accept on the command socket.
var acceptRetryDelay = time.Second

func commandSocketStart() {
	l, err := net.Listen("unix", filepath.Join(*f_base, "minimega"))
	if err != nil {
		log.Fatal("commandSocketStart: %v", err)
	}

	go commandSocketAccept(l)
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
	err := os.Remove(f)
	if err != nil {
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
			err = sendLocalResp(enc, minicli.Responses{resp}, false, r.TTY)
			continue
		}

		// client wants a suggestion
		if r.Suggest != "" {
			err = sendLocalSuggest(enc, cliCompleter(r.Suggest))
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
			err = sendLocalResp(enc, minicli.Responses{resp}, false, r.TTY)
			continue
		}

		// No command was returned, must have been a blank line or a comment
		// line. Either way, don't try to run a nil command.
		if cmd == nil {
			err = sendLocalResp(enc, nil, false, r.TTY)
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
		var prev minicli.Responses

		// Keep sending until we hit the first error, then just consume the
		// channel to ensure that we release any locks acquired by cmd.
		for resp := range runCommands(cmd) {
			if prev != nil && err == nil {
				mu.Lock()
				err = sendLocalResp(enc, prev, true, r.TTY)
				mu.Unlock()
			} else if err != nil && len(resp) > 0 {
				log.Info("dropping resp from %v", resp[0].Host)
			}

			prev = resp
		}

		mu.Lock()
		inflight = false
		if err == nil {
			err = sendLocalResp(enc, prev, false, r.TTY)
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

func readLocalRequest(dec *json.Decoder) (*miniclient.Request, error) {
	var r miniclient.Request

	if err := dec.Decode(&r); err != nil {
		return nil, err
	}

	log.Debug("got request over socket: %v", r)

	return &r, nil
}

// sendLocalResp sends resp to the client. Column width limits only apply when
// the client prints to a terminal.
func sendLocalResp(enc *json.Encoder, resp minicli.Responses, more, tty bool) error {
	r := miniclient.Response{
		More: more,
	}
	if resp != nil {
		r.Resp = resp
		if tty {
			r.Rendered = resp.String()
		} else {
			r.Rendered = resp.FullString()
		}
	}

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
