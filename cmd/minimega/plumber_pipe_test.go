// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/internal/miniplumber"
	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/pkg/miniclient"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// The environment of the helper process that startPipeHelper starts.
const (
	pipeHelperEnv     = "MM_TEST_PIPE_HELPER" // "1" runs pipeMMHandler in place of the tests
	pipeHelperBaseEnv = "MM_TEST_PIPE_BASE"   // the value of -base
	pipeHelperPipeEnv = "MM_TEST_PIPE_NAME"   // the value of -pipe
	pipeHelperFDsEnv  = "MM_TEST_PIPE_NO_FDS" // "1" leaves one free fd, for the dial
)

// pipeHelperTimeout bounds the wait for the connection of the helper, a
// race-enabled copy of this test binary, and each read and write on it.
const pipeHelperTimeout = 30 * time.Second

// runPipeHelper runs as the minimega -pipe process when startPipeHelper
// started this test binary. Otherwise it returns at once.
func runPipeHelper() {
	if os.Getenv(pipeHelperEnv) != "1" {
		return
	}

	*f_base = os.Getenv(pipeHelperBaseEnv)
	*f_pipe = os.Getenv(pipeHelperPipeEnv)

	log.AddLogger("stderr", os.Stderr, log.ERROR, false)

	if os.Getenv(pipeHelperFDsEnv) == "1" {
		if err := leaveOneFD(); err != nil {
			fmt.Fprintln(os.Stderr, "pipe helper:", err)
			os.Exit(3)
		}
	}

	pipeMMHandler()

	os.Exit(0)
}

// leaveOneFD lowers the soft limit of open files and opens fds until only one
// fd under the limit is free: the dial of the command socket uses it, and the
// first os.Pipe of miniclient.Pipe fails.
func leaveOneFD() error {
	// The first pollable file starts the network poller, which holds fds of its own.
	r, w, err := os.Pipe()
	if err != nil {
		return err
	}
	r.Close()
	w.Close()

	ents, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return err
	}

	maxFD := 0
	for _, e := range ents {
		if fd, err := strconv.Atoi(e.Name()); err == nil && fd > maxFD {
			maxFD = fd
		}
	}

	var lim syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &lim); err != nil {
		return err
	}

	lim.Cur = uint64(maxFD + 16)
	if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &lim); err != nil {
		return err
	}

	var last int
	for {
		fd, err := syscall.Dup(2)
		if errors.Is(err, syscall.EMFILE) {
			break
		} else if err != nil {
			return err
		}

		last = fd
	}

	if last == 0 {
		return errors.New("no fd to free")
	}

	return syscall.Close(last)
}

// pipeHelper is a minimega -pipe process and the command socket that it dials.
type pipeHelper struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout bytes.Buffer
	stderr bytes.Buffer
	exited chan struct{} // closed when cmd.Wait returns

	ln *net.UnixListener
}

// startPipeHelper listens on <base>/minimega and starts this test binary as
// minimega -pipe p, with the extra environment env. The cleanup kills the
// process, waits for it, and closes the listener.
func startPipeHelper(t *testing.T, env ...string) *pipeHelper {
	t.Helper()

	base, err := os.MkdirTemp("", "mmpipe")
	if err != nil {
		t.Fatalf("make the base dir: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(base) })

	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(base, "minimega"), Net: "unix"})
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	h := &pipeHelper{ln: ln, exited: make(chan struct{})}
	t.Cleanup(func() { ln.Close() })

	h.cmd = exec.Command(os.Args[0])
	h.cmd.Env = append(os.Environ(),
		pipeHelperEnv+"=1",
		pipeHelperBaseEnv+"="+base,
		pipeHelperPipeEnv+"=p",
	)
	h.cmd.Env = append(h.cmd.Env, env...)
	h.cmd.Stdout = &h.stdout
	h.cmd.Stderr = &h.stderr

	if h.stdin, err = h.cmd.StdinPipe(); err != nil {
		t.Fatalf("stdin pipe: %v", err)
	}

	if err := h.cmd.Start(); err != nil {
		t.Fatalf("start the helper: %v", err)
	}

	go func() {
		defer close(h.exited)

		h.cmd.Wait()
	}()

	t.Cleanup(func() {
		h.cmd.Process.Kill()
		<-h.exited
	})

	return h
}

// accept accepts the connection of the helper and checks its pipe request.
func (h *pipeHelper) accept(t *testing.T) (net.Conn, *json.Encoder, *json.Decoder) {
	t.Helper()

	if err := h.ln.SetDeadline(time.Now().Add(pipeHelperTimeout)); err != nil {
		t.Fatalf("set the accept deadline: %v", err)
	}

	c, err := h.ln.Accept()
	if err != nil {
		t.Fatalf("accept the helper: %v\nstderr:\n%s", err, h.output())
	}
	t.Cleanup(func() { c.Close() })

	if err := c.SetDeadline(time.Now().Add(pipeHelperTimeout)); err != nil {
		t.Fatalf("set the connection deadline: %v", err)
	}

	enc, dec := json.NewEncoder(c), json.NewDecoder(c)

	var req miniclient.Request
	if err := dec.Decode(&req); err != nil {
		t.Fatalf("decode the pipe request: %v", err)
	}

	want := miniclient.Request{PlumbPipe: DefaultNamespace + "//p"}
	if diff := cmp.Diff(want, req); diff != "" {
		t.Errorf("pipe request mismatch (-want +got):\n%s", diff)
	}

	return c, enc, dec
}

// wait waits for the helper to exit and returns its exit status. After a
// timeout, the kill of the cleanup ends the wait.
func (h *pipeHelper) wait(t *testing.T) int {
	t.Helper()

	polltest.Within(t, "the minimega -pipe process to exit", func() { <-h.exited })

	return h.cmd.ProcessState.ExitCode()
}

// output returns the standard error of the helper. Call it only after the
// helper exited.
func (h *pipeHelper) output() string {
	select {
	case <-h.exited:
		return h.stderr.String()
	default:
		return "(the helper still runs)"
	}
}

// Bug: after a server disconnect, minimega -pipe waited for its stdin with no report.
func TestPipeMMHandlerServerDisconnect(t *testing.T) {
	h := startPipeHelper(t)

	c, enc, _ := h.accept(t)

	for _, s := range []string{"a\n", "b\n"} {
		if err := enc.Encode(s); err != nil {
			t.Fatalf("send %q: %v", s, err)
		}
	}

	c.Close()

	if got := h.wait(t); got != 1 {
		t.Errorf("exit status = %d, want 1\nstderr:\n%s", got, h.output())
	}

	if got, want := h.stdout.String(), "a\nb\n"; got != want {
		t.Errorf("stdout = %q, want %q", got, want)
	}

	if !strings.Contains(h.stderr.String(), "server disconnected") {
		t.Errorf("stderr = %q, want server disconnected", h.stderr.String())
	}

	h.stdin.Close()
}

func TestPipeMMHandlerNormalEnd(t *testing.T) {
	h := startPipeHelper(t)

	_, _, dec := h.accept(t)

	if _, err := io.WriteString(h.stdin, "x\ny\n"); err != nil {
		t.Fatalf("write the stdin of the helper: %v", err)
	}

	if err := h.stdin.Close(); err != nil {
		t.Fatalf("close the stdin of the helper: %v", err)
	}

	var got []string
	for {
		var s string
		if err := dec.Decode(&s); err != nil {
			if !errors.Is(err, io.EOF) {
				t.Errorf("decode a pipe line: %v", err)
			}

			break
		}

		got = append(got, s)
	}

	if diff := cmp.Diff([]string{"x\n", "y\n"}, got); diff != "" {
		t.Errorf("server pipe lines mismatch (-want +got):\n%s", diff)
	}

	if got := h.wait(t); got != 0 {
		t.Errorf("exit status = %d, want 0\nstderr:\n%s", got, h.output())
	}
}

// Bug: when miniclient.Pipe failed, minimega -pipe panicked on the nil reader.
func TestPipeMMHandlerPipeFails(t *testing.T) {
	h := startPipeHelper(t, pipeHelperFDsEnv+"=1")

	h.accept(t)

	if got := h.wait(t); got != 1 {
		t.Errorf("exit status = %d, want 1\nstderr:\n%s", got, h.output())
	}

	if !strings.Contains(h.stderr.String(), "local pipe: ") || !strings.Contains(h.stderr.String(), "too many open files") {
		t.Errorf("stderr = %q, want the local pipe error with too many open files", h.stderr.String())
	}

	h.stdin.Close()
}

// Bug: plumb reported success when a file did not open.
func TestPlumbReportsStartError(t *testing.T) {
	old := plumber
	plumber = miniplumber.New(nil)
	t.Cleanup(func() { plumber = old })

	ns := &Namespace{Name: "plumb-test", Hosts: map[string]bool{}, Bridges: map[string]uint32{}}
	addTestNamespace(t, ns)

	path := filepath.Join(t.TempDir(), "missing", "output")
	got := runCmdErr(t, ns, "plumb foo file://"+path)
	if want := "open " + path + ": no such file or directory"; !strings.Contains(got, want) {
		t.Errorf("error = %q, want %q", got, want)
	}
	if got := plumber.Pipelines(); len(got) != 0 {
		t.Errorf("pipelines after the error: %q, want none", got)
	}
}

// Bug: a plumb element with no fields panicked and ended minimega, and a quote
// with no end dropped the rest of its element.
func TestPlumbRejectsInvalidElement(t *testing.T) {
	old := plumber
	plumber = miniplumber.New(nil)
	t.Cleanup(func() { plumber = old })

	ns := &Namespace{Name: "plumb-test", Hosts: map[string]bool{}, Bridges: map[string]uint32{}}
	addTestNamespace(t, ns)

	for _, cmd := range []string{
		`plumb foo ""`,
		`plumb foo " "`,
		`plumb "" foo`,
		`plumb foo '"abc'`,
		`plumb foo 'cat "abc def'`,
		`plumb 'foo "abc' bar`,
	} {
		t.Run(cmd, func(t *testing.T) {
			if got := runCmdErr(t, ns, cmd); !strings.Contains(got, "invalid pipeline element: ") {
				t.Errorf("error = %q, want an invalid pipeline element", got)
			}
			if got := plumber.Pipelines(); len(got) != 0 {
				t.Errorf("pipelines after the error: %q, want none", got)
			}
		})
	}
}
