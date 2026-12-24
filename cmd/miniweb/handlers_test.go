// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	"github.com/sandia-minimega/minimega/v2/pkg/miniclient"
)

var registerIndex sync.Once

// serve runs a request through the global mux with the index and a stub VMs page.
func serve(t *testing.T, method, target string) *httptest.ResponseRecorder {
	t.Helper()
	registerIndex.Do(func() {
		mux.HandleFunc("/", indexHandler)
		mux.HandleFunc("/vms", func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte("vms namespace=" + r.URL.Query().Get("namespace")))
		})
		mux.HandleFunc("/files/", func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte("files"))
		})
	})

	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(method, target, nil))
	return w
}

func TestIndexRedirects(t *testing.T) {
	for _, tc := range []struct{ path, want string }{
		{"/", "/vms"},
		{"/live", "/live/"},
		{"/live/", "/live/vms"},
		{"/?namespace=a%20b", "/a%20b/vms"},
		{"/?namespace=vms", "/vms/vms"},
		// a namespace named like a route keeps the query form
		{"/?namespace=files", "/vms?namespace=files"},
	} {
		w := serve(t, http.MethodGet, tc.path)
		if w.Code != http.StatusFound || w.Header().Get("Location") != tc.want {
			t.Errorf("GET %v = %v %q, want 302 %q", tc.path, w.Code, w.Header().Get("Location"), tc.want)
		}
	}
}

func TestIndexNamespacePrefix(t *testing.T) {
	w := serve(t, http.MethodGet, "/live/vms")
	if got := w.Body.String(); w.Code != http.StatusOK || got != "vms namespace=live" {
		t.Errorf("GET /live/vms = %v %q", w.Code, got)
	}

	// a namespace in both the path and the query is rejected
	if w := serve(t, http.MethodGet, "/live/vms?namespace=other"); w.Code != http.StatusNotFound {
		t.Errorf("GET /live/vms?namespace=other = %v, want 404", w.Code)
	}
}

func TestVmsPathWithFixedNamespace(t *testing.T) {
	old := *f_namespace
	*f_namespace = "fixed"
	defer func() { *f_namespace = old }()

	r := httptest.NewRequest(http.MethodGet, "/?namespace=live", nil)
	if got := vmsPath(r); got != "/vms" {
		t.Errorf("vmsPath with -namespace = %q, want /vms", got)
	}
}

func TestConsoleUnknownPtyDoesNotDeadlock(t *testing.T) {
	// a missing pty used to return with ptyMu held, hanging every later request
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 2; i++ {
			w := httptest.NewRecorder()
			consoleHandler(w, httptest.NewRequest(http.MethodGet, "/console/999999/size?rows=24&cols=80", nil))
			if w.Code != http.StatusNotFound {
				t.Errorf("request %v: code = %v, want 404", i, w.Code)
			}
		}
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("consoleHandler deadlocked on an unknown pty")
	}
}

func TestVmHandlerControlNeedsPost(t *testing.T) {
	for _, path := range []string{"/vm/foo/start", "/vm/foo/stop", "/vm/foo/kill", "/vm/foo"} {
		w := httptest.NewRecorder()
		vmHandler(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != http.StatusNotFound && w.Code != http.StatusBadRequest {
			t.Errorf("GET %v = %v, want 404 or 400", path, w.Code)
		}
	}
}

func TestVmHandlerControlUnreachable(t *testing.T) {
	// without a minimega to run the command, the action is not reported as done
	old := *f_base
	*f_base = t.TempDir()
	defer func() { *f_base = old }()

	w := httptest.NewRecorder()
	vmHandler(w, httptest.NewRequest(http.MethodPost, "/vm/foo/stop", nil))
	if w.Code != http.StatusBadGateway {
		t.Errorf("POST stop without minimega = %v %q, want 502", w.Code, w.Body.String())
	}
}

// fakeMM records the commands that miniweb sends to a fake minimega.
type fakeMM struct {
	mu   sync.Mutex
	cmds []string
}

// take returns the commands since the last call.
func (f *fakeMM) take() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	cmds := f.cmds
	f.cmds = nil
	return cmds
}

// fakeMinimega points miniweb at a fake minimega, which answers each command with
// the responses of answer. After a response with More set, the next one follows.
// With no last response, minimega closes the connection.
func fakeMinimega(t testing.TB, answer func(cmd string) []miniclient.Response) *fakeMM {
	t.Helper()

	f := &fakeMM{}
	dir := t.TempDir()
	l, err := net.Listen("unix", filepath.Join(dir, "minimega"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })

	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				dec, enc := json.NewDecoder(c), json.NewEncoder(c)
				for {
					var req miniclient.Request
					if dec.Decode(&req) != nil {
						return
					}
					f.mu.Lock()
					f.cmds = append(f.cmds, req.Command)
					f.mu.Unlock()

					done := false
					for _, resp := range answer(req.Command) {
						if enc.Encode(resp) != nil {
							return
						}
						done = !resp.Status && !resp.More
					}
					if !done {
						return
					}
				}
			}()
		}
	}()

	old := *f_base
	*f_base = dir
	t.Cleanup(func() { *f_base = old })

	return f
}

// text returns the only response of a command, with the given text.
func text(s string) []miniclient.Response {
	return []miniclient.Response{{Resp: minicli.Responses{{Host: "h", Response: s}}, Rendered: s}}
}

// failure returns the only response of a command, with the given error.
func failure(s string) []miniclient.Response {
	return []miniclient.Response{{Resp: minicli.Responses{{Host: "h", Error: s}}}}
}

// table returns the only response of a command, with the given rows.
func table(header []string, rows ...[]string) []miniclient.Response {
	return []miniclient.Response{{Resp: minicli.Responses{{Host: "h", Header: header, Tabular: rows}}}}
}

// An error response with More=true makes screenshotHandler return early. Without
// drain, the goroutine of run does not end, and goleak finds it.
func TestScreenshotHandlerEarlyReturnKeepsConnectionUsable(t *testing.T) {
	fakeMinimega(t, func(cmd string) []miniclient.Response {
		if strings.Contains(cmd, "screenshot") {
			return append([]miniclient.Response{{Resp: minicli.Responses{{Error: "boom"}}, More: true}}, text("ok")...)
		}
		return text("ok")
	})

	oldRunTabular := runTabularFunc
	t.Cleanup(func() { runTabularFunc = oldRunTabular })
	runTabularFunc = func(*Command) []map[string]string {
		return []map[string]string{{"type": "kvm"}}
	}

	rec := httptest.NewRecorder()
	screenshotHandler(rec, httptest.NewRequest(http.MethodGet, "/vm/a/screenshot.png", nil), "a")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}

	done := make(chan string, 1)
	go func() {
		var out string
		for r := range run(&Command{Command: "version"}) {
			out += r.Resp[0].Response
		}
		done <- out
	}()
	select {
	case out := <-done:
		if out != "ok" {
			t.Fatalf("second command = %q, want ok", out)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("second command hung: connection lock still held by abandoned Run")
	}
}

// After minimega drops the connection mid-command, the next run() must redial.
func TestRunRedialsAfterServerDisconnect(t *testing.T) {
	fakeMinimega(t, func(cmd string) []miniclient.Response {
		if strings.Contains(cmd, "die") {
			return nil
		}
		return text("ok")
	})

	for range run(&Command{Command: "die"}) {
	}

	var out string
	for r := range run(&Command{Command: "version"}) {
		out += r.Resp[0].Response
	}
	if out != "ok" {
		t.Fatalf("command after disconnect = %q, want ok", out)
	}
}

// A console whose websocket never connects must not leak the minimega
// -attach process or its pty.
func TestConsoleReapedWhenWebsocketNeverConnects(t *testing.T) {
	script := filepath.Join(t.TempDir(), "fake-minimega")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexec sleep 60\n"), 0755); err != nil {
		t.Fatal(err)
	}

	oldConsole, oldTimeout := *f_console, consoleAttachTimeout
	t.Cleanup(func() { *f_console, consoleAttachTimeout = oldConsole, oldTimeout })
	*f_console, consoleAttachTimeout = script, 200*time.Millisecond

	consoleHandler(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/console", nil))

	ptyMu.Lock()
	var pid int
	for p := range ptys {
		pid = p
	}
	ptyMu.Unlock()
	if pid == 0 {
		t.Fatal("console was not registered")
	}

	polltest.Until(t, fmt.Sprintf("console %v to unregister and exit", pid), func() bool {
		ptyMu.Lock()
		n := len(ptys)
		ptyMu.Unlock()
		return n == 0 && syscall.Kill(pid, 0) != nil
	})
}
