// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/iomeshage"
	"github.com/sandia-minimega/minimega/v2/internal/meshage"
	"github.com/sandia-minimega/minimega/v2/internal/nscapture"
	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

func TestMeshageClassify(t *testing.T) {
	table := func(rows, cols int) meshageResponse {
		var r meshageResponse
		for i := 0; i < rows; i++ {
			r.Tabular = append(r.Tabular, make([]string, cols))
		}
		return r
	}

	for _, tt := range []struct {
		name string
		body interface{}
		want meshage.Class
	}{
		{"command", meshageCommand{Command: minicli.Command{Original: "vm info"}}, meshage.Control},
		{"small response", table(10, 10), meshage.Control},
		{"large response", table(1000, 11), meshage.Bulk},
		{"small text response", meshageResponse{Response: minicli.Response{Response: strings.Repeat("x", meshageBulkBytes)}}, meshage.Control},
		{"large text response", meshageResponse{Response: minicli.Response{Response: strings.Repeat("x", meshageBulkBytes+1)}}, meshage.Bulk},
		{"large error", meshageResponse{Response: minicli.Response{Error: strings.Repeat("x", meshageBulkBytes+1)}}, meshage.Bulk},
		{"small data", meshageResponse{Response: minicli.Response{Data: make([]byte, meshageBulkBytes)}}, meshage.Control},
		{"large data", meshageResponse{Response: minicli.Response{Data: make([]byte, meshageBulkBytes+1)}}, meshage.Bulk},
		{"VM launch", meshageVMLaunch{}, meshage.Bulk},
		{"VM response", meshageVMResponse{}, meshage.Control},
		{"file", iomeshage.Message{}, meshage.Bulk},
		{"log", meshageLogMessage{}, meshage.Log},
		{"status", meshageStatusMessage{}, meshage.Control},
		{"capture batch", nscapture.Batch{}, meshage.Bulk},
		{"capture control", nscapture.Control{}, meshage.Control},
	} {
		if got := meshageClassify(tt.body); got != tt.want {
			t.Errorf("%v: class = %v, want %v", tt.name, got, tt.want)
		}
	}
}

// TestMeshageWire checks that the node classifies its messages, and that a
// reader takes the messages of each class.
func TestMeshageWire(t *testing.T) {
	chans := map[meshage.Class]chan *meshage.Message{
		meshage.Control: make(chan *meshage.Message),
		meshage.Bulk:    make(chan *meshage.Message),
		meshage.Log:     make(chan *meshage.Message),
	}
	t.Cleanup(func() {
		// the readers stop when the channels close
		for _, c := range chans {
			close(c)
		}
	})

	var node meshage.Node
	meshageWire(&node, func(class meshage.Class) <-chan *meshage.Message { return chans[class] })

	if node.Classify == nil {
		t.Error("the node does not classify its messages")
	} else if got := node.Classify(meshageLogMessage{}); got != meshage.Log {
		t.Errorf("class of a log message = %v, want %v", got, meshage.Log)
	}
	if node.Snoop == nil {
		t.Error("the node does not snoop on relayed messages")
	}

	for class, c := range chans {
		select {
		case c <- &meshage.Message{Body: meshageStatusMessage{}}:
		case <-time.After(5 * time.Second):
			t.Errorf("no reader takes the %v messages", class)
		}
	}
}

// TestMeshageLogWriterDrop checks that a full queue drops log lines and
// counts them, and that a stopped writer queues nothing.
func TestMeshageLogWriterDrop(t *testing.T) {
	w := &meshageLogWriter{
		dest:  "head",
		queue: make(chan meshageLogMessage, 1),
		stop:  make(chan struct{}),
	}

	line := []byte("2026/11/06 19:05:01 INFO vm.go:1: launching\n")
	w.log(line)
	w.log(line)
	w.log(line)

	if got := len(w.queue); got != 1 {
		t.Fatalf("queued %d lines, want 1", got)
	}
	if got := w.dropped.Load(); got != 2 {
		t.Errorf("dropped %d lines, want 2", got)
	}

	<-w.queue
	close(w.stop)
	w.log(line)
	if got := len(w.queue); got != 0 {
		t.Errorf("stopped writer queued %d lines, want 0", got)
	}
}

// TestMeshageLogWriterReportsDrop checks that the sender reports the number
// of dropped log lines one time, before the next line.
func TestMeshageLogWriterReportsDrop(t *testing.T) {
	sent := make(chan meshageLogMessage)
	w := &meshageLogWriter{
		queue: make(chan meshageLogMessage, 2),
		stop:  make(chan struct{}),
		send:  func(m meshageLogMessage) { sent <- m },
	}
	w.dropped.Store(3)
	w.queue <- meshageLogMessage{Log: "first"}
	w.queue <- meshageLogMessage{Log: "second"}

	done := make(chan struct{})
	go func() {
		defer close(done)
		w.sender()
	}()

	var got []meshageLogMessage
	for len(got) < 3 {
		select {
		case m := <-sent:
			got = append(got, m)
		case <-time.After(5 * time.Second):
			t.Fatalf("sent %v, want a report and 2 lines", got)
		}
	}
	close(w.stop)
	polltest.Within(t, "the stop of the sender", func() { <-done })

	if got[0].Level != log.WARN || !strings.Contains(got[0].Log, "dropped 3 log lines") {
		t.Errorf("first message = %v, want a warning for 3 dropped lines", got[0])
	}
	if got[1].Log != "first" || got[2].Log != "second" {
		t.Errorf("lines after the report = %q, %q, want first, second", got[1].Log, got[2].Log)
	}
}

// TestSetupMeshageLoggingReplacesWriter checks that a second setup stops the
// writer of the first, as when two log mesh commands run at the same time.
func TestSetupMeshageLoggingReplacesWriter(t *testing.T) {
	setTestHostname()

	// no log line reaches the writers, which have no mesh node
	oldLevel := logLevel
	logLevel = log.FATAL
	t.Cleanup(func() {
		stopMeshageLogging()
		logLevel = oldLevel
	})

	setup := func(node string) *meshageLogWriter {
		if err := setupMeshageLogging(node); err != nil {
			t.Fatal(err)
		}

		meshLogLock.Lock()
		defer meshLogLock.Unlock()

		return meshLogWriter
	}
	stopped := func(w *meshageLogWriter) bool {
		select {
		case <-w.stop:
			return true
		default:
			return false
		}
	}

	first := setup("head1")
	second := setup("head2")

	if !stopped(first) {
		t.Error("the writer of the first setup did not stop")
	}
	if stopped(second) {
		t.Error("the writer of the second setup stopped")
	}
	if node := getLogMeshNode(); node != "head2" {
		t.Errorf("log mesh node = %q, want head2", node)
	}
}

// TestStopMeshageLoggingConcurrent stops mesh logging from more than one
// goroutine at the same time. Each writer must stop one time only.
func TestStopMeshageLoggingConcurrent(t *testing.T) {
	for round := 0; round < 10; round++ {
		w := &meshageLogWriter{
			dest:  "head",
			queue: make(chan meshageLogMessage, 1),
			stop:  make(chan struct{}),
		}

		meshLogLock.Lock()
		meshLogWriter = w
		logMeshNode = "head"
		meshLogLock.Unlock()

		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				stopMeshageLogging()
				getLogMeshNode()
			}()
		}
		wg.Wait()

		select {
		case <-w.stop:
		default:
			t.Fatal("the writer did not stop")
		}
		if node := getLogMeshNode(); node != "" {
			t.Errorf("log mesh node = %q after stop, want empty", node)
		}

		meshLogLock.Lock()
		if meshLogWriter != nil {
			t.Error("writer is set after stop")
		}
		meshLogLock.Unlock()
	}
}

// Namespace.schedule adds resp.Response to the launched count, so a clean
// remote launch of N VMs must report N, as the local launch path does.
func TestMeshageLaunchResponseCountsVMs(t *testing.T) {
	resp := meshageLaunchResponse("remote", meshageVMResponse{Launched: 3})
	if n, _ := strconv.Atoi(resp.Response); n != 3 || resp.Error != "" {
		t.Errorf("want 3 launched and no error, got %#v", resp)
	}

	resp = meshageLaunchResponse("remote", meshageVMResponse{Launched: 2, Errors: []string{"vm failed"}})
	if n, _ := strconv.Atoi(resp.Response); n != 2 || resp.Error != "vm failed" {
		t.Errorf("want 2 launched and one error, got %#v", resp)
	}
}
