// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"encoding/json"
	"errors"
	"fmt"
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

	return newCCFilter(args)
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
	ns := resolveNamespace(c)

	switch {
	case c.BoolArgs["filter"]:
		args := c.ListArgs["filter"]

		if len(args) == 0 {
			// Each host shows its shared filter, unless the session has its own.
			f, own := ns.ccFilters.get(c.Session)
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
		ns.ccFilters.set(c.Session, f)

		return c, false
	case c.BoolArgs["with-filter"]:
		if _, err := parseCCWithFilter(c.StringArgs["filter"]); err != nil {
			respChan <- errResp(err)
			return nil, true
		}

		return c, false
	case ccUsesFilter(c):
		f, own := ns.ccFilters.get(c.Session)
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
// which host it was entered. It returns the command to send. If it returns
// true, it has already written the response and no command is sent.
//
// A "cc filter" or "clear cc" that is sent this way sets the shared filter of
// each host, and the session uses the shared filter again.
func ccOriginRun(sub *minicli.Command, respChan chan<- minicli.Responses) (*minicli.Command, bool) {
	leaf := sub
	for leaf.Subcommand != nil {
		leaf = leaf.Subcommand
	}

	ns := resolveNamespace(leaf)

	switch ccHandlerPrefix(leaf) {
	case "clear cc":
		if leaf.BoolArgs["filter"] || len(leaf.BoolArgs) == 0 {
			ns.ccFilters.drop(leaf.Session)
		}

		return sub, false
	case "cc":
		if leaf.BoolArgs["filter"] && len(leaf.ListArgs["filter"]) > 0 {
			ns.ccFilters.drop(leaf.Session)

			return sub, false
		}
	default:
		return sub, false
	}

	out, done := ccOrigin(leaf, respChan)
	if done {
		return nil, true
	}

	if out == leaf {
		return sub, false
	}

	// Put the command that names the filter where the command was, after
	// the commands that sub wraps it in, such as ".annotate false".
	if !strings.HasSuffix(sub.Original, leaf.Original) {
		respChan <- errResp(fmt.Errorf("cannot add a filter to `%v`", sub.Original))
		return nil, true
	}

	c2, err := minicli.Compile(strings.TrimSuffix(sub.Original, leaf.Original) + out.Original)
	if err != nil || c2 == nil {
		respChan <- errResp(fmt.Errorf("cannot add a filter to `%v`", sub.Original))
		return nil, true
	}

	c2.SetSource(sub.Source)
	c2.SetNamespace(sub.Namespace)
	c2.SetSession(sub.Session)
	c2.SetRecord(sub.Record)
	c2.SetPreprocess(sub.Preprocess)

	return c2, false
}
