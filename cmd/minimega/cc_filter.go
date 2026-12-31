// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"

	"github.com/sandia-minimega/minimega/v2/internal/ron"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// ccFilterAll is the "cc with-filter" value that matches every client.
const ccFilterAll = "all"

// localSession is the session of the commands typed at the console of the
// minimega process itself.
const localSession = "console"

// socketSessions counts the command socket connections, to name their
// sessions.
var socketSessions atomic.Uint64

// newSocketSession returns the session of a new command socket connection.
func newSocketSession() string {
	return fmt.Sprintf("socket-%d", socketSessions.Add(1))
}

// ccFilter is a cc filter: the id=value pairs as they were given, and the
// filter that ron matches clients with. The zero value matches every client.
// A ccFilter is not changed after newCCFilter returns it.
type ccFilter struct {
	args   []string
	filter *ron.Filter
}

// newCCFilter parses the id=value pairs of a filter. No pairs give the filter
// that matches every client.
func newCCFilter(args []string) (ccFilter, error) {
	if len(args) == 0 {
		return ccFilter{}, nil
	}

	filter := &ron.Filter{}

	for _, v := range args {
		parts := strings.SplitN(v, "=", 2)
		if len(parts) != 2 {
			return ccFilter{}, fmt.Errorf("malformed id=value pair: %v", v)
		}

		switch strings.ToLower(parts[0]) {
		case "uuid":
			filter.UUID = strings.ToLower(parts[1])
		case "hostname":
			filter.Hostname = parts[1]
		case "arch":
			filter.Arch = parts[1]
		case "os":
			filter.OS = parts[1]
		case "ip":
			filter.IP = parts[1]
		case "mac":
			filter.MAC = parts[1]
		case "tag":
			// Explicit filter on tag
			parts = parts[1:]
			fallthrough
		default:
			// Implicit filter on a tag or `vm info` field
			if filter.Tags == nil {
				filter.Tags = make(map[string]string)
			}

			// Split on `=` or `:` -- who cares if they did `tag=foo=bar`,
			// `tag=foo:bar` or `foo=bar`. `=` takes precedence.
			if strings.Contains(parts[0], "=") {
				parts = strings.SplitN(parts[0], "=", 2)
			} else if strings.Contains(parts[0], ":") {
				parts = strings.SplitN(parts[0], ":", 2)
			}

			if len(parts) == 1 {
				filter.Tags[parts[0]] = ""
			} else if len(parts) == 2 {
				filter.Tags[parts[0]] = parts[1]
			}
		}
	}

	return ccFilter{args: append([]string(nil), args...), filter: filter}, nil
}

// parseCCWithFilter parses the filter of a "cc with-filter" command: ccFilterAll
// or id=value pairs in one argument, split as minicli splits a command.
func parseCCWithFilter(value string) (ccFilter, error) {
	if value == ccFilterAll {
		return ccFilter{}, nil
	}

	args, err := minicli.Fields(value)
	if err != nil {
		return ccFilter{}, fmt.Errorf("invalid filter `%v`: %w", value, err)
	}

	if len(args) == 0 {
		return ccFilter{}, fmt.Errorf("empty filter, use `%v` to match every client", ccFilterAll)
	}

	// Fields stops at a comment, which would drop the pairs after it.
	if all, err := minicli.Fields(value + " end"); err != nil || len(all) != len(args)+1 {
		return ccFilter{}, fmt.Errorf("invalid filter `%v`: a pair with a `%v` must be quoted", value, minicli.CommentLeader)
	}

	return newCCFilter(args)
}

// checkPairs returns an error if a pair of f matches every client by itself,
// such as "uuid=" from a script with an unset value. Only the host where "cc
// with-filter" was entered calls it: "cc filter" accepts such a pair, and the
// commands of its connection name the filter as it is.
func (f ccFilter) checkPairs() error {
	for _, v := range f.args {
		one, err := newCCFilter([]string{v})
		if err != nil {
			return err
		}

		p := one.filter
		tag, noKey := p.Tags[""]

		if noKey && tag == "" || len(p.Tags) == 0 && p.UUID+p.Hostname+p.Arch+p.OS+p.IP+p.MAC == "" {
			return fmt.Errorf("no value in `%v`, use `%v` to match every client", v, ccFilterAll)
		}
	}

	return nil
}

// withFilterValue returns the "cc with-filter" value that parseCCWithFilter
// parses into f.
func (f ccFilter) withFilterValue() (string, error) {
	if f.filter == nil {
		return ccFilterAll, nil
	}

	// Without the pairs the value would be ccFilterAll, which matches every
	// client.
	if len(f.args) == 0 {
		return "", errors.New("cc filter has no id=value pairs")
	}

	return minicli.Join(f.args), nil
}

// table writes f to resp as "cc filter" shows it. The filter that matches
// every client has no rows.
func (f ccFilter) table(resp *minicli.Response) {
	if f.filter == nil {
		return
	}

	resp.Header = []string{"uuid", "hostname", "arch", "os", "ip", "mac", "tags"}
	row := []string{
		f.filter.UUID,
		f.filter.Hostname,
		f.filter.Arch,
		f.filter.OS,
		fmt.Sprintf("%v", f.filter.IP),
		fmt.Sprintf("%v", f.filter.MAC),
	}

	// encode the tags using JSON
	tags, err := json.Marshal(f.filter.Tags)
	if err != nil {
		log.Warn("Unable to json marshal tags: %v", err)
	} else if f.filter.Tags == nil {
		tags = []byte("{}")
	}
	row = append(row, string(tags))

	resp.Tabular = append(resp.Tabular, row)
}

// ccFilters holds the cc filters of one namespace on this host.
//
// "cc filter" and "clear cc filter" from a session, such as a command socket
// connection, set the filter of that session: other sessions cannot change the
// clients that its cc commands reach. They also set the shared filter, which
// is the filter of the commands that have no session and of the sessions that
// have not set or cleared a filter in this namespace themselves. The shared
// filter is what "cc filter" was before sessions had their own filter, so
// clients that open a connection for each command keep working.
//
// The zero value is ready to use.
type ccFilters struct {
	mu       sync.Mutex
	shared   ccFilter
	sessions map[string]ccFilter
}

// set sets the shared filter and, when session is not empty, the filter of
// session to f. The zero ccFilter clears them.
func (s *ccFilters) set(session string, f ccFilter) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.shared = f

	if session == "" {
		return
	}

	if s.sessions == nil {
		s.sessions = make(map[string]ccFilter)
	}

	s.sessions[session] = f
}

// setSession sets the filter of session to f. The shared filter does not
// change. The zero ccFilter clears it.
func (s *ccFilters) setSession(session string, f ccFilter) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.sessions == nil {
		s.sessions = make(map[string]ccFilter)
	}

	s.sessions[session] = f
}

// get returns the filter for the cc commands of session. own is true when
// session has set or cleared a filter itself. Otherwise the filter is the
// shared one.
func (s *ccFilters) get(session string) (f ccFilter, own bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if session != "" {
		if f, ok := s.sessions[session]; ok {
			return f, true
		}
	}

	return s.shared, false
}

// drop forgets the filter of session, which then uses the shared filter
// again. The shared filter does not change.
func (s *ccFilters) drop(session string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	delete(s.sessions, session)
}

// ccPrefix is the prefix that a namespace gives to its new cc commands on
// this host. Connections share it. The zero value is ready to use.
type ccPrefix struct {
	mu     sync.Mutex
	prefix string
}

func (p *ccPrefix) set(prefix string) {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.prefix = prefix
}

func (p *ccPrefix) get() string {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.prefix
}

// dropCCSession forgets the cc filters of session in all namespaces. It is
// called when the session ends.
func dropCCSession(session string) {
	namespaceLock.Lock()
	defer namespaceLock.Unlock()

	for _, ns := range namespaces {
		ns.ccFilters.drop(session)
	}
}

// ccUsesFilter reports whether the cc command c is sent to the clients that
// match a filter. These are the commands that "cc with-filter" accepts.
func ccUsesFilter(c *minicli.Command) bool {
	for _, k := range []string{
		"send", "recv", "exec", "exec-once", "background", "background-once", "log", "test-conn",
	} {
		if c.BoolArgs[k] {
			return true
		}
	}

	if c.BoolArgs["process"] {
		return c.BoolArgs["kill"] || c.BoolArgs["killall"]
	}

	return c.BoolArgs["rtunnel"] && !c.BoolArgs["list"]
}

// ccCommandFilter returns the filter for the cc command c: the filter that c
// names with "cc with-filter", else the filter of the session of c in ns.
func (ns *Namespace) ccCommandFilter(c *minicli.Command) (*ron.Filter, error) {
	if c.BoolArgs["with-filter"] {
		f, err := parseCCWithFilter(c.StringArgs["filter"])
		if err != nil {
			return nil, err
		}

		return f.filter, nil
	}

	f, _ := ns.ccFilters.get(c.Session)

	return f.filter, nil
}

// ccOrigin does the work that a cc command needs once, on the host where it
// was entered, before the command goes to the hosts of the namespace. It
// returns the command to send to the hosts. If it returns true, it has already
// written the response and the command is not sent.
//
// The filter of a session is kept on this host only, so a command that uses
// it is sent to the hosts with the filter named in it, as "cc with-filter".
func ccOrigin(c *minicli.Command, respChan chan<- minicli.Responses) (*minicli.Command, bool) {
	return ccOriginIn(&resolveNamespace(c).ccFilters, c, respChan)
}

// ccOriginIn is ccOrigin with filters, the cc filters of the namespace of c
// on this host.
func ccOriginIn(filters *ccFilters, c *minicli.Command, respChan chan<- minicli.Responses) (*minicli.Command, bool) {
	switch {
	case c.BoolArgs["filter"]:
		args := c.ListArgs["filter"]

		if len(args) == 0 {
			// Each host shows its shared filter, unless the session has its own.
			f, own := filters.get(c.Session)
			if !own {
				return c, false
			}

			resp := &minicli.Response{Host: hostname}
			f.table(resp)
			respChan <- minicli.Responses{resp}

			return nil, true
		}

		f, err := newCCFilter(args)
		if err != nil {
			respChan <- errResp(err)
			return nil, true
		}

		// The hosts set their shared filter when they get the command.
		filters.set(c.Session, f)

		return c, false
	case c.BoolArgs["with-filter"]:
		f, err := parseCCWithFilter(c.StringArgs["filter"])
		if err == nil {
			err = f.checkPairs()
		}

		if err != nil {
			respChan <- errResp(err)
			return nil, true
		}

		return c, false
	case ccUsesFilter(c):
		f, own := filters.get(c.Session)
		if !own {
			return c, false
		}

		c2, err := ccWithFilter(c, f)
		if err != nil {
			respChan <- errResp(err)
			return nil, true
		}

		return c2, false
	}

	return c, false
}

// ccWithFilter returns a copy of the cc command c that names the filter f
// with "cc with-filter". c must be a command that uses a filter and names
// none.
//
// The command is compiled again from its text, as it is for each host. The
// pairs of f are final: the preprocessor does not change the filter of "cc
// with-filter" (see cliPreprocessor).
func ccWithFilter(c *minicli.Command, f ccFilter) (*minicli.Command, error) {
	original := strings.TrimSpace(c.Original)

	i := strings.IndexFunc(original, unicode.IsSpace)
	if i < 0 {
		return nil, fmt.Errorf("cannot add a filter to `%v`", c.Original)
	}

	value, err := f.withFilterValue()
	if err != nil {
		return nil, fmt.Errorf("cannot add a filter to `%v`: %w", c.Original, err)
	}

	text := original[:i] + " with-filter " + minicli.Join([]string{value}) + original[i:]

	c2, err := minicli.Compile(text)
	if err != nil {
		return nil, fmt.Errorf("cannot add a filter to `%v`: %w", c.Original, err)
	}

	if c2 == nil || !c2.BoolArgs["with-filter"] || !ccUsesFilter(c2) {
		return nil, errors.New("cannot add a filter to `" + c.Original + "`")
	}

	c2.SetSource(c.Source)
	c2.SetNamespace(c.Namespace)
	c2.SetSession(c.Session)
	c2.SetRecord(c.Record)
	c2.SetPreprocess(c.Preprocess)

	return c2, nil
}

// ccHandlerPrefix returns the words that all the patterns of the handler of c
// start with, such as "cc" or "clear cc".
func ccHandlerPrefix(c *minicli.Command) string {
	if h := c.Handler(); h != nil {
		return h.SharedPrefix
	}

	return ""
}

// ccOriginRun does the work of ccOrigin for sub, the command that "ns run"
// sends to the hosts of the namespace. "ns run" sends the command to each
// host as a command of the namespace, so the cc handlers cannot tell on
// which host it was entered. It returns the command to send and the update
// of the filter of the session, or nil for no update. The caller runs the
// update after a host accepts the command, because a command that sub wraps
// it in, such as ".width", can reject it (see ccRunUpdate). If ccOriginRun
// returns true, it has already written the response and no command is sent.
//
// A "cc filter" or "clear cc filter" that is sent this way sets the filter of
// the session, as it does when it is not sent with "ns run", and each host
// sets its shared filter. A "clear cc" makes the session use the shared filter
// again. When sub runs the command in another namespace with "namespace", the
// command uses and changes the filter of the session in that namespace.
func ccOriginRun(sub *minicli.Command, respChan chan<- minicli.Responses) (*minicli.Command, *ccRunUpdate, bool) {
	leaf := sub
	preprocess := sub.Preprocess

	// the namespace that a "namespace" command in sub names, if any
	var name string

	var filtered, hidden bool

	for leaf.Subcommand != nil {
		prefix := ccHandlerPrefix(leaf)

		// a ".filter" can drop the error of a wrapper inside it
		if filtered && ccRejectingWrappers[prefix] {
			hidden = true
		}

		filtered = filtered || prefix == ".filter"

		switch prefix {
		case ".preprocess":
			// the hosts run the command that ".preprocess" wraps with its value
			preprocess = leaf.BoolArgs["true"]
		case "namespace":
			n, ok := ccRunNamespaceName(leaf.StringArgs["name"], preprocess)
			if !ok {
				// the hosts reject the command, see cliNamespace
				return sub, nil, false
			}

			name = n
		}

		leaf = leaf.Subcommand
	}

	// cliNamespace sets the namespace of leaf when it runs, on each host. A
	// namespace that does not exist on this host has no filter of the session
	// yet, and is not created here.
	filters := &ccFilters{}
	if name == "" {
		filters = &resolveNamespace(leaf).ccFilters
	} else if ns := findNamespace(name); ns != nil {
		filters = &ns.ccFilters
	}

	session := leaf.Session

	// update returns the update of the filter of the session. Each host sets
	// its shared filter when it runs the command.
	update := func(fn func(*ccFilters)) *ccRunUpdate {
		if session == "" {
			return nil
		}

		apply := func() {
			if name == "" {
				fn(filters)
			} else if ns := findNamespace(name); ns != nil {
				// the command can create the namespace on this host
				fn(&ns.ccFilters)
			}
		}

		return &ccRunUpdate{apply: apply, hidden: hidden}
	}

	switch ccHandlerPrefix(leaf) {
	case "clear cc":
		switch {
		case leaf.BoolArgs["filter"]:
			return sub, update(func(s *ccFilters) { s.setSession(session, ccFilter{}) }), false
		case len(leaf.BoolArgs) == 0:
			return sub, update(func(s *ccFilters) { s.drop(session) }), false
		}

		return sub, nil, false
	case "cc":
		if leaf.BoolArgs["filter"] && len(leaf.ListArgs["filter"]) > 0 {
			f, err := ccRunFilter(leaf.ListArgs["filter"], preprocess)
			if err != nil {
				// a rejected filter is not sent to the hosts
				respChan <- errResp(err)
				return nil, nil, true
			}

			return sub, update(func(s *ccFilters) { s.setSession(session, f) }), false
		}
	default:
		return sub, nil, false
	}

	out, done := ccOriginIn(filters, leaf, respChan)
	if done {
		return nil, nil, true
	}

	if out == leaf {
		return sub, nil, false
	}

	// Put the command that names the filter where the command was, after
	// the commands that sub wraps it in, such as ".annotate false".
	if !strings.HasSuffix(sub.Original, leaf.Original) {
		respChan <- errResp(fmt.Errorf("cannot add a filter to `%v`", sub.Original))
		return nil, nil, true
	}

	c2, err := minicli.Compile(strings.TrimSuffix(sub.Original, leaf.Original) + out.Original)
	if err != nil || c2 == nil {
		respChan <- errResp(fmt.Errorf("cannot add a filter to `%v`", sub.Original))
		return nil, nil, true
	}

	c2.SetSource(sub.Source)
	c2.SetNamespace(sub.Namespace)
	c2.SetSession(sub.Session)
	c2.SetRecord(sub.Record)
	c2.SetPreprocess(sub.Preprocess)

	return c2, nil, false
}

// ccRejectingWrappers are the commands that can wrap the command that "ns
// run" sends and that reject their own argument before they run it, see
// pkg/minicli/builtins.go. A "namespace" with a name that is not valid also
// rejects it, see ccOriginRun. An argument that the preprocessor rejects,
// such as a "file:" value that does not exist, is not covered.
var ccRejectingWrappers = map[string]bool{".width": true, ".filter": true}

// ccRunUpdate is an update of the filter of a session that ccOriginRun
// returns. The caller runs apply after a host accepts the command: when a
// response has no error, or when there is no response, because ".filter" can
// drop all of them. When hidden is true, a ".filter" can also drop the error
// of a wrapper that rejected the command, so only a response with no error
// counts.
type ccRunUpdate struct {
	apply  func()
	hidden bool
}

// accepted reports whether the hosts accepted the command, from whether a
// response has no error and the number of responses.
func (u *ccRunUpdate) accepted(ok bool, responses int) bool {
	return ok || (responses == 0 && !u.hidden)
}

// ccRunNamespaceName returns the name of a "namespace" command that "ns run"
// sends, as the hosts get it, and whether it is valid (see cliNamespace).
// When preprocess is true, the hosts expand its environment variables. A name
// that the other preprocessors change is not valid before or after.
func ccRunNamespaceName(name string, preprocess bool) (string, bool) {
	if preprocess {
		name = os.ExpandEnv(name)
	}

	return name, validName.MatchString(name)
}

// ccRunFilter parses the id=value pairs of a "cc filter" that "ns run" sends.
// The preprocessor has not run on them yet on this host. When preprocess is
// true, the pairs go through it first, as they do on the hosts.
func ccRunFilter(args []string, preprocess bool) (ccFilter, error) {
	if preprocess {
		args = append([]string(nil), args...)

		for i, v := range args {
			v2, err := cliPreprocess(v)
			if err != nil {
				return ccFilter{}, err
			}

			args[i] = v2
		}
	}

	return newCCFilter(args)
}
