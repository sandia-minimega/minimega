package main

import (
	"bytes"
	"encoding/gob"
	"errors"
	"fmt"
	"io"
	"maps"
	"reflect"
	"slices"
	"strings"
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

	heartbeat(nil)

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

	heartbeat(nil)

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

	handshake(nil)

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

// The heartbeat of a lost connection must not go out on the next connection.
// The server reads the first message of a connection as the handshake and
// drops its responses and tags.
func TestStaleHeartbeatStaysOffNewConnection(t *testing.T) {
	queueState(t)
	var buf bytes.Buffer
	setEncoder(gob.NewEncoder(&buf)) // the writer of the next connection

	lost := make(chan struct{})
	close(lost)
	heartbeat(lost)

	if buf.Len() != 0 {
		t.Fatal("heartbeat of a lost connection went out on the next one")
	}
	if len(client.Responses) != 1 || client.Tags["a"] != "old" || client.Tags["b"] != "keep" {
		t.Fatalf("state lost: %v %v", client.Responses, client.Tags)
	}
}

// allSent decodes all messages in buf. It fails the test for a message that
// the server refuses because of its size.
func allSent(t *testing.T, buf *bytes.Buffer) []*ron.Client {
	t.Helper()

	var res []*ron.Client

	dec := gob.NewDecoder(buf)
	for buf.Len() != 0 {
		before := buf.Len()

		var m ron.Message
		if err := dec.Decode(&m); err != nil {
			t.Fatal(err)
		}
		if n := before - buf.Len(); n > ron.MaxMessageSize {
			t.Fatalf("message %d has %d bytes, more than the limit of the server", len(res)+1, n)
		}
		res = append(res, m.Client)
	}

	return res
}

// A queue that is larger than one message to the server must go out in more
// than one message, in order.
func TestHeartbeatSplitsQueue(t *testing.T) {
	large := strings.Repeat("x", maxOutput)

	for _, tt := range []struct {
		name      string
		responses int
		stdout    string
		tags      int
		value     string
		messages  int
	}{
		{name: "large responses", responses: 5, stdout: large, messages: 5},
		{name: "many responses", responses: ron.MaxResponses + 1, messages: 2},
		{name: "many tags", tags: ron.MaxListLen + 1, messages: 2},
		{name: "large tags", tags: 5, value: large[:60<<10], messages: 3},
		{name: "small queue", responses: 3, stdout: "x", tags: 3, messages: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			queueState(t)
			client.Responses = nil
			for i := 0; i < tt.responses; i++ {
				client.Responses = append(client.Responses, &ron.Response{ID: i, Stdout: tt.stdout})
			}
			client.Tags = map[string]string{}
			for i := 0; i < tt.tags; i++ {
				client.Tags[fmt.Sprint(i)] = tt.value
			}

			var buf bytes.Buffer
			setEncoder(gob.NewEncoder(&buf))
			heartbeat(nil)

			sent := allSent(t, &buf)
			if len(sent) != tt.messages {
				t.Errorf("%d messages, want %d", len(sent), tt.messages)
			}

			next, tags := 0, map[string]bool{}
			for _, c := range sent {
				if len(c.Responses) > ron.MaxResponses || len(c.Tags) > ron.MaxListLen {
					t.Errorf("message with %d responses and %d tags is over the limits of the server", len(c.Responses), len(c.Tags))
				}
				for _, r := range c.Responses {
					if r.ID != next || len(r.Stdout) != len(tt.stdout) {
						t.Fatalf("response %d with %d bytes, want response %d with %d bytes", r.ID, len(r.Stdout), next, len(tt.stdout))
					}
					next++
				}
				for k := range c.Tags {
					tags[k] = true
				}
			}
			if next != tt.responses || len(tags) != tt.tags {
				t.Errorf("sent %d responses and %d tags, want %d and %d", next, len(tags), tt.responses, tt.tags)
			}
			if len(client.Responses) != 0 || len(client.Tags) != 0 {
				t.Errorf("%d responses and %d tags stay in the queue", len(client.Responses), len(client.Tags))
			}
		})
	}
}

// failAfter fails each write after the first n bytes.
type failAfter struct {
	buf *bytes.Buffer
	n   int
}

func (w *failAfter) Write(p []byte) (int, error) {
	if w.buf.Len() >= w.n {
		return 0, errors.New("broken pipe")
	}
	return w.buf.Write(p)
}

// When the connection breaks between the messages of a heartbeat, the queue
// keeps what did not go out, in order.
func TestHeartbeatFailureKeepsRest(t *testing.T) {
	queueState(t)
	client.Tags = map[string]string{}
	client.Responses = nil
	for i := 0; i < 3; i++ {
		client.Responses = append(client.Responses, &ron.Response{ID: i, Stdout: strings.Repeat("x", maxBatch)})
	}

	setEncoder(gob.NewEncoder(&failAfter{buf: new(bytes.Buffer), n: maxBatch}))
	heartbeat(nil)

	if len(client.Responses) != 2 || client.Responses[0].ID != 1 || client.Responses[1].ID != 2 {
		t.Fatalf("queue after the failure: %d responses, want responses 1 and 2", len(client.Responses))
	}
}

// The server refuses the whole message for one tag that it does not accept, so
// such a tag must not go out with the responses.
func TestHeartbeatDropsRefusedTags(t *testing.T) {
	queueState(t)
	client.Tags["large"] = strings.Repeat("v", 70000)
	client.Tags["new\nline"] = "v"
	client.Tags["nul"] = "v\x00"

	var buf bytes.Buffer
	setEncoder(gob.NewEncoder(&buf))
	heartbeat(nil)

	sent := allSent(t, &buf)
	if len(sent) != 1 || len(sent[0].Responses) != 1 {
		t.Fatalf("sent %+v, want one message with the response", sent)
	}
	if want := map[string]string{"a": "old", "b": "keep"}; !reflect.DeepEqual(sent[0].Tags, want) {
		t.Fatalf("sent tags %v, want %v", slices.Collect(maps.Keys(sent[0].Tags)), want)
	}
	if len(client.Tags) != 0 {
		t.Fatalf("%d tags stay in the queue", len(client.Tags))
	}
}

// The server refuses a large handshake. Processes run on after the refusal, so
// a handshake with their command lines could never work. The server needs the
// PIDs to warn about the processes that an auto-update kills.
func TestHandshakeSendsOnlyPIDs(t *testing.T) {
	queueState(t)
	newProcessTable(t, &Process{PID: 1, Command: []string{"sh", "-c", strings.Repeat("x", ron.MaxHandshakeSize)}})

	var buf bytes.Buffer
	setEncoder(gob.NewEncoder(&buf))
	handshake(nil)

	if n := buf.Len(); n > ron.MaxHandshakeSize {
		t.Errorf("the handshake has %d bytes, more than the limit of the server", n)
	}
	want := map[int]*ron.Process{1: {PID: 1}}
	if got := lastSent(t, &buf).Client.Processes; !reflect.DeepEqual(got, want) {
		t.Errorf("the handshake has %d processes, want PID 1 without its command line", len(got))
	}
}

// A heartbeat must keep the processes below the limits of the server.
func TestHeartbeatLimitsProcesses(t *testing.T) {
	queueState(t)

	const long = 20
	arg := strings.Repeat("x", ron.MaxMessageSize/long)
	var procs []*Process
	for pid := 1; pid <= ron.MaxProcesses+1; pid++ {
		p := &Process{PID: pid, Command: []string{"sleep"}}
		if pid <= long {
			p.Command = append(p.Command, arg)
		}
		procs = append(procs, p)
	}
	newProcessTable(t, procs...)

	var buf bytes.Buffer
	setEncoder(gob.NewEncoder(&buf))
	heartbeat(nil)

	sent := allSent(t, &buf)
	if len(sent) != 1 {
		t.Fatalf("%d messages, want 1", len(sent))
	}
	got := sent[0].Processes
	if len(got) != ron.MaxProcesses || got[1] == nil || got[long+1] == nil {
		t.Fatalf("heartbeat has %d processes, want the first %d", len(got), ron.MaxProcesses)
	}
	if cmd := got[1].Command; len(cmd) != 2 || cmd[1] != arg {
		t.Errorf("process 1 lost its command line: %.40q", cmd)
	}
	if cmd := got[long].Command; !reflect.DeepEqual(cmd, []string{"[command line too long]"}) {
		t.Errorf("command line of process %d = %.40q, want a note", long, cmd)
	}
	if cmd := got[long+1].Command; !reflect.DeepEqual(cmd, []string{"sleep"}) {
		t.Errorf("command line of process %d = %.40q, want sleep", long+1, cmd)
	}
}

// A guest with more addresses, tags, and processes than fit in a handshake must
// still connect.
func TestHandshakeLimitsLists(t *testing.T) {
	queueState(t)
	client.IPs, client.MACs, client.Tags = nil, nil, map[string]string{}
	for i := 0; i <= ron.MaxListLen; i++ {
		client.IPs = append(client.IPs, fmt.Sprintf("2001:db8:1111:2222:3333:4444:5555:%04x", i))
		client.MACs = append(client.MACs, fmt.Sprintf("80:00:02:08:fe:80:00:00:00:00:00:00:f4:52:14:03:00:7b:%02x:%02x", i>>8, i&0xff))
		client.Tags[fmt.Sprint(i)] = strings.Repeat("v", 1000)
	}
	var procs []*Process
	for i := 0; i <= ron.MaxProcesses; i++ {
		procs = append(procs, &Process{PID: 1<<30 + i, Command: []string{"sleep"}})
	}
	newProcessTable(t, procs...)

	c := clientInfo()
	if len(c.IPs) != ron.MaxListLen || len(c.MACs) != ron.MaxListLen || c.IPs[0] != client.IPs[0] {
		t.Fatalf("%d IPs and %d MACs, want the first %d", len(c.IPs), len(c.MACs), ron.MaxListLen)
	}

	c.Tags = ron.FitTags(client.Tags)
	c.Processes = processPIDs()
	if len(c.Processes) != maxHandshakePIDs {
		t.Errorf("%d processes, want %d", len(c.Processes), maxHandshakePIDs)
	}

	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(&ron.Message{Type: ron.MESSAGE_CLIENT, Client: c}); err != nil {
		t.Fatal(err)
	}
	if n := buf.Len(); n > ron.MaxHandshakeSize {
		t.Errorf("the handshake has %d bytes, more than the limit of the server", n)
	}
}

type closeBuffer struct{ bytes.Buffer }

func (*closeBuffer) Close() error { return nil }

// The handshake is the first message of a connection. The server rejects a
// connection that starts with another message, such as the pipe output of a
// command that still runs.
func TestHandshakeIsFirstMessage(t *testing.T) {
	queueState(t)
	buf := &closeBuffer{}
	setWriter(buf)

	pipe := &ron.Message{Type: ron.MESSAGE_PIPE, Pipe: "p"}
	if err := sendMessage(pipe); !errors.Is(err, errNotConnected) {
		t.Fatalf("message before the handshake: %v", err)
	}
	if buf.Len() != 0 {
		t.Fatal("message went out before the handshake")
	}

	handshake(nil)
	if m := lastSent(t, &buf.Buffer); m.Type != ron.MESSAGE_CLIENT {
		t.Fatalf("first message is %v", m.Type)
	}

	if err := sendMessage(pipe); err != nil {
		t.Fatalf("message after the handshake: %v", err)
	}
	if buf.Len() == 0 {
		t.Fatal("message after the handshake did not go out")
	}
}

// A handshake that fails leaves the connection closed for other messages.
func TestFailedHandshakeKeepsGate(t *testing.T) {
	queueState(t)
	setWriter(failConn{})

	handshake(nil)
	if err := sendMessage(&ron.Message{Type: ron.MESSAGE_PIPE}); !errors.Is(err, errNotConnected) {
		t.Fatalf("message after a failed handshake: %v", err)
	}
}

type failConn struct{ failWriter }

func (failConn) Read([]byte) (int, error) { return 0, errors.New("broken pipe") }
func (failConn) Close() error             { return nil }

// periodic reads the time of the last heartbeat while other code sends
// heartbeats. The race detector fails the test if the read has no lock.
func TestPeriodicReadsLastHeartbeatUnderLock(t *testing.T) {
	queueState(t)
	setEncoder(gob.NewEncoder(io.Discard))

	old := HeartbeatRate
	HeartbeatRate = time.Millisecond
	t.Cleanup(func() { HeartbeatRate = old })

	done := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		periodic(done)
		close(finished)
	}()

	for i := 0; i < 200; i++ {
		heartbeat(nil)
		time.Sleep(time.Millisecond)
	}

	close(done)
	<-finished
}
