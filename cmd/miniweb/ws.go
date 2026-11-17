// Copyright 2017-2021 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"fmt"
	"io"
	"net"
	"os"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"

	"golang.org/x/net/websocket"
)

// connectWsHandler returns a function to service a websocket for the given VM
func connectWsHandler(vmType, host string, port int) func(*websocket.Conn) {
	return func(ws *websocket.Conn) {
		switch vmType {
		case "kvm":
			// Undocumented "feature" of websocket -- need to set to
			// PayloadType in order for a direct io.Copy to work.
			ws.PayloadType = websocket.BinaryFrame
		case "container":
			// See above. The javascript terminal needs it to be a TextFrame.
			ws.PayloadType = websocket.TextFrame
		default:
			log.Error("no console for %v VMs", vmType)
			return
		}

		// connect to the remote host
		rhost := fmt.Sprintf("%v:%v", host, port)
		remote, err := net.Dial("tcp", rhost)
		if err != nil {
			log.Errorln(err)
			return
		}
		defer remote.Close()

		log.Debug("ws client connected to %v", rhost)

		go func() {
			io.Copy(ws, remote)
			ws.Close()
		}()
		io.Copy(remote, ws)

		log.Debug("ws client disconnected from %v", rhost)
	}
}

// consoleWsHandler returns a function to service a websocket for the given pty
func consoleWsHandler(tty *os.File, pid int) func(*websocket.Conn) {
	return func(ws *websocket.Conn) {
		defer func() {
			tty.Close()
		}()

		// attached: cancel the reaper for never-attached consoles. The reaper
		// may have closed this pty and reaped the child after consoleHandler
		// looked it up, in which case pid may be reused: check that this pty
		// is still the registered one before touching the process.
		ptyMu.Lock()
		if ptys[pid] != tty {
			ptyMu.Unlock()
			log.Warn("console %v was reaped before attach", pid)
			return
		}
		if t, ok := ptyReapers[pid]; ok {
			t.Stop()
			delete(ptyReapers, pid)
		}
		ptyMu.Unlock()

		proc, err := os.FindProcess(pid)
		if err != nil {
			log.Error("unable to find process: %v", pid)
			return
		}

		go func() {
			io.Copy(ws, tty)
			ws.Close()
		}()
		io.Copy(tty, ws)

		proc.Kill()
		proc.Wait()

		ptyMu.Lock()
		defer ptyMu.Unlock()

		if ptys[pid] == tty {
			delete(ptys, pid)
		}
	}
}
