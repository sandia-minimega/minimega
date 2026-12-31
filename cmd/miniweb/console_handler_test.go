// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bufio"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/net/websocket"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
)

// consoleRoutes serves the routes with the shell script as minimega.
func consoleRoutes(t *testing.T, script string) {
	t.Helper()

	fname := filepath.Join(t.TempDir(), "minimega")
	if err := os.WriteFile(fname, []byte("#!/bin/sh\n"+script+"\n"), 0755); err != nil {
		t.Fatal(err)
	}
	setFlag(t, f_console, fname)
	setFlag(t, f_namespace, "")
	newRoutes(t)
}

var consolePid = regexp.MustCompile(`var pid = "(\d+)"`)

// waitConsoleEnd waits until pid has no pty and no process.
func waitConsoleEnd(t *testing.T, pid int) {
	t.Helper()

	polltest.Until(t, fmt.Sprintf("console %v ends", pid), func() bool {
		ptyMu.Lock()
		_, ok := ptys[pid]
		ptyMu.Unlock()
		return !ok && syscall.Kill(pid, 0) != nil
	})
}

func TestConsole(t *testing.T) {
	consoleRoutes(t, `echo "args $*"; while read line; do stty size; done`)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	w := do("GET", "/console", "")
	m := consolePid.FindStringSubmatch(w.Body.String())
	if w.Code != http.StatusOK || m == nil {
		t.Fatalf("GET /console = %v with no pid", w.Code)
	}
	pid, _ := strconv.Atoi(m[1])

	ws, err := websocket.Dial("ws"+strings.TrimPrefix(srv.URL, "http")+"/console/"+m[1]+"/ws", "", srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	ws.SetDeadline(time.Now().Add(20 * time.Second))

	lines := bufio.NewScanner(ws)
	waitLine := func(want string) {
		t.Helper()
		for lines.Scan() {
			if strings.TrimSpace(lines.Text()) == want {
				return
			}
		}
		t.Fatalf("the console did not print %q: %v", want, lines.Err())
	}

	waitLine("args -attach")
	if w := do("POST", "/console/"+m[1]+"/size?rows=33&cols=77", ""); w.Code != http.StatusOK {
		t.Errorf("size = %v %q, want 200", w.Code, w.Body.String())
	}
	waitLine("33 77")

	ws.Close()
	waitConsoleEnd(t, pid)
}

// Bug: a second websocket shared the terminal of the first one, and the end of one
// ended both.
func TestConsoleSecondBrowser(t *testing.T) {
	consoleRoutes(t, `echo ready; while read line; do echo "got $line"; done`)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	pid := consolePid.FindStringSubmatch(do("GET", "/console", "").Body.String())[1]
	path := "/console/" + pid + "/ws"
	dial := func() (*websocket.Conn, error) {
		return websocket.Dial("ws"+strings.TrimPrefix(srv.URL, "http")+path, "", srv.URL)
	}

	status := func(want int) {
		t.Helper()
		resp, err := srv.Client().Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("GET %v with no websocket = %v, want %v", path, resp.StatusCode, want)
		}
	}

	// a request that is not a websocket does not take the console
	status(http.StatusBadRequest)

	ws, err := dial()
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	ws.SetDeadline(time.Now().Add(20 * time.Second))
	lines := bufio.NewScanner(ws)
	waitLine := func(want string) {
		t.Helper()
		for lines.Scan() {
			if strings.TrimSpace(lines.Text()) == want {
				return
			}
		}
		t.Fatalf("the console did not print %q: %v", want, lines.Err())
	}
	waitLine("ready")

	if ws2, err := dial(); err == nil {
		ws2.Close()
		t.Error("the console has a second websocket")
	}
	status(http.StatusConflict)

	// two requests can pass the check of the route at the same time
	n, _ := strconv.Atoi(pid)
	ptyMu.Lock()
	tty := ptys[n]
	ptyMu.Unlock()
	readUntilClose(t, websocket.Handler(consoleWsHandler(tty, n)), "")

	if _, err := ws.Write([]byte("still here\n")); err != nil {
		t.Fatal(err)
	}
	waitLine("got still here")

	ws.Close()
	waitConsoleEnd(t, n)
}

func TestConsoleErrors(t *testing.T) {
	consoleRoutes(t, "exit 0")

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	// a pipe has no window size
	const pid = 1 << 30
	ptyMu.Lock()
	ptys[pid] = w
	ptyMu.Unlock()
	t.Cleanup(func() {
		ptyMu.Lock()
		delete(ptys, pid)
		ptyMu.Unlock()
	})

	path := fmt.Sprintf("/console/%v/", pid)
	for _, tc := range []struct {
		target string
		status int
	}{
		{"/console/1", http.StatusBadRequest},
		{"/console/a/ws", http.StatusBadRequest},
		{"/console/1/ws", http.StatusNotFound},
		{"/console/1/ws?a=%zz", http.StatusBadRequest},
		{path + "size", http.StatusBadRequest},
		{path + "size?rows=24&cols=65536", http.StatusBadRequest},
		{path + "size?rows=24&cols=80", http.StatusInternalServerError},
		// a route that does not exist gave 200
		{path + "x", http.StatusNotFound},
	} {
		if w := do("POST", tc.target, ""); w.Code != tc.status {
			t.Errorf("POST %v = %v %q, want %v", tc.target, w.Code, w.Body.String(), tc.status)
		}
	}

	// after the failure, the handler sent a line to the console
	w.Close()
	var buf [8]byte
	if n, _ := r.Read(buf[:]); n != 0 {
		t.Errorf("the console got %q after a failed resize", buf[:n])
	}
}

// A console that did not start gave 200 and an empty page.
func TestConsoleStartError(t *testing.T) {
	consoleRoutes(t, "")
	*f_console += "-missing"

	w := do("GET", "/console", "")
	if w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), "unable to start the console") {
		t.Errorf("GET /console = %v %q, want 500", w.Code, w.Body.String())
	}
}

// lockWriter reports whether ptyMu is free during each write.
type lockWriter struct {
	*httptest.ResponseRecorder
	held bool
}

func (w *lockWriter) Write(b []byte) (int, error) {
	if ptyMu.TryLock() {
		ptyMu.Unlock()
	} else {
		w.held = true
	}
	return w.ResponseRecorder.Write(b)
}

// A browser that read the page slowly blocked each other console.
func TestConsolePageHoldsNoLock(t *testing.T) {
	old := consoleAttachTimeout
	consoleAttachTimeout = 50 * time.Millisecond
	t.Cleanup(func() { consoleAttachTimeout = old })
	consoleRoutes(t, "exec sleep 60")

	w := &lockWriter{ResponseRecorder: httptest.NewRecorder()}
	mux.ServeHTTP(w, httptest.NewRequest("GET", "/console", nil))
	if w.held {
		t.Error("the handler holds ptyMu while it writes the page")
	}

	m := consolePid.FindStringSubmatch(w.Body.String())
	if m == nil {
		t.Fatal("the page has no pid")
	}
	pid, _ := strconv.Atoi(m[1])
	waitConsoleEnd(t, pid)
}
