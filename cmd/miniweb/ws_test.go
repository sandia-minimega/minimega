// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/pkg/miniclient"
	"golang.org/x/net/websocket"
)

// serverGreeting is the first message of the fake VNC server.
const serverGreeting = "RFB 003.008\n"

// When the remote side closes, connectWsHandler closes the websocket, so the
// browser sees the end without a write of its own.
func TestConnectWsHandlerRemoteClose(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	go func() {
		c, err := l.Accept()
		if err != nil {
			return
		}
		c.Write([]byte(serverGreeting))
		c.Close()
	}()

	port := l.Addr().(*net.TCPAddr).Port
	readUntilClose(t, websocket.Handler(connectWsHandler("kvm", "127.0.0.1", port)), serverGreeting)
}

// When the pty closes, consoleWsHandler closes the websocket.
func TestConsoleWsHandlerRemoteClose(t *testing.T) {
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	syscall.CloseOnExec(fds[0])
	syscall.CloseOnExec(fds[1])
	tty := os.NewFile(uintptr(fds[0]), "tty")
	peer := os.NewFile(uintptr(fds[1]), "peer")

	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()

	ptyMu.Lock()
	ptys[cmd.Process.Pid] = tty
	ptyReapers[cmd.Process.Pid] = time.AfterFunc(time.Hour, func() {})
	ptyMu.Unlock()
	defer func() {
		ptyMu.Lock()
		delete(ptys, cmd.Process.Pid)
		delete(ptyReapers, cmd.Process.Pid)
		ptyMu.Unlock()
	}()

	go func() {
		peer.WriteString("$ ")
		peer.Close()
	}()

	readUntilClose(t, websocket.Handler(consoleWsHandler(tty, cmd.Process.Pid)), "$ ")

	// the handler unregisters the pty once it has stopped the process
	polltest.Until(t, "the handler to unregister the pty", func() bool {
		ptyMu.Lock()
		_, ok := ptys[cmd.Process.Pid]
		ptyMu.Unlock()
		return !ok
	})
}

// If the reaper already closed the pty and reaped the child, the pid may belong
// to another process by the time the websocket attaches, so consoleWsHandler
// must not signal it.
func TestConsoleWsHandlerReapedBeforeAttach(t *testing.T) {
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	tty := os.NewFile(uintptr(fds[0]), "tty")
	peer := os.NewFile(uintptr(fds[1]), "peer")
	defer peer.Close()

	// stands in for an unrelated process that got the reaped child's pid;
	// it is deliberately not in ptys
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()

	h := consoleWsHandler(tty, cmd.Process.Pid)
	handled := make(chan struct{})
	srv := httptest.NewServer(websocket.Handler(func(ws *websocket.Conn) {
		defer close(handled)
		h(ws)
	}))
	defer srv.Close()
	ws, err := websocket.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), "", srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()

	// the handler returns on its own; if it attached instead, it would sit in
	// io.Copy until the client goes away
	select {
	case <-handled:
	case <-time.After(2 * time.Second):
		ws.Close()
		<-handled
	}

	// the process must still be running (a killed child shows up as ESRCH or
	// "process already finished" here)
	if err := cmd.Process.Signal(syscall.Signal(0)); err != nil {
		t.Errorf("handler killed an unregistered pid: %v", err)
	}
}

// readUntilClose connects to h and reads the websocket until the server
// closes it. It checks that the data is want.
func readUntilClose(t *testing.T, h websocket.Handler, want string) {
	t.Helper()

	srv := httptest.NewServer(h)
	defer srv.Close()

	url := "ws" + strings.TrimPrefix(srv.URL, "http")
	ws, err := websocket.Dial(url, "", srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()

	ws.SetReadDeadline(time.Now().Add(5 * time.Second))

	got, err := io.ReadAll(ws)
	if err != nil {
		t.Fatalf("read websocket: %v (want EOF after the remote side closes)", err)
	}
	if string(got) != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// containerServer starts the server of main and a container c1, whose console sends
// back what it gets. It returns the address of the server.
func containerServer(t *testing.T) string {
	t.Helper()

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		c, err := l.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		io.Copy(c, c)
	}()

	setFlag(t, f_namespace, "")
	newRoutes(t)
	port := l.Addr().(*net.TCPAddr).Port
	fakeMinimega(t, func(string) []miniclient.Response {
		resp := table([]string{"name", "type", "vnc_port", "console_port"}, []string{"c1", "container", "0", strconv.Itoa(port)})
		resp[0].Resp[0].Host = "127.0.0.1"
		return resp
	})

	url, _ := startServer(t, newServer())
	return strings.Trim(strings.TrimPrefix(url, "http://"), "/")
}

// The terminal page of a container needs text frames.
func TestConnectContainer(t *testing.T) {
	addr := containerServer(t)

	w := do("GET", "/vm/c1/connect/", "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "xterm") {
		t.Errorf("GET /vm/c1/connect/ = %v, want the terminal page", w.Code)
	}

	ws, err := websocket.Dial("ws://"+addr+"/vm/c1/connect/ws", "", "http://"+addr)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	ws.SetDeadline(time.Now().Add(20 * time.Second))
	if _, err := io.WriteString(ws, "ls"); err != nil {
		t.Fatal(err)
	}

	var frame byte
	var got string
	codec := websocket.Codec{Unmarshal: func(data []byte, payloadType byte, _ any) error {
		got, frame = string(data), payloadType
		return nil
	}}
	if err := codec.Receive(ws, nil); err != nil {
		t.Fatal(err)
	}
	if got != "ls" || frame != websocket.TextFrame {
		t.Errorf("the console sent %q in a frame of type %v, want ls in a text frame", got, frame)
	}
}

// TestConnectNotReady checks a VM with no host or port, and one that is gone.
func TestConnectNotReady(t *testing.T) {
	for _, rows := range [][]map[string]string{
		nil,
		{{"name": "a1", "type": "kvm", "host": "", "vnc_port": "1"}},
		{{"name": "a1", "type": "kvm", "host": "h", "vnc_port": "0"}},
		{{"name": "a1", "type": "container", "host": "h", "console_port": ""}},
	} {
		old := runTabularFunc
		runTabularFunc = func(*Command) ([]map[string]string, error) { return rows, nil }

		w := httptest.NewRecorder()
		vmHandler(w, httptest.NewRequest("GET", "/vm/a1/connect/", nil))
		if w.Code != http.StatusNotFound {
			t.Errorf("connect with %v = %v, want 404", rows, w.Code)
		}
		runTabularFunc = old
	}
}

// When the VM does not listen, the websocket closes.
func TestConnectWsHandlerNoServer(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()

	readUntilClose(t, websocket.Handler(connectWsHandler("kvm", "127.0.0.1", port)), "")
}
