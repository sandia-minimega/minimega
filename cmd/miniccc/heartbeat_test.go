package main

import (
	"bytes"
	"encoding/gob"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/ron"
)

type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

// queueState puts one response and two tags in the client queue and clears
// them again when the test ends.
func queueState(t *testing.T) {
	t.Helper()

	client.Lock()
	client.Responses = []*ron.Response{{ID: 1}}
	client.Tags = map[string]string{"a": "old", "b": "keep"}
	client.lastHeartbeat = time.Time{}
	client.Unlock()

	t.Cleanup(func() {
		setEncoder(nil)
		client.Lock()
		client.Responses = nil
		client.Tags = nil
		client.Unlock()
	})
}

// A failed heartbeat must not lose the command output and tags it carried.
func TestHeartbeatFailureRestoresState(t *testing.T) {
	queueState(t)
	setEncoder(gob.NewEncoder(failWriter{}))

	heartbeat()

	if len(client.Responses) != 1 || client.Responses[0].ID != 1 {
		t.Fatalf("responses lost: %v", client.Responses)
	}
	if client.Tags["a"] != "old" || client.Tags["b"] != "keep" {
		t.Fatalf("tags lost: %v", client.Tags)
	}
	if !client.lastHeartbeat.IsZero() {
		t.Fatal("failed heartbeat counted as sent")
	}
}

// The responses of a failed send go back before newer ones.
func TestRequeueKeepsResponseOrder(t *testing.T) {
	queueState(t)

	client.Responses = []*ron.Response{{ID: 2}}
	client.Tags = map[string]string{}

	requeue(&ron.Client{
		Responses: []*ron.Response{{ID: 1}},
		Tags:      map[string]string{"a": "old", "b": "keep"},
	})

	if len(client.Responses) != 2 || client.Responses[0].ID != 1 || client.Responses[1].ID != 2 {
		t.Fatalf("responses not in order: %v", client.Responses)
	}
	if client.Tags["a"] != "old" || client.Tags["b"] != "keep" {
		t.Fatalf("unexpected tags: %v", client.Tags)
	}
}

func lastSent(t *testing.T, buf *bytes.Buffer) *ron.Message {
	t.Helper()

	var m ron.Message
	if err := gob.NewDecoder(buf).Decode(&m); err != nil {
		t.Fatal(err)
	}
	return &m
}

// A good heartbeat carries the queued state and empties the queue.
func TestHeartbeatSendsState(t *testing.T) {
	queueState(t)
	var buf bytes.Buffer
	setEncoder(gob.NewEncoder(&buf))

	heartbeat()

	m := lastSent(t, &buf)
	if len(m.Client.Responses) != 1 || m.Client.Tags["a"] != "old" {
		t.Fatalf("heartbeat missing state: %+v", m.Client)
	}
	if len(client.Responses) != 0 || len(client.Tags) != 0 {
		t.Fatalf("queue not emptied: %v %v", client.Responses, client.Tags)
	}
	if client.lastHeartbeat.IsZero() {
		t.Fatal("lastHeartbeat not set")
	}
}

// The server ignores the responses in the handshake, so the handshake leaves
// them queued for the next heartbeat. It filters the first commands by the
// tags in the handshake and records them at the next heartbeat, so the tags
// go in the handshake and stay queued.
func TestHandshakeKeepsState(t *testing.T) {
	queueState(t)
	var buf bytes.Buffer
	setEncoder(gob.NewEncoder(&buf))

	handshake()

	m := lastSent(t, &buf)
	if len(m.Client.Responses) != 0 || !reflect.DeepEqual(m.Client.Tags, client.Tags) || len(client.Tags) == 0 {
		t.Fatalf("handshake state: %+v", m.Client)
	}
	if len(client.Responses) != 1 || client.Tags["a"] != "old" {
		t.Fatalf("queue changed: %v %v", client.Responses, client.Tags)
	}
}

// addTag can run before the first heartbeat now that the handshake leaves the
// tag map alone, so NewClient must create it.
func TestNewClientMakesTagMap(t *testing.T) {
	old := *f_uuid
	*f_uuid = "test"
	t.Cleanup(func() { *f_uuid = old; client.Tags = nil })

	NewClient()
	addTag("k", "v")

	if client.Tags["k"] != "v" {
		t.Fatalf("tag not set: %v", client.Tags)
	}
}
