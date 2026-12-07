package main

import (
	"encoding/gob"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/ron"
)

// After a command with stdin=<pipe> exits, miniccc must tell the server it is
// no longer reading the pipe; otherwise the server keeps routing data to a
// reader nobody drains.
func TestRunCommandClosesStdinReaderOnExit(t *testing.T) {
	serverConn, clientConn := net.Pipe()
	defer serverConn.Close()
	defer clientConn.Close()

	client.enc = gob.NewEncoder(clientConn)
	defer func() { client.enc = nil }()

	msgs := make(chan *ron.Message, 16)
	go func() {
		dec := gob.NewDecoder(serverConn)
		for {
			var m ron.Message
			if err := dec.Decode(&m); err != nil {
				return
			}
			msgs <- &m
		}
	}()

	runCommand(&ron.Command{Command: []string{"true"}, Stdin: "foo"})

	timeout := time.After(2 * time.Second)
	for {
		select {
		case m := <-msgs:
			if m.Pipe == "foo" && m.PipeMode == ron.PIPE_CLOSE_READER {
				return
			}
		case <-timeout:
			t.Fatal("no PIPE_CLOSE_READER sent after command exited")
		}
	}
}

// resetResponses empties the response queue when the test ends.
func resetResponses(t *testing.T) {
	t.Helper()

	t.Cleanup(func() {
		setEncoder(nil)
		client.Lock()
		client.Responses = nil
		client.Unlock()
	})
}

// If a file the command needs does not arrive, the command must not run and the
// operator must see the error.
func TestProcessCommandSkipsCommandWhenFileFails(t *testing.T) {
	setupFiles(t)
	resetResponses(t)
	setEncoder(nil)

	marker := filepath.Join(t.TempDir(), "ran")
	processCommand(&ron.Command{
		ID:        7,
		FilesSend: []string{"a"},
		Command:   []string{"touch", marker},
	}, newSession(nil))

	if _, err := os.Stat(marker); err == nil {
		t.Fatal("command ran although its file failed")
	}

	r := client.Responses[0]
	if r.ExitCode != -1 || !r.RecordExitCode || !strings.Contains(r.Stderr, "a") {
		t.Fatalf("failure not reported: %+v", r)
	}
}

// A file the command should send back must report failure in the response.
func TestProcessCommandReportsSendFailure(t *testing.T) {
	resetResponses(t)

	processCommand(&ron.Command{
		ID:        8,
		Command:   []string{"true"},
		FilesRecv: []string{"["}, // bad glob pattern
	}, newSession(nil))

	r := client.Responses[0]
	if r.ExitCode != -1 || !r.RecordExitCode || r.Stderr == "" {
		t.Fatalf("failure not reported: %+v", r)
	}
}

// A command that fails by itself keeps its own stderr next to the file error.
// The exit code is -1 for every transfer failure, as the help says.
func TestFailResponseKeepsStderr(t *testing.T) {
	r := &ron.Response{Stderr: "boom", ExitCode: 3}

	failResponse(r, errors.New("file x failed"))

	if r.Stderr != "boom\nfile x failed" || r.ExitCode != -1 || !r.RecordExitCode {
		t.Fatalf("unexpected response: %+v", r)
	}
}

// A command with no file trouble runs and reports its exit code.
func TestProcessCommandRunsCommand(t *testing.T) {
	resetResponses(t)

	marker := filepath.Join(t.TempDir(), "ran")
	processCommand(&ron.Command{
		ID:      9,
		Command: []string{"touch", marker},
	}, newSession(nil))

	if _, err := os.Stat(marker); err != nil {
		t.Fatal("command did not run")
	}

	r := client.Responses[0]
	if r.ExitCode != 0 || !r.RecordExitCode || r.Stderr != "" {
		t.Fatalf("unexpected response: %+v", r)
	}
}

// The connection test runs when the files arrived. It does not run, and does
// not hide the file error, when they did not.
func TestProcessCommandConnTest(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	test := &ron.ConnTest{Endpoint: "tcp://" + l.Addr().String(), Wait: time.Second}

	resetResponses(t)
	processCommand(&ron.Command{ID: 10, ConnTest: test}, newSession(nil))
	if r := client.Responses[0]; !strings.HasSuffix(r.Stdout, "| pass") {
		t.Fatalf("connection test did not run: %+v", r)
	}

	setupFiles(t)
	setEncoder(nil)
	processCommand(&ron.Command{ID: 11, ConnTest: test, FilesSend: []string{"a"}}, newSession(nil))
	if r := client.Responses[1]; r.Stdout != "" || r.Stderr == "" {
		t.Fatalf("connection test ran or hid the file error: %+v", r)
	}
}

// A handler of a lost connection must not take a command of the new
// connection. Each connection has its own queue.
func TestCommandHandlerKeepsOtherSessionCommands(t *testing.T) {
	resetResponses(t)

	oldS, newS := newSession(nil), newSession(nil)
	oldS.close()
	newS.commands <- map[int]*ron.Command{1: {ID: 1}}

	// select picks at random, so try more than once
	for i := 0; i < 50; i++ {
		commandHandler(oldS)
	}

	select {
	case <-newS.commands:
	default:
		t.Fatal("the old handler took the command of the new connection")
	}
}

// A handler of a lost connection stops before it takes a command.
func TestCommandHandlerExitsWhenDone(t *testing.T) {
	resetResponses(t)

	s := newSession(nil)
	s.close()

	// select picks at random, so try more than once
	for i := 0; i < 50; i++ {
		s.commands <- map[int]*ron.Command{1: {ID: 1}}
		commandHandler(s)

		select {
		case <-s.commands:
		default:
			t.Fatalf("handler took the command on try %v", i)
		}
	}
}

// A file that does not exist is a failure, not a success with nothing sent.
func TestProcessCommandReportsMissingSendFile(t *testing.T) {
	resetResponses(t)

	missing := filepath.Join(t.TempDir(), "nothing-here")
	processCommand(&ron.Command{ID: 9, FilesRecv: []string{missing}}, newSession(nil))

	r := client.Responses[0]
	if r.ExitCode != -1 || !strings.Contains(r.Stderr, missing) {
		t.Fatalf("missing file not reported: %+v", r)
	}
}
