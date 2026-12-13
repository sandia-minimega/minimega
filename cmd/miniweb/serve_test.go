// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"syscall"
	"testing"
	"time"
)

// SIGTERM must shut the server down and make runServer return nil, so that
// main returns and a coverage build writes its counters. Without the handler,
// the signal ends the test process.
func TestServeStopsOnSIGTERM(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	server := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		}),
	}

	done := make(chan error, 1)
	go func() { done <- runServer(server, func() error { return server.Serve(ln) }) }()
	// on an early failure, Close ends runServer, so no goroutine outlives the test
	t.Cleanup(func() { server.Close() })

	transport := &http.Transport{DisableKeepAlives: true}
	t.Cleanup(transport.CloseIdleConnections)
	client := &http.Client{Timeout: 5 * time.Second, Transport: transport}
	url := "http://" + ln.Addr().String() + "/"

	// A response shows that runServer called listen, so the handler is in place.
	resp, err := client.Get(url)
	if err != nil {
		t.Fatalf("GET before SIGTERM: %v", err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()

	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runServer() = %v, want nil", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("runServer did not return after SIGTERM")
	}

	if resp, err := client.Get(url); err == nil {
		resp.Body.Close()
		t.Error("server still answers after SIGTERM")
	}
}

// A listen error must come back from runServer, so that main ends with
// log.Fatalln and a nonzero exit code.
func TestServeReturnsListenError(t *testing.T) {
	want := errors.New("listen failed")

	err := runServer(&http.Server{}, func() error { return want })
	if !errors.Is(err, want) {
		t.Fatalf("runServer() = %v, want %v", err, want)
	}
}
