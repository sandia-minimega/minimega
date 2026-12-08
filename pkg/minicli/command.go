// Copyright 2015-2023 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package minicli

type Command struct {
	Original string // original raw input

	StringArgs map[string]string
	BoolArgs   map[string]bool
	ListArgs   map[string][]string

	Subcommand *Command // parsed command

	Call CLIFunc `json:"-"`

	// Record command in history (or not). Checked after the command is
	// executed so the CLIFunc can set Record according to its own logic.
	Record bool

	// Preprocess controls whether the Preprocessor is run for this command or
	// not. Must be set before the Command is executed.
	Preprocess bool

	// Set when the command is intentionally a No-op (the original string
	// contains just a comment). This was added to ensure that lines containing
	// only a comment are recorded in the history.
	Nop bool

	// Source allows developers to keep track of where the command originated
	// from. Setting and using this is entirely up to developers using minicli.
	Source string

	// Namespace names the namespace this command must run in, regardless of
	// which namespace happens to be active when it is dispatched. This is not
	// required.
	Namespace string

	// Session identifies the client session that issued this command, such as
	// one connection to a command socket. Commands of one session can share
	// state that commands of other sessions do not see. Setting and using this
	// is entirely up to developers using minicli. The empty string is no
	// session.
	Session string

	// exact tracks whether the command was formed from prefixes or not, can be
	// used to break ties if there is ambiguity.
	exact bool

	// handler is the Handler that the command was compiled for.
	handler *Handler
}

func newCommand(h *Handler) *Command {
	return &Command{
		StringArgs: make(map[string]string),
		BoolArgs:   make(map[string]bool),
		ListArgs:   make(map[string][]string),
		Call:       h.Call,
		exact:      true,
		handler:    h,
	}
}

// Handler returns the Handler whose pattern the command was compiled for. It
// is nil for a command that Compile did not return, such as one that was
// decoded from another process.
func (c *Command) Handler() *Handler {
	return c.handler
}

// SetSource sets the Source field for a command and all nested subcommands.
func (c *Command) SetSource(source string) {
	c.Source = source

	if c.Subcommand != nil {
		c.Subcommand.SetSource(source)
	}
}

// SetNamespace sets the Namespace field for a command and all nested subcommands.
func (c *Command) SetNamespace(namespace string) {
	c.Namespace = namespace

	if c.Subcommand != nil {
		c.Subcommand.SetNamespace(namespace)
	}
}

// SetSession sets the Session field for a command and all nested subcommands.
func (c *Command) SetSession(session string) {
	c.Session = session

	if c.Subcommand != nil {
		c.Subcommand.SetSession(session)
	}
}

// SetRecord sets the Record field for a command and all nested subcommands.
func (c *Command) SetRecord(record bool) {
	c.Record = record

	if c.Subcommand != nil {
		c.Subcommand.SetRecord(record)
	}
}

// SetPreprocess sets the Preprocess field for a command and all nested subcommands.
func (c *Command) SetPreprocess(v bool) {
	c.Preprocess = v

	if c.Subcommand != nil {
		c.Subcommand.SetPreprocess(v)
	}
}
