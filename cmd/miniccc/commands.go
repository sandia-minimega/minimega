// Copyright 2015-2023 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bufio"
	"bytes"
	"fmt"
	"net"
	"net/url"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/ron"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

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
		if err := sendFiles(cmd.ID, cmd.FilesRecv); err != nil {
			log.Errorln(err)
			failResponse(resp, err)
		}
	}

	appendResponse(resp)
}

// failResponse adds a file transfer error to the response and makes the exit
// code visible, so the operator does not see a success.
func failResponse(resp *ron.Response, err error) {
	if resp.Stderr != "" {
		resp.Stderr += "\n"
	}
	resp.Stderr += err.Error()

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
	var bufout, buferr bytes.Buffer

	cmd := &exec.Cmd{
		Args: c.Command,
	}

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
			for v := range cStdin.C {
				_, err := pStdin.Write([]byte(v))
				if err != nil {
					log.Errorln(err)
					return
				}
			}
			pStdin.Close()
		}()
	}

	if c.Stdout != "" {
		pStdout, err := cmd.StdoutPipe()
		if err != nil {
			log.Errorln(err)
			close(done)
			return "", "", -1
		}

		cStdout, err := NewPlumberWriter(c.Stdout)
		if err != nil {
			log.Errorln(err)
			close(done)
			return "", "", -1
		}

		wg.Add(1)
		go func() {
			defer wg.Done()
			defer close(cStdout)
			scanner := bufio.NewScanner(pStdout)
			for scanner.Scan() {
				select {
				case cStdout <- scanner.Text() + "\n":
				case <-done:
					return
				}
			}
			if err := scanner.Err(); err != nil {
				log.Errorln(err)
				return
			}
		}()
	} else {
		cmd.Stdout = &bufout
	}

	if c.Stderr != "" {
		pStderr, err := cmd.StderrPipe()
		if err != nil {
			log.Errorln(err)
			close(done)
			return "", "", -1
		}

		cStderr, err := NewPlumberWriter(c.Stderr)
		if err != nil {
			log.Errorln(err)
			close(done)
			return "", "", -1
		}

		wg.Add(1)
		go func() {
			defer wg.Done()
			defer close(cStderr)
			scanner := bufio.NewScanner(pStderr)
			for scanner.Scan() {
				select {
				case cStderr <- scanner.Text() + "\n":
				case <-done:
					return
				}
			}
			if err := scanner.Err(); err != nil {
				log.Errorln(err)
				return
			}
		}()
	} else {
		cmd.Stderr = &buferr
	}

	log.Info("executing: %v", c.Command)

	if c.Background {
		log.Debug("starting in background")
		if err := cmd.Start(); err != nil {
			log.Errorln(err)
			close(done)
			return "", buferr.String(), -1
		}

		pid := cmd.Process.Pid

		client.Lock()
		defer client.Unlock()
		client.Processes[pid] = &Process{
			PID:     pid,
			Command: c.Command,
			process: cmd.Process,
		}

		go func() {
			cmd.Wait()
			// let the forwarders drain, then release the stdin reader
			wg.Wait()
			close(done)
			log.Debug("command exited: %v", c.Command)
			if bufout.Len() > 0 {
				log.Debug("%s", bufout.String())
			}
			if buferr.Len() > 0 {
				log.Debug("%s", buferr.String())
			}

			client.Lock()
			defer client.Unlock()
			delete(client.Processes, pid)
		}()

		return "", "", 0
	}

	// To avoid returning a false positive, default to -1 in case error below
	// isn't an exec.ExitError.
	exitCode := -1

	if err := cmd.Run(); err == nil {
		exitCode = 0
	} else {
		log.Errorln(err)

		if exitErr, ok := err.(*exec.ExitError); ok {
			exitCode = exitErr.ExitCode()
		}
	}

	wg.Wait()
	close(done)

	return bufout.String(), buferr.String(), exitCode
}

func kill(pid int) {
	client.Lock()
	defer client.Unlock()

	if pid == -1 {
		// Wildcard
		log.Info("killing all processes")
		for _, p := range client.Processes {
			if err := p.process.Kill(); err != nil {
				log.Errorln(err)
			}
		}

		return
	}

	log.Info("killing PID %v", pid)
	if p, ok := client.Processes[pid]; ok {
		if err := p.process.Kill(); err != nil {
			log.Errorln(err)
		}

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
			if err := p.process.Kill(); err != nil {
				log.Errorln(err)
			}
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
			if conn, err := net.DialTimeout(uri.Scheme, uri.Host, 500*time.Millisecond); err == nil {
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
		}
	}
}
