// Copyright 2016-2021 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

//go:build linux
// +build linux

package minilog

import (
	"io"
	"log/syslog"
	"sync"
)

// syslogConn is the connection of the syslog logger, guarded by syslogLock.
var (
	syslogLock sync.Mutex
	syslogConn io.Closer
)

// Helper function to add syslog output by connecting to address raddr on the
// specified network. Events are logged with a specified tag. Calling more than
// once overwrites existing syslog writers. If network == "local", log to the
// local syslog daemon.
func AddSyslog(network, raddr, tag string, level Level) error {
	var w *syslog.Writer
	var err error

	priority := syslog.LOG_INFO | syslog.LOG_DAEMON

	if network == "local" {
		w, err = syslog.New(priority, tag)
	} else {
		w, err = syslog.Dial(network, raddr, priority, tag)
	}
	if err != nil {
		return err
	}

	syslogLock.Lock()
	defer syslogLock.Unlock()

	AddLogger("syslog", w, level, false)
	closeSyslog()
	syslogConn = w
	return nil
}

// DelSyslog removes the syslog logger and closes its connection.
func DelSyslog() {
	syslogLock.Lock()
	defer syslogLock.Unlock()

	DelLogger("syslog")
	closeSyslog()
	syslogConn = nil
}

// closeSyslog closes the connection after its logger is gone, because a write
// opens it again. The caller holds syslogLock.
func closeSyslog() {
	if syslogConn != nil {
		syslogConn.Close()
	}
}
