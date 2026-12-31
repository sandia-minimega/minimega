// Copyright 2015-2023 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/ron"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// maxOutput is the most bytes of stdout, and of stderr, that miniccc keeps for
// a command. A command that writes more is not stopped, but miniccc drops the
// rest.
var maxOutput = 4 << 20

// waitDelay is how long miniccc waits for the output of a command after the
// command ends. A process that the command started can keep the output open,
// for example when it left the process group. It is a variable so that tests
// can replace it.
var waitDelay = 5 * time.Second

// dialTimeout is a variable so that tests can replace it.
var dialTimeout = net.DialTimeout

// capWriter keeps the first max bytes that are written to it and drops the
// rest.
type capWriter struct {
	buf       bytes.Buffer
	max       int
	truncated bool
}

func (w *capWriter) Write(p []byte) (int, error) {
	n := min(max(w.max-w.buf.Len(), 0), len(p))
	w.buf.Write(p[:n])
	if n < len(p) {
		w.truncated = true
	}

	// never fail, or the command gets an error when it writes
	return len(p), nil
}

func (w *capWriter) String() string {
	if w.truncated {
		return fmt.Sprintf("%s\n[output truncated after %d bytes]\n", w.buf.String(), w.max)
	}

	return w.buf.String()
}

func processCommand(cmd *ron.Command, s *session) {
	log.Debug("processCommand %v", cmd)

	resp := &ron.Response{
		ID: cmd.ID,
	}

	// get any files needed for the command
	failed := false
	if len(cmd.FilesSend) != 0 {
		if err := recvFiles(cmd.FilesSend, s); err != nil {
			log.Errorln(err)
			failResponse(resp, err)
			failed = true
		}
	}

	// kill processes before starting new ones
	if cmd.PID != 0 {
		kill(cmd.PID)
	}
	if cmd.KillAll != "" {
		killAll(cmd.KillAll)
	}

	// adjust the log level, if a new level is provided
	if cmd.Level != nil {
		log.Info("setting level to: %v", *cmd.Level)
		log.SetLevelAll(*cmd.Level)
	}

	// do not run a command without the files it needs
	if len(cmd.Command) != 0 && !failed {
		resp.Stdout, resp.Stderr, resp.ExitCode = runCommand(cmd)
		// don't record exit code if this is a background command
		resp.RecordExitCode = !cmd.Background
	}

	if cmd.ConnTest != nil && !failed {
		resp.Stdout, resp.Stderr = testConnect(cmd.ConnTest)
	}

	if len(cmd.FilesRecv) != 0 {
		if err := sendFiles(cmd.ID, cmd.FilesRecv, s); err != nil {
			log.Errorln(err)
			failResponse(resp, err)
		}
	}

	appendResponse(resp, s)
}

// failResponse adds a file transfer error to the response and makes the exit
// code visible, so the operator does not see a success. The error can name
// many files, so it is capped at maxOutput.
func failResponse(resp *ron.Response, err error) {
	if resp.Stderr != "" {
		resp.Stderr += "\n"
	}
	w := capWriter{max: maxOutput}
	io.WriteString(&w, err.Error())
	resp.Stderr += w.String()

	resp.ExitCode = -1
	resp.RecordExitCode = true
}

// lookPath wraps exec.LookPath to check $PATH and the files path. A non-nil
// env provides the $PATH in place of the client's own environment.
func lookPath(file string, env []string) (string, error) {
	path, err := lookPathEnv(file, env)
	if err == nil {
		return path, nil
	}

	// file contains a slash, shouldn't search files path
	if strings.Contains(file, "/") {
		return "", &exec.Error{Name: file, Err: exec.ErrNotFound}
	}

	file = filepath.Join(*f_path, "files", file)
	return exec.LookPath(file)
}

func runCommand(c *ron.Command) (string, string, int) {
	done := make(chan struct{})
	var wg sync.WaitGroup // output forwarders
	bufout := capWriter{max: maxOutput}
	buferr := capWriter{max: maxOutput}

	// Read the variables that tests replace once, here. A background command
	// can end long after runCommand returns.
	delay, endHook := waitDelay, afterEnd

	cmd := &exec.Cmd{
		Args: c.Command,
	}
	setProcessGroup(cmd)

	if c.Session != "" {
		release, err := setSession(cmd, c.Session)
		if err != nil {
			log.Errorln(err)
			close(done)
			return "", err.Error(), -1
		}
		defer release()
	}

	path, err := lookPath(c.Command[0], cmd.Env)
	if err != nil {
		log.Errorln(err)
		close(done)
		return "", err.Error(), -1
	}
	cmd.Path = path

	if c.Stdin != "" {
		pStdin, err := cmd.StdinPipe()
		if err != nil {
			log.Errorln(err)
			return "", "", -1
		}

		cStdin, err := NewPlumberReader(c.Stdin)
		if err != nil {
			log.Errorln(err)
			return "", "", -1
		}

		go func() {
			<-done
			cStdin.Close()
		}()

		go func() {
			// give up the pipe when the command no longer reads its input
			defer cStdin.Close()

			for v := range cStdin.C {
				_, err := pStdin.Write([]byte(v))
				if errors.Is(err, syscall.EPIPE) || errors.Is(err, os.ErrClosed) {
					// not an error: the command closed its input or exited
					log.Debug("%v no longer reads its input: %v", c.Command, err)
					return
				} else if err != nil {
					log.Errorln(err)
					return
				}
			}
			pStdin.Close()
		}()
	}

	// The agent makes the output pipes itself, for the pipes and for the
	// captured output. If exec made them, Wait would close them when the
	// command exits, and output that was not read yet would be lost. Wait
	// would also hide a lost output when the command exits with an error.
	var readEnds, writeEnds []*os.File
	closeFiles := func(files []*os.File) {
		for _, f := range files {
			f.Close()
		}
	}

	// forward sends each line that the command writes to the returned file
	// to the named pipe.
	forward := func(name string) (*os.File, error) {
		pr, pw, err := os.Pipe()
		if err != nil {
			return nil, err
		}

		out, err := NewPlumberWriter(name)
		if err != nil {
			pr.Close()
			pw.Close()
			return nil, err
		}
		readEnds = append(readEnds, pr)
		writeEnds = append(writeEnds, pw)

		wg.Add(1)
		go func() {
			defer wg.Done()
			defer close(out)
			scanner := bufio.NewScanner(pr)
			scanner.Buffer(nil, TOKEN_MAX)
			for scanner.Scan() {
				select {
				case out <- scanner.Text() + "\n":
				case <-done:
					return
				}
			}
			// the read fails when finish closed output that did not end in time
			if err := scanner.Err(); err != nil && !errors.Is(err, os.ErrClosed) {
				log.Errorln(err)
				// read the rest so that the command does not block on a full pipe
				io.Copy(io.Discard, pr)
			}
		}()

		return pw, nil
	}

	// capture keeps the output that the command writes to the returned file
	// in w.
	capture := func(w io.Writer) (*os.File, error) {
		pr, pw, err := os.Pipe()
		if err != nil {
			return nil, err
		}
		readEnds = append(readEnds, pr)
		writeEnds = append(writeEnds, pw)

		wg.Add(1)
		go func() {
			defer wg.Done()
			io.Copy(w, pr)
		}()

		return pw, nil
	}

	// stop ends a command that did not start
	stop := func(stderr string) (string, string, int) {
		closeFiles(writeEnds)
		closeFiles(readEnds)
		close(done)
		return "", stderr, -1
	}

	if c.Stdout != "" {
		pw, err := forward(c.Stdout)
		if err != nil {
			log.Errorln(err)
			return stop("")
		}
		cmd.Stdout = pw
	} else if !c.Background {
		// nobody reads the output of a background command, so it goes to
		// the null device
		pw, err := capture(&bufout)
		if err != nil {
			log.Errorln(err)
			return stop("")
		}
		cmd.Stdout = pw
	}

	if c.Stderr != "" {
		pw, err := forward(c.Stderr)
		if err != nil {
			log.Errorln(err)
			return stop("")
		}
		cmd.Stderr = pw
	} else if !c.Background {
		pw, err := capture(&buferr)
		if err != nil {
			log.Errorln(err)
			return stop("")
		}
		cmd.Stderr = pw
	}

	log.Info("executing: %v", c.Command)

	if err := cmd.Start(); err != nil {
		log.Errorln(err)
		return stop(err.Error())
	}
	// the command has its own copies
	closeFiles(writeEnds)

	// The timer uses its own lock, not client.Lock, because dial holds
	// client.Lock while the client reconnects. For the same reason, the timer
	// starts before the command goes into the process table.
	var (
		timedOut atomic.Bool
		timer    *time.Timer
		endMu    sync.Mutex
		ended    bool
	)
	if c.Timeout > 0 {
		timer = time.AfterFunc(c.Timeout, func() {
			endMu.Lock()
			defer endMu.Unlock()

			// the command may end just as the timer fires
			if ended {
				return
			}

			// After Wait, the group can be empty, and only the output is
			// slow. That is not a timeout.
			if err := killGroup(cmd.Process); err != nil {
				log.Debug("timeout found no process: %v", err)
				return
			}
			timedOut.Store(true)
			log.Info("command timed out after %v, killed: %v", c.Timeout, c.Command)
		})
	}

	// track the process so that cc process kill can find it
	pid := cmd.Process.Pid
	client.Lock()
	client.Processes[pid] = &Process{
		PID:     pid,
		Command: c.Command,
		process: cmd.Process,
	}
	client.Unlock()

	// exited forgets the process, which has ended
	exited := func() {
		endMu.Lock()
		ended = true
		endMu.Unlock()

		if endHook != nil {
			endHook()
		}
		if timer != nil {
			timer.Stop()
		}

		client.Lock()
		defer client.Unlock()
		delete(client.Processes, pid)
	}

	// finish lets the forwarders read the output that is left, for at most
	// delay. Then it stops them and releases the stdin reader. A process
	// that the command started can keep the output open. finish reports
	// whether the delay ended first, and so the rest of the output is lost.
	finish := func() (lost bool) {
		drained := make(chan struct{})
		go func() {
			wg.Wait()
			close(drained)
		}()

		select {
		case <-drained:
		case <-time.After(delay):
			lost = true
		}

		close(done)
		closeFiles(readEnds)
		<-drained
		return lost
	}

	if c.Background {
		log.Debug("started in background")

		go func() {
			cmd.Wait()
			exited()
			finish()
			log.Debug("command exited: %v", c.Command)
		}()

		return "", "", 0
	}

	// To avoid returning a false positive, default to -1 in case error below
	// isn't an exec.ExitError.
	exitCode := -1

	if err := cmd.Wait(); err == nil {
		exitCode = 0
	} else {
		log.Errorln(err)

		if exitErr, ok := err.(*exec.ExitError); ok {
			exitCode = exitErr.ExitCode()
		}
	}
	// The timer stays on while finish waits for the output. A shell can exit
	// before the timer kills the processes that it started.
	lost := finish()
	exited()

	stderr := buferr.String()
	if lost {
		// the exit code of the command is valid
		stderr += fmt.Sprintf("output was still open %v after the command ended, the rest is lost\n", delay)
	}
	if timedOut.Load() {
		// a shell can exit 0 before the timer kills its children
		exitCode = -1
		stderr += fmt.Sprintf("command timed out after %v\n", c.Timeout)
	}

	return bufout.String(), stderr, exitCode
}

// afterEnd is a test hook. runCommand calls it when a command has ended,
// before it stops the timer of the command.
var afterEnd func()

// killProcess kills the command and the processes that it started. It logs the
// error, if any.
func killProcess(p *os.Process) {
	if err := killGroup(p); err != nil {
		log.Errorln(err)
	}
}

func kill(pid int) {
	client.Lock()
	defer client.Unlock()

	if pid == -1 {
		// Wildcard
		log.Info("killing all processes")
		for _, p := range client.Processes {
			killProcess(p.process)
		}

		return
	}

	log.Info("killing PID %v", pid)
	if p, ok := client.Processes[pid]; ok {
		killProcess(p.process)

		return
	}

	log.Error("no such process: %v", pid)
}

func killAll(needle string) {
	client.Lock()
	defer client.Unlock()

	log.Info("killing all processes matching `%v`", needle)

	for _, p := range client.Processes {
		if strings.Contains(strings.Join(p.Command, " "), needle) {
			log.Info("killing matched process: %v", p.Command)
			killProcess(p.process)
		}
	}
}

func testConnect(test *ron.ConnTest) (string, string) {
	log.Debug("testConnect called with %v", *test)

	uri, err := url.Parse(test.Endpoint)
	if err != nil {
		return "", fmt.Sprintf("unable to parse test URI %s: %v", test.Endpoint, err)
	}

	timeout := time.After(test.Wait)

	for {
		select {
		case <-timeout:
			return fmt.Sprintf("%s | fail", uri.Host), ""
		default:
			if conn, err := dialTimeout(uri.Scheme, uri.Host, 500*time.Millisecond); err == nil {
				defer conn.Close()

				if uri.Scheme == "udp" {
					if err := conn.SetDeadline(time.Now().Add(500 * time.Millisecond)); err != nil {
						return fmt.Sprintf("%s | fail", uri.Host), ""
					}

					if len(test.Packet) > 0 {
						if _, err := conn.Write(test.Packet); err != nil {
							return fmt.Sprintf("%s | fail", uri.Host), ""
						}
					}

					buf := make([]byte, 4096)

					if _, err := conn.Read(buf); err != nil {
						return fmt.Sprintf("%s | fail", uri.Host), ""
					}
				}

				return fmt.Sprintf("%s | pass", uri.Host), ""
			}

			// do not use all of the CPU when the endpoint refuses at once
			select {
			case <-timeout:
				return fmt.Sprintf("%s | fail", uri.Host), ""
			case <-time.After(250 * time.Millisecond):
			}
		}
	}
}
