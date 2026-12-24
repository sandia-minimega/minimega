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
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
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

// startServer runs runServer with server on a loopback port, and returns the URL of
// the server and the channel that gets the result of runServer. The cleanup
// stops the server and waits for runServer.
func startServer(t *testing.T, server *http.Server) (string, <-chan error) {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	result := make(chan error, 1)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		result <- runServer(server, func() error { return server.Serve(ln) })
	}()
	t.Cleanup(func() {
		server.Close()
		polltest.Within(t, "runServer after Close", func() { <-finished })
	})

	return "http://" + ln.Addr().String() + "/", result
}

type getResult struct {
	body string
	err  error
}

// get sends a GET request in the background. It has no time limit: the cleanup
// of startServer ends it.
func get(t *testing.T, url string) <-chan getResult {
	t.Helper()

	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}

	result := make(chan getResult, 1)
	go func() {
		resp, err := client.Get(url)
		if err != nil {
			result <- getResult{err: err}
			return
		}
		defer resp.Body.Close()

		body, err := io.ReadAll(resp.Body)
		result <- getResult{body: string(body), err: err}
	}()

	return result
}

// A request that is open at SIGTERM must get its complete response before
// runServer returns nil.
func TestServeFinishesOpenRequest(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	shutdown := make(chan struct{})

	server := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, "first ")
			w.(http.Flusher).Flush()
			close(started)

			select {
			case <-release:
				io.WriteString(w, "second")
			case <-r.Context().Done():
			}
		}),
	}
	server.RegisterOnShutdown(func() { close(shutdown) })

	url, done := startServer(t, server)
	response := get(t, url)

	polltest.Within(t, "the request", func() { <-started })

	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}

	select {
	case <-shutdown:
	case err := <-done:
		t.Fatalf("runServer() = %v while a request was open", err)
	case <-time.After(10 * time.Second):
		t.Fatal("no shutdown after SIGTERM")
	}

	close(release)

	select {
	case got := <-response:
		if want := "first second"; got.err != nil || got.body != want {
			t.Errorf("open request got %q, %v, want %q, nil", got.body, got.err, want)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no response after the release of the request")
	}

	select {
	case err := <-done:
		if err != nil {
			t.Errorf("runServer() = %v, want nil", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("runServer did not return after the last response")
	}
}

// A request that stays open past shutdownTimeout must lose its connection, and
// runServer must still return nil.
func TestServeClosesStuckRequest(t *testing.T) {
	old := shutdownTimeout
	shutdownTimeout = 50 * time.Millisecond
	t.Cleanup(func() { shutdownTimeout = old })

	started := make(chan struct{})

	url, done := startServer(t, &http.Server{
		Handler: http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			close(started)
			<-r.Context().Done()
		}),
	})
	response := get(t, url)

	polltest.Within(t, "the request", func() { <-started })

	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}

	// less than the default shutdownTimeout
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("runServer() = %v, want nil", err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("runServer did not return after shutdownTimeout")
	}

	select {
	case got := <-response:
		if got.err == nil {
			t.Error("stuck request got a response, want an error")
		}
	case <-time.After(4 * time.Second):
		t.Error("runServer left the connection of the stuck request open")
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

// A client that did not finish its request held a connection forever.
func TestServeClosesSlowHeaders(t *testing.T) {
	checkConnCloses(t, &readHeaderTimeout, "GET / HTTP/1.1\r\n")
}

// A client that sent no request after its first one held a connection forever.
func TestServeClosesIdleConnection(t *testing.T) {
	checkConnCloses(t, &idleTimeout, "GET / HTTP/1.1\r\nHost: a\r\n\r\n")
}

// checkConnCloses shortens limit, sends data to the server, and checks that the
// server closes the connection.
func checkConnCloses(t *testing.T, limit *time.Duration, data string) {
	t.Helper()

	old := *limit
	*limit = 50 * time.Millisecond
	t.Cleanup(func() { *limit = old })

	url, _ := startServer(t, newServer())

	conn, err := net.Dial("tcp", strings.Trim(strings.TrimPrefix(url, "http://"), "/"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := io.WriteString(conn, data); err != nil {
		t.Fatal(err)
	}

	conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.ReadAll(conn); err != nil {
		t.Errorf("read after the time limit = %v, want the end of the connection", err)
	}
}
