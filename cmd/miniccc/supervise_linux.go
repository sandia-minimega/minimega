// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

//go:build linux

package main

import (
	"flag"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"syscall"
	"time"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

var f_supervise = flag.Bool("supervise", true, "run the agent in a child process and start it again when it exits")

// restartsEnv holds the restart count that the supervisor gives to the agent.
// Only a supervised agent gets it.
const restartsEnv = "MINICCC_RESTARTS"

// supervised reports whether a supervisor started this agent, and
// agentRestarts is the restart count that the supervisor gave to it.
// supervisedAgent sets them.
var (
	supervised    bool
	agentRestarts string
)

// The wait before a restart starts at minRestartWait and doubles up to
// maxRestartWait. It goes back to minRestartWait after the agent runs for
// stableRun.
var (
	minRestartWait = time.Second
	maxRestartWait = time.Minute
	stableRun      = 10 * time.Minute
)

// supervisedAgent reports whether a supervisor started this agent. It takes
// the restart count out of the environment, because the commands that the
// agent runs get the environment of the agent. A miniccc that such a command
// starts must not act as a supervised agent.
func supervisedAgent() bool {
	if restarts, ok := os.LookupEnv(restartsEnv); ok {
		supervised, agentRestarts = true, restarts
		os.Unsetenv(restartsEnv)
	}
	return supervised
}

// agentEnviron returns the environment for the new binary of a self-update.
// It has the restart count again, so the updated agent does not become a
// second supervisor.
func agentEnviron() []string {
	env := os.Environ()
	if supervised {
		env = append(env, restartsEnv+"="+agentRestarts)
	}
	return env
}

// tagRestarts queues the restart count of a supervised agent as the
// miniccc_restarts tag for the next heartbeat. minimega ignores the tags of the
// handshake, so resetClient calls tagRestarts after each handshake.
func tagRestarts() {
	if supervised {
		addTag("miniccc_restarts", agentRestarts)
	}
}

// nextRestartWait returns the wait before the next restart. prev is the last
// wait, and ran is how long the agent ran before it stopped.
func nextRestartWait(prev, ran time.Duration) time.Duration {
	if prev == 0 || ran >= stableRun {
		return minRestartWait
	}
	return min(2*prev, maxRestartWait)
}

// agentCommand returns a function that makes the command for one run of the
// agent: exe with the arguments of this process and the restart count. Before
// a restart, it undoes an update that did not reach its handshake.
func agentCommand(exe string) func(restarts int) *exec.Cmd {
	return func(restarts int) *exec.Cmd {
		// The agent that stopped is the one that an update started, if the
		// marker still exists: the updated binary never got to its handshake.
		if restarts > 0 {
			if ok, err := rollbackUpdate(exe); err != nil {
				log.Error("miniccc update failed and the rollback failed: %v", err)
			} else if ok {
				log.Error("miniccc update failed, restored the old binary")
			}
		}

		cmd := exec.Command(exe, os.Args[1:]...)
		cmd.Env = append(os.Environ(), fmt.Sprintf("%v=%d", restartsEnv, restarts))
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		// Stop the agent when the supervisor dies, for example after a
		// SIGKILL. An agent without supervisor would keep its connection, and
		// miniccc.pid would name a process that is gone. The setting stays
		// after the exec of a self-update.
		cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGTERM}
		return cmd
	}
}

// stopRequested reports whether the agent ended as a request to stop: exit
// status 0, or a death by SIGTERM or SIGINT. This is the Restart=on-failure
// policy of systemd. A pre-supervisor miniccc that replaced the agent after a
// downgrade stops this way when a SIGTERM comes through miniccc.pid.
func stopRequested(ps *os.ProcessState) bool {
	ws := ps.Sys().(syscall.WaitStatus)
	if ws.Exited() {
		return ws.ExitStatus() == 0
	}
	return ws.Signaled() && (ws.Signal() == syscall.SIGTERM || ws.Signal() == syscall.SIGINT)
}

// supervise runs the agent and starts it again each time it fails. When stop
// receives a signal, supervise stops the agent and returns.
func supervise(start func(restarts int) *exec.Cmd, stop <-chan os.Signal) {
	// Linux sends Pdeathsig when the thread that started the agent ends, so
	// keep that thread for as long as supervise runs.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	var wait time.Duration

	for restarts := 0; ; restarts++ {
		cmd := start(restarts)
		began := time.Now()

		err := cmd.Start()
		if err == nil {
			exited := make(chan error)
			go func() { exited <- cmd.Wait() }()

			select {
			case <-stop:
				cmd.Process.Signal(syscall.SIGTERM)
				<-exited
				return
			case err = <-exited:
			}
		}

		why := fmt.Sprint(err)
		if cmd.ProcessState != nil {
			why = cmd.ProcessState.String()
			if stopRequested(cmd.ProcessState) {
				// log.Error, because the default log level hides warnings
				log.Error("miniccc agent stopped (%v), stop requested: not restarting", why)
				return
			}
		}

		wait = nextRestartWait(wait, time.Since(began))
		// log.Error, because the default log level hides warnings
		log.Error("miniccc agent stopped (%v), restart %d in %v", why, restarts+1, wait)

		select {
		case <-stop:
			return
		case <-time.After(wait):
		}
	}
}
