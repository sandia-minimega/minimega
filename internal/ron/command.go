// Copyright 2015-2023 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package ron

import (
	"fmt"
	"strings"
	"time"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

type Filter struct {
	UUID     string
	Hostname string
	Arch     string
	OS       string
	MAC      string
	IP       string
	Tags     map[string]string

	// HasTags is true for each key of Tags that matches a client with the tag,
	// whatever its value is.
	HasTags map[string]bool
}

// Session values that run a command in a logged-in user's session.
type Session string

const (
	// SessionUser runs the command as the logged-in user.
	SessionUser Session = "user"

	// SessionElevated runs the command as the logged-in user with their
	// administrator rights.
	SessionElevated Session = "elevated"
)

var ValidSessions = []Session{SessionUser, SessionElevated}

type Command struct {
	ID int

	// Serial is unique for each command of a server. cc clear commands sets
	// the ID counter back to zero, but not Serial, so a client can tell a
	// command that the server sends again from a new command with the same
	// ID. It is zero from an older server.
	Serial uint64

	// run command in the background and return immediately
	Background bool

	// The command is a slice of strings with the first element being the
	// command, and any other elements as the arguments
	Command []string

	// Files to transfer to the client. Any path given in a file specified
	// here will be rooted at <BASE>/files
	FilesSend []string

	// Files to transfer back to the master
	FilesRecv []string

	// Connectivity test to execute
	ConnTest *ConnTest

	// PID of the process to signal, -1 signals all processes
	PID int

	// KillAll kills all processes by name
	KillAll string

	// Level adjusts the minilog level
	Level *log.Level

	// Filter for clients to process commands. Not all fields in a client
	// must be set (wildcards), but all set fields must match for a command
	// to be processed.
	Filter *Filter

	// clients that have responded to this command
	CheckedIn []string

	// Issued is the number of times this command was sent to a client.
	Issued int

	// Prefix is an optional field that can be used to track commands. It is
	// not used by the server or client.
	Prefix string

	// Once specifies whether or not this command should only be sent to clients
	// once, or if it should be sent after client reconnections.
	Once bool

	// sentTo lists the UUIDs of the clients that have received this Once
	// command. Protected by Server.commandLock.
	sentTo map[string]bool

	// plumber connections
	Stdin  string
	Stdout string
	Stderr string

	// Session runs the command in the logged-in user's desktop session
	// instead of the client's own. Empty or one of the Session values.
	Session Session

	// Timeout limits how long the command runs. The client kills the command
	// when the time is up. Zero means no limit.
	Timeout time.Duration
}

type Response struct {
	// ID counter, must match the corresponding Command
	ID int

	// Output from responding command, if any
	Stdout string
	Stderr string

	// exec'ed command exit code
	ExitCode int
	// should server record exit code
	RecordExitCode bool
}

// ClientResponse is the output a client recorded for a command, as stored in
// the responses directory.
type ClientResponse struct {
	ID     int
	UUID   string
	Stdout string
	Stderr string
}

type ConnTest struct {
	Endpoint string
	Wait     time.Duration
	Packet   []byte
}

func (f *Filter) String() string {
	if f == nil {
		return ""
	}

	var res []string
	if f.UUID != "" {
		res = append(res, "uuid="+f.UUID)
	}
	if f.Hostname != "" {
		res = append(res, "hostname="+f.Hostname)
	}
	if f.Arch != "" {
		res = append(res, "arch="+f.Arch)
	}
	if f.OS != "" {
		res = append(res, "os="+f.OS)
	}
	if f.IP != "" {
		res = append(res, "ip="+f.IP)
	}
	if f.MAC != "" {
		res = append(res, "mac="+f.MAC)
	}
	for k, v := range f.Tags {
		if f.HasTags[k] {
			res = append(res, "tag="+k)
		} else {
			res = append(res, fmt.Sprintf("%v=%v", k, v))
		}
	}

	return strings.Join(res, " && ")
}

// Creates a copy of c.
func (c *Command) Copy() *Command {
	c2 := &Command{
		ID:         c.ID,
		Serial:     c.Serial,
		Background: c.Background,
		PID:        c.PID,
		KillAll:    c.KillAll,
		Prefix:     c.Prefix,
		Issued:     c.Issued,
		Once:       c.Once,
		Stdin:      c.Stdin,
		Stdout:     c.Stdout,
		Stderr:     c.Stderr,
		Session:    c.Session,
		Timeout:    c.Timeout,
	}

	// make deep copies
	c2.Command = append(c2.Command, c.Command...)
	c2.CheckedIn = append(c2.CheckedIn, c.CheckedIn...)

	c2.FilesSend = append(c2.FilesSend, c.FilesSend...)
	c2.FilesRecv = append(c2.FilesRecv, c.FilesRecv...)

	if c.Filter != nil {
		c2.Filter = new(Filter)
		*c2.Filter = *c.Filter
	}

	if c.Level != nil {
		c2.Level = new(log.Level)
		*c2.Level = *c.Level
	}

	if c.ConnTest != nil {
		c2.ConnTest = new(ConnTest)
		*c2.ConnTest = *c.ConnTest
	}

	return c2
}
