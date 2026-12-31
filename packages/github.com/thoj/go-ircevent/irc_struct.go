// Copyright 2009 Thomas Jager <mail@jager.no>  All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package irc

import (
	"crypto/tls"
	"net"
	"sync"
	"time"
)

type Connection struct {
	sync.Mutex
	sync.WaitGroup
	Debug        bool
	Error        chan error
	Password     string
	UseTLS       bool
	UseSASL      bool
	SASLLogin    string
	SASLPassword string
	SASLMech     string
	TLSConfig    *tls.Config
	Version      string
	Timeout      time.Duration
	PingFreq     time.Duration
	KeepAlive    time.Duration
	Server       string

	socket net.Conn
	link   *link // of the last connection, guarded by the mutex

	nick        string //The nickname we want.
	nickcurrent string //The nickname we currently have.
	user        string
	registered  bool
	events      map[string]map[int]func(*Event)

	QuitMessage string
	lastMessage time.Time

	VerboseCallbackHandler bool

	stopped bool
	quit    bool //User called Quit, do not reconnect.
}

// link is the queue of one connection. Each connection has its own, so that a
// send that waits when the connection ends does not use the queue of the next.
type link struct {
	pwrite chan string
	end    chan struct{} // closed at the end of the connection
	once   sync.Once
}

// close ends the sends and the goroutines of the connection.
func (l *link) close() {
	l.once.Do(func() { close(l.end) })
}

// current returns the link of the last connection, or nil before the first one.
func (irc *Connection) current() *link {
	irc.Lock()
	defer irc.Unlock()
	return irc.link
}

// A struct to represent an event.
type Event struct {
	Code       string
	Raw        string
	Nick       string //<nick>
	Host       string //<nick>!<usr>@<host>
	Source     string //<host>
	User       string //<usr>
	Arguments  []string
	Connection *Connection
}

// Retrieve the last message from Event arguments.
// This function  leaves the arguments untouched and
// returns an empty string if there are none.
func (e *Event) Message() string {
	if len(e.Arguments) == 0 {
		return ""
	}
	return e.Arguments[len(e.Arguments)-1]
}
