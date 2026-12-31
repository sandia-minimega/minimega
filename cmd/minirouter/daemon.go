// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"os/exec"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// daemonOutput is how many bytes of a daemon's output minirouter keeps.
const daemonOutput = 4096

// daemon is a program that runs in the foreground until minirouter stops it.
type daemon struct {
	cmd     *exec.Cmd
	stopped atomic.Bool
	ended   chan struct{}
}

// tail keeps the last daemonOutput bytes written to it.
type tail []byte

func (t *tail) Write(p []byte) (int, error) {
	*t = append(*t, p...)
	if n := len(*t) - daemonOutput; n > 0 {
		*t = (*t)[n:]
	}

	return len(p), nil
}

// restartDaemon stops old and starts the program. If the program exits on its
// own, such as on a bad config, its output goes to the log.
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

func (d *daemon) stop() {
	if d == nil {
		return
	}

	d.stopped.Store(true)
	d.cmd.Process.Kill()
	<-d.ended
}

// stopPrograms stops the daemons that minirouter started. The next minirouter
// would not know them, and could not start its own.
func stopPrograms() {
	for _, d := range []*daemon{birdDaemon, bird6Daemon, dnsmasqDaemon} {
		d.stop()
	}

	for idx, ips := range IPs {
		if !slices.Contains(ips, "dhcp") {
			continue
		}
		if err := ipDel(idx, "dhcp"); err != nil {
			log.Errorln(err)
		}
	}
}
