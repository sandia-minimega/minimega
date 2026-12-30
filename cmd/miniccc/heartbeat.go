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

// The server closes the connection for a message larger than
// ron.MaxMessageSize. With the largest possible response, of three times
// maxOutput, these limits keep each heartbeat below that size.
const (
	// maxBatch is the maximum size of the responses in one heartbeat, unless
	// the first one is larger. A message below ron.LargeMessageSize does not
	// wait for the large messages of other clients.
	maxBatch = ron.LargeMessageSize / 2

	// maxProcessList is the maximum size of the command lines of the
	// processes in one heartbeat.
	maxProcessList = 1 << 20

	// maxHandshakePIDs is the maximum number of processes in the handshake.
	// They fit in ron.MaxHandshakeSize together with the longest lists of
	// addresses and tags.
	maxHandshakePIDs = 1024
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
// handshake and drops its responses and tags. It sends more than one message
// if the queued responses and tags do not fit in one.
func heartbeat(done <-chan struct{}) {
	for sendClient(true, done) {
	}
}

// handshake sends the first client message of a connection. The server ignores
// the responses in it, so it carries none. They wait for the next heartbeat.
// The server can use the tags to filter the commands that it sends at once.
// They stay in the queue, because the server records them at the next
// heartbeat. The handshake leaves out the tags that the server refuses, and the
// command lines of the processes, which can be larger than the limit of the
// handshake. It sends the claimed UUID, not one that the host set on an earlier
// connection.
func handshake(done <-chan struct{}) {
	sendClient(false, done)
}

// sendClient sends the client info, with the queued state if withState is true.
// It reports whether the send worked and left some of that state in the queue.
func sendClient(withState bool, done <-chan struct{}) bool {
	client.Lock()
	defer client.Unlock()

	updateNetworkInfo()

	log.Debug("sending heartbeat")

	c := clientInfo()

	if withState {
		c.Processes = processList()
		c.Responses = takeResponses()
		c.Tags = takeTags()
	} else {
		c.UUID = client.claim
		c.Processes = processPIDs()
		c.Tags = ron.FitTags(client.Tags)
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

// clientInfo returns the client info for one message, without the queued
// state. It leaves out the addresses above the limit of the server. Assumes
// that the client lock is held.
func clientInfo() *ron.Client {
	return &ron.Client{
		UUID:          client.UUID,
		Arch:          client.Arch,
		OS:            client.OS,
		Hostname:      client.Hostname,
		IPs:           client.IPs[:min(len(client.IPs), ron.MaxListLen)],
		MACs:          client.MACs[:min(len(client.MACs), ron.MaxListLen)],
		LastCommandID: client.LastCommandID,
		Version:       version.Revision,
		Capabilities:  client.Capabilities,
		SHA256:        client.SHA256,
	}
}

// processList returns the processes for one heartbeat. A process whose command
// line does not fit keeps its PID. Assumes that the client lock is held.
func processList() map[int]*ron.Process {
	res := make(map[int]*ron.Process)

	size := 0
	for _, pid := range slices.Sorted(maps.Keys(client.Processes)) {
		if len(res) == ron.MaxProcesses {
			log.Warn("heartbeat has only %d of %d processes", len(res), len(client.Processes))
			break
		}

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

// processPIDs returns the processes for the handshake, without their command
// lines. The server can start an auto-update at the handshake, and it then warns
// about the processes that the update kills. Assumes that the client lock is
// held.
func processPIDs() map[int]*ron.Process {
	res := make(map[int]*ron.Process)

	pids := slices.Sorted(maps.Keys(client.Processes))
	for _, pid := range pids[:min(len(pids), maxHandshakePIDs)] {
		res[pid] = &ron.Process{PID: pid}
	}

	return res
}

// takeResponses takes the responses for one heartbeat from the queue, at least
// one if there are any. Assumes that the client lock is held.
func takeResponses() []*ron.Response {
	queue := client.Responses

	size, n := 0, 0
	for n < len(queue) && n < ron.MaxResponses {
		size += len(queue[n].Stdout) + len(queue[n].Stderr)
		if n > 0 && size > maxBatch {
			break
		}
		n++
	}

	client.Responses = append([]*ron.Response{}, queue[n:]...)

	return queue[:n:n]
}

// takeTags takes the tags for one heartbeat from the queue. It drops the tags
// that the server does not accept. Assumes that the client lock is held.
func takeTags() map[string]string {
	for k, v := range client.Tags {
		if !ron.ValidTag(k, v) {
			log.Error("dropped tag %.64q: the key or the value is too long or has invalid characters", k)
			delete(client.Tags, k)
		}
	}

	tags := ron.FitTags(client.Tags)
	for k := range tags {
		delete(client.Tags, k)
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
