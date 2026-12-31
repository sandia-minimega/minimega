// Copyright 2015-2023 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"maps"
	"slices"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/ron"
	"github.com/sandia-minimega/minimega/v2/internal/version"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// HeartbeatRate is a variable so that tests can shorten it.
var HeartbeatRate = 5 * time.Second

// The server drops a connection that sends a message over ron.MaxMessageSize.
// These limits keep every heartbeat under that, even with the largest possible
// response (three times maxOutput).
const (
	// maxBatch caps the size of the responses, and of the tags, in one
	// heartbeat, unless a single one is larger.
	maxBatch = 512 << 10

	// maxProcessList caps the size of the process command lines in one
	// heartbeat.
	maxProcessList = 1 << 20
)

// lastBeat returns the time of the last good heartbeat.
func lastBeat() time.Time {
	client.Lock()
	defer client.Unlock()

	return client.lastHeartbeat
}

// periodically send the client heartbeat.
func periodic(done chan struct{}) {
	for {
		t := time.NewTimer(HeartbeatRate)

		select {
		case <-t.C:
			if time.Since(lastBeat()) > HeartbeatRate {
				// issue a heartbeat
				heartbeat(done)
			}
		case <-done:
			if !t.Stop() {
				<-t.C
			}

			log.Debug("stopping periodic heartbeat")

			return
		}
	}
}

// heartbeat sends the latest client info to the ron server, on the connection
// that done belongs to. A heartbeat of a lost connection fails. It must not be
// the first message of the next connection: the server reads that one as the
// handshake and drops its responses and tags. If the queued responses and tags
// don't fit in one message, it sends several.
func heartbeat(done <-chan struct{}) {
	for sendClient(true, done) {
	}
}

// handshake sends the first client message of a connection. The server ignores
// the responses in it, so it carries none. They wait for the next heartbeat.
// The server can use the tags to filter the commands that it sends at once.
// They stay in the queue, because the server records them at the next
// heartbeat. The handshake sends the claimed UUID, not one the host set on an
// earlier connection.
func handshake(done <-chan struct{}) {
	sendClient(false, done)
}

// sendClient also sends the queued responses and tags if withState is set. It
// returns true if that worked and some are still queued.
func sendClient(withState bool, done <-chan struct{}) bool {
	client.Lock()
	defer client.Unlock()

	updateNetworkInfo()

	log.Debug("sending heartbeat")

	c := clientInfo()
	c.Tags = nextTags()

	if withState {
		c.Responses = takeResponses()
		for k := range c.Tags {
			delete(client.Tags, k)
		}
	} else {
		c.UUID = client.claim
	}

	m := &ron.Message{
		Type:    ron.MESSAGE_CLIENT,
		UUID:    c.UUID,
		Client:  c,
		Version: "v1",
	}

	if err := sendOn(done, m); err != nil {
		log.Error("heartbeat failed: %v", err)
		if withState {
			requeue(c)
		}
		return false
	}

	client.lastHeartbeat = time.Now()

	return withState && len(client.Responses)+len(client.Tags) != 0
}

// clientInfo assumes that the client lock is held.
func clientInfo() *ron.Client {
	return &ron.Client{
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
		Processes:     processList(),
	}
}

// processList assumes that the client lock is held.
func processList() map[int]*ron.Process {
	res := make(map[int]*ron.Process)

	size := 0
	for _, pid := range slices.Sorted(maps.Keys(client.Processes)) {
		command := client.Processes[pid].Command

		n := 0
		for _, arg := range command {
			n += len(arg) + 8 // the encoding adds a few bytes
		}
		if size+n > maxProcessList {
			command = []string{"[command line too long]"}
		} else {
			size += n
		}

		res[pid] = &ron.Process{PID: pid, Command: command}
	}

	return res
}

// takeResponses removes the responses for one heartbeat from the queue, at
// least one if any are queued. Assumes that the client lock is held.
func takeResponses() []*ron.Response {
	queue := client.Responses

	size, n := 0, 0
	for n < len(queue) {
		size += len(queue[n].Stdout) + len(queue[n].Stderr) + 32 // about what the encoding adds
		if n > 0 && size > maxBatch {
			break
		}
		n++
	}

	client.Responses = append([]*ron.Response{}, queue[n:]...)

	return queue[:n:n]
}

// nextTags returns the queued tags for one message, at least one if any are
// queued. It drops the tags that the server would not store. Assumes that the
// client lock is held.
func nextTags() map[string]string {
	tags := make(map[string]string)

	size := 0
	for _, k := range slices.Sorted(maps.Keys(client.Tags)) {
		v := client.Tags[k]
		if !ron.ValidTag(k, v) || len(k)+len(v) > ron.MaxVMTagBytes {
			log.Error("dropped tag %.64q: too large or has invalid characters", k)
			delete(client.Tags, k)
			continue
		}

		size += len(k) + len(v) + 8 // the encoding adds a few bytes
		if len(tags) > 0 && size > maxBatch {
			break
		}
		tags[k] = v
	}

	return tags
}

// requeue puts the responses and tags of a failed send back in the queue.
// Assumes that the client lock is held.
func requeue(c *ron.Client) {
	client.Responses = append(c.Responses, client.Responses...)

	// the lock was held during the send, so the queue has no newer value
	for k, v := range c.Tags {
		client.Tags[k] = v
	}
}
