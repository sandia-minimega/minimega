// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"os/exec"
	"strings"
	"sync/atomic"
	"time"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// daemonOutput is how much of the output of a daemon minirouter keeps.
const daemonOutput = 4096

// daemon is a program that runs in the foreground until minirouter stops it.
type daemon struct {
	cmd     *exec.Cmd
	stopped atomic.Bool
	ended   chan struct{}
}

// tail keeps the end of what is written to it.
type tail []byte

func (t *tail) Write(p []byte) (int, error) {
	*t = append(*t, p...)
	if n := len(*t) - daemonOutput; n > 0 {
		*t = (*t)[n:]
	}

	return len(p), nil
}

// restartDaemon stops old and starts the program. When the program ends before
// minirouter stops it, for example because it refuses its config, the log gets
// its output.
func restartDaemon(old *daemon, name string, args ...string) *daemon {
	old.stop()

	d := &daemon{cmd: exec.Command(name, args...), ended: make(chan struct{})}
	var out tail
	d.cmd.Stdout, d.cmd.Stderr = &out, &out
	// a child of the program can keep the output open
	d.cmd.WaitDelay = time.Second
	if err := d.cmd.Start(); err != nil {
		log.Errorln(err)
		return nil
	}

	go func() {
		defer close(d.ended)

		d.cmd.Wait()
		if !d.stopped.Load() {
			log.Error("%v ended: %v: %v", name, d.cmd.ProcessState, strings.TrimSpace(string(out)))
		}
	}()

	return d
}

// stop kills the program and waits for its end.
func (d *daemon) stop() {
	if d == nil {
		return
	}

	d.stopped.Store(true)
	d.cmd.Process.Kill()
	<-d.ended
}
