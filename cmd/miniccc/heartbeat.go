// Copyright 2015-2023 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"maps"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/ron"
	"github.com/sandia-minimega/minimega/v2/internal/version"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

const HeartbeatRate = 5 * time.Second

// periodically send the client heartbeat.
func periodic(done chan struct{}) {
	for {
		t := time.NewTimer(HeartbeatRate)

		select {
		case <-t.C:
			now := time.Now()
			if now.Sub(client.lastHeartbeat) > HeartbeatRate {
				// issue a heartbeat
				heartbeat()
			}

			sleep := HeartbeatRate - now.Sub(client.lastHeartbeat)
			// time.Sleep(sleep)
			t.Reset(sleep)
		case <-done:
			if !t.Stop() {
				<-t.C
			}

			log.Debug("stopping periodic heartbeat")

			return
		}
	}
}

// heartbeat sends the latest client info to the ron server.
func heartbeat() {
	sendClient(true)
}

// handshake sends the first client message of a connection. The server ignores
// the responses in it, so it carries none. They wait for the next heartbeat.
// The server can use the tags to filter the commands that it sends at once.
// They stay in the queue, because the server records them at the next
// heartbeat.
func handshake() {
	sendClient(false)
}

func sendClient(withState bool) {
	client.Lock()
	defer client.Unlock()

	updateNetworkInfo()

	log.Debug("sending heartbeat")

	c := &ron.Client{
		UUID:          client.UUID,
		Arch:          client.Arch,
		OS:            client.OS,
		Hostname:      client.Hostname,
		IPs:           client.IPs,
		MACs:          client.MACs,
		LastCommandID: client.LastCommandID,
		Version:       version.Revision,
		Capabilities:  client.Capabilities,
		SHA256:        client.SHA256,
		Processes:     make(map[int]*ron.Process),
	}

	for k, v := range client.Processes {
		c.Processes[k] = &ron.Process{
			PID:     v.PID,
			Command: v.Command,
		}
	}

	if withState {
		c.Responses = client.Responses
		client.Responses = []*ron.Response{}
		c.Tags = client.Tags
		client.Tags = make(map[string]string)
	} else {
		c.Tags = maps.Clone(client.Tags)
	}

	m := &ron.Message{
		Type:    ron.MESSAGE_CLIENT,
		UUID:    c.UUID,
		Client:  c,
		Version: "v1",
	}

	if err := sendMessage(m); err != nil {
		log.Error("heartbeat failed: %v", err)
		requeue(c)
		return
	}

	client.lastHeartbeat = time.Now()
}

// requeue puts the responses and tags of a failed send back in the queue.
// Assumes that the client lock is held.
func requeue(c *ron.Client) {
	client.Responses = append(c.Responses, client.Responses...)

	// the lock was held during the send, so the tag queue is still empty
	for k, v := range c.Tags {
		client.Tags[k] = v
	}
}
