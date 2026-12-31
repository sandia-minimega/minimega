package main

import (
	"bufio"
	"errors"
	"net"
	"path/filepath"
	"sync"
	"time"

	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

func commandSocketStart() {
	l, err := net.Listen("unix", filepath.Join(*f_path, "minirouter"))
	if err != nil {
		log.Fatal("commandSocketStart: %v", err)
	}

	commandSocketServe(l)
}

func commandSocketServe(l net.Listener) {
	for {
		conn, err := l.Accept()
		if err != nil {
			log.Error("commandSocketStart: accept: %v", err)
			if errors.Is(err, net.ErrClosed) {
				return
			}
			// transient (EMFILE, ECONNABORTED...), don't spin
			time.Sleep(10 * time.Millisecond)
			continue
		}
		log.Infoln("client connected")

		go commandSocketHandle(conn)
	}
}

// commandMu keeps the commands of one connection together and in order. Two
// commits can overlap, since "minirouter -u" does not wait for its commands.
var commandMu sync.Mutex

func commandSocketHandle(conn net.Conn) {
	defer conn.Close()

	// read all lines before locking, so an idle client blocks nobody
	var lines []string
	scanner := bufio.NewScanner(conn)
	for scanner.Scan() {
		lines = append(lines, scanner.Text())
	}
	if err := scanner.Err(); err != nil {
		log.Errorln(err)
	}

	commandMu.Lock()
	defer commandMu.Unlock()

	for _, line := range lines {
		log.Debug("got command: %v", line)
		r, err := minicli.ProcessString(line, false)
		if err != nil {
			// r is nil on error, so receiving from it would block forever
			log.Errorln(err)
			continue
		}
		<-r
	}

	fwCommit()
}
