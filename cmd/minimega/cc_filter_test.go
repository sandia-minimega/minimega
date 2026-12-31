// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"encoding/gob"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/sandia-minimega/minimega/v2/internal/ron"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	"github.com/sandia-minimega/minimega/v2/pkg/miniclient"
)

func TestNewCCFilter(t *testing.T) {
	tests := []struct {
		args    []string
		want    *ron.Filter
		wantErr string
	}{
		{args: nil, want: nil},
		{args: []string{"uuid=ABC-def"}, want: &ron.Filter{UUID: "abc-def"}},
		{args: []string{"hostname=Foo"}, want: &ron.Filter{Hostname: "Foo"}},
		{args: []string{"arch=amd64", "os=linux"}, want: &ron.Filter{Arch: "amd64", OS: "linux"}},
		{args: []string{"ip=10.0.0.0/24", "mac=13:37:13:37:00:00"}, want: &ron.Filter{IP: "10.0.0.0/24", MAC: "13:37:13:37:00:00"}},
		{args: []string{"tag=foo"}, want: &ron.Filter{Tags: map[string]string{"foo": ""}}},
		{args: []string{"tag=foo=bar"}, want: &ron.Filter{Tags: map[string]string{"foo": "bar"}}},
		{args: []string{"tag=foo:bar"}, want: &ron.Filter{Tags: map[string]string{"foo": "bar"}}},
		{args: []string{"name=server", "vlan=DMZ"}, want: &ron.Filter{Tags: map[string]string{"name": "server", "vlan": "DMZ"}}},
		{args: []string{"note=two words"}, want: &ron.Filter{Tags: map[string]string{"note": "two words"}}},
		{args: []string{"bogus"}, wantErr: "malformed id=value pair: bogus"},
		{args: []string{"os=linux", "all"}, wantErr: "malformed id=value pair: all"},
	}

	for _, tt := range tests {
		t.Run(strings.Join(tt.args, " "), func(t *testing.T) {
			f, err := newCCFilter(tt.args)
			if tt.wantErr != "" {
				if err == nil || err.Error() != tt.wantErr {
					t.Fatalf("newCCFilter(%q) error = %v, want %q", tt.args, err, tt.wantErr)
				}

				return
			}

			if err != nil {
				t.Fatalf("newCCFilter(%q): %v", tt.args, err)
			}

			if !reflect.DeepEqual(f.filter, tt.want) {
				t.Errorf("newCCFilter(%q) filter = %+v, want %+v", tt.args, f.filter, tt.want)
			}
		})
	}
}

// newCCFilter must copy the pairs: the caller's slice belongs to a command
// that the preprocessor can change.
func TestNewCCFilterCopiesArgs(t *testing.T) {
	args := []string{"os=linux"}

	f, err := newCCFilter(args)
	if err != nil {
		t.Fatal(err)
	}

	args[0] = "os=windows"

	if got, err := f.withFilterValue(); err != nil || got != "os=linux" {
		t.Errorf("withFilterValue() = %q, %v after the caller changed its slice, want os=linux", got, err)
	}
}

// mustCCFilter returns the filter of the given id=value pairs.
func mustCCFilter(t *testing.T, args ...string) ccFilter {
	t.Helper()

	f, err := newCCFilter(args)
	if err != nil {
		t.Fatal(err)
	}

	return f
}

// A filter that has lost its pairs must not be written as the filter that
// matches every client.
func TestCCWithFilterValueNeedsPairs(t *testing.T) {
	if got, err := (ccFilter{}).withFilterValue(); err != nil || got != ccFilterAll {
		t.Errorf("withFilterValue() of no filter = %q, %v, want %q", got, err, ccFilterAll)
	}

	broken := ccFilter{filter: &ron.Filter{OS: "linux"}}

	if got, err := broken.withFilterValue(); err == nil {
		t.Errorf("withFilterValue() of a filter without pairs = %q, want an error", got)
	}

	c, err := minicli.Compile("cc exec hostname")
	if err != nil {
		t.Fatal(err)
	}

	if c2, err := ccWithFilter(c, broken); err == nil {
		t.Errorf("ccWithFilter with a filter without pairs = %q, want an error", c2.Original)
	}
}

func TestParseCCWithFilter(t *testing.T) {
	tests := []struct {
		value   string
		want    *ron.Filter
		wantErr string
	}{
		{value: "all", want: nil},
		{value: "uuid=abc", want: &ron.Filter{UUID: "abc"}},
		{value: "os=linux ip=10.0.0.1", want: &ron.Filter{OS: "linux", IP: "10.0.0.1"}},
		{value: `os=linux "note=two words"`, want: &ron.Filter{OS: "linux", Tags: map[string]string{"note": "two words"}}},
		{value: `'note=it''s'`, want: &ron.Filter{Tags: map[string]string{"note": "its"}}},
		{value: "", wantErr: "empty filter"},
		{value: "   ", wantErr: "empty filter"},
		{value: "ALL", wantErr: "malformed id=value pair: ALL"},
		{value: "all os=linux", wantErr: "malformed id=value pair: all"},
		{value: `"os=linux`, wantErr: "missing terminal"},
		{value: `os=linux "note=build#42" uuid=abc`, want: &ron.Filter{OS: "linux", UUID: "abc", Tags: map[string]string{"note": "build#42"}}},
		{value: "os=linux note=build#42 uuid=abc", wantErr: "must be quoted"},
		{value: "os=linux # uuid=abc", wantErr: "must be quoted"},
	}

	for _, tt := range tests {
		t.Run(tt.value, func(t *testing.T) {
			f, err := parseCCWithFilter(tt.value)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("parseCCWithFilter(%q) error = %v, want it to contain %q", tt.value, err, tt.wantErr)
				}

				return
			}

			if err != nil {
				t.Fatalf("parseCCWithFilter(%q): %v", tt.value, err)
			}

			if !reflect.DeepEqual(f.filter, tt.want) {
				t.Errorf("parseCCWithFilter(%q) filter = %+v, want %+v", tt.value, f.filter, tt.want)
			}
		})
	}
}

// ccFilterArgSets are filters with values that need quotes or escapes on the
// way through "cc with-filter".
var ccFilterArgSets = [][]string{
	nil,
	{"uuid=99d2c66f-7e8f-4a26-af92-3876284d33f5"},
	{"os=linux", "ip=10.0.0.0/24"},
	{"note=two words"},
	{"os=linux", "note=two words", "arch=amd64"},
	{`note=say "hi"`},
	{`note=it's`},
	{`path=C:\Users\me`},
	{"note=tab\there"},
	{"note=# not a comment"},
	{"tag=foo:bar", "tag=baz"},
	{"empty="},
	{"note=all"},
}

// The filter that ccWithFilter writes into a command must come back as the
// same filter on the host that compiles the command.
func TestCCWithFilterValueRoundTrip(t *testing.T) {
	for _, args := range ccFilterArgSets {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			want, err := newCCFilter(args)
			if err != nil {
				t.Fatal(err)
			}

			value, err := want.withFilterValue()
			if err != nil {
				t.Fatal(err)
			}

			got, err := parseCCWithFilter(value)
			if err != nil {
				t.Fatalf("parseCCWithFilter(%q): %v", value, err)
			}

			if !reflect.DeepEqual(got, want) {
				t.Errorf("parseCCWithFilter(%q) = %+v, want %+v", value, got, want)
			}

			// and through a whole command
			text := "cc with-filter " + minicli.Join([]string{value}) + " exec hostname"

			c, err := minicli.Compile(text)
			if err != nil {
				t.Fatalf("Compile(%q): %v", text, err)
			}

			if c.StringArgs["filter"] != value {
				t.Errorf("Compile(%q) filter = %q, want %q", text, c.StringArgs["filter"], value)
			}
		})
	}
}

func TestCCFilters(t *testing.T) {
	linux := mustCCFilter(t, "os=linux")
	windows := mustCCFilter(t, "os=windows")

	var s ccFilters

	check := func(session string, want ccFilter, wantOwn bool) {
		t.Helper()

		got, own := s.get(session)
		if !reflect.DeepEqual(got, want) || own != wantOwn {
			t.Errorf("get(%q) = %+v, %v, want %+v, %v", session, got, own, want, wantOwn)
		}
	}

	check("", ccFilter{}, false)
	check("a", ccFilter{}, false)

	// A session that sets a filter has its own. Other sessions and commands
	// with no session use the shared filter, which is the last one set.
	s.set("a", linux)
	check("a", linux, true)
	check("b", linux, false)
	check("", linux, false)

	s.set("b", windows)
	check("a", linux, true)
	check("b", windows, true)
	check("", windows, false)

	// Clearing is a filter of its own: the session does not go back to the
	// shared filter.
	s.set("b", ccFilter{})
	check("a", linux, true)
	check("b", ccFilter{}, true)
	check("", ccFilter{}, false)

	// A command with no session sets only the shared filter.
	s.set("", windows)
	check("a", linux, true)
	check("b", ccFilter{}, true)
	check("c", windows, false)

	// When a session ends, only its own filter goes away.
	s.drop("a")
	check("a", windows, false)
	check("b", ccFilter{}, true)

	s.drop("never-set")
	s.drop("")
	check("", windows, false)
}

// ccCommandExamples has one command for each pattern of "cc". uses is whether
// the command is sent to the clients that match a filter.
var ccCommandExamples = []struct {
	rest string
	uses bool
}{
	{"send foo bar", true},
	{"recv /etc/hosts", true},
	{"exec hostname", true},
	{"exec-once hostname", true},
	{"background sleep 10", true},
	{"background-once sleep 10", true},
	{"process kill 1234", true},
	{"process kill all", true},
	{"process killall sleep", true},
	{"log level debug", true},
	{"rtunnel 4444 localhost 80", true},
	{"test-conn tcp 10.0.0.1 22 wait 5s", true},
	{"test-conn udp 10.0.0.1 53 wait 5s aGVsbG8=", true},

	{"listen 9002", false},
	{"auto-update", false},
	{"auto-update true", false},
	{"clients", false},
	{"filter", false},
	{"filter os=linux", false},
	{"commands", false},
	{"prefix", false},
	{"prefix foo", false},
	{"process list all", false},
	{"responses all", false},
	{"responses 1 raw", false},
	{"exitcode 1 foo", false},
	{"tunnel foo 4444 localhost 80", false},
	{"tunnel close foo 1", false},
	{"tunnel list all", false},
	{"rtunnel list", false},
	{"rtunnel list foo", false},
	{"delete command 1", false},
	{"delete response 1", false},
}

// "cc with-filter" must accept exactly the commands that use a filter, so a
// filter is never given to a command that ignores it and ccOrigin can add the
// filter of a session to every command that uses one.
func TestCCWithFilterPatterns(t *testing.T) {
	if err := minicli.Validate(); err != nil {
		t.Fatal(err)
	}

	for _, tt := range ccCommandExamples {
		t.Run(tt.rest, func(t *testing.T) {
			plain, err := minicli.Compile("cc " + tt.rest)
			if err != nil {
				t.Fatalf("Compile(cc %v): %v", tt.rest, err)
			}

			if got := ccUsesFilter(plain); got != tt.uses {
				t.Errorf("ccUsesFilter(cc %v) = %v, want %v", tt.rest, got, tt.uses)
			}

			filtered, err := minicli.Compile("cc with-filter uuid=abc " + tt.rest)
			if !tt.uses {
				if err == nil {
					t.Errorf("Compile(cc with-filter uuid=abc %v) succeeded, want an invalid command", tt.rest)
				}

				return
			}

			if err != nil {
				t.Fatalf("Compile(cc with-filter uuid=abc %v): %v", tt.rest, err)
			}

			if !filtered.BoolArgs["with-filter"] || filtered.StringArgs["filter"] != "uuid=abc" {
				t.Errorf("cc with-filter uuid=abc %v: with-filter = %v, filter = %q", tt.rest, filtered.BoolArgs["with-filter"], filtered.StringArgs["filter"])
			}

			if !ccUsesFilter(filtered) {
				t.Errorf("ccUsesFilter(cc with-filter uuid=abc %v) = false, want true", tt.rest)
			}

			// Other than the filter, the command must parse as it does
			// without one, so that the same handler runs it.
			delete(filtered.BoolArgs, "with-filter")
			delete(filtered.StringArgs, "filter")

			if !reflect.DeepEqual(filtered.BoolArgs, plain.BoolArgs) ||
				!reflect.DeepEqual(filtered.StringArgs, plain.StringArgs) ||
				!reflect.DeepEqual(filtered.ListArgs, plain.ListArgs) {
				t.Errorf("cc with-filter uuid=abc %v parsed as %v %v %v, want %v %v %v", tt.rest,
					filtered.BoolArgs, filtered.StringArgs, filtered.ListArgs,
					plain.BoolArgs, plain.StringArgs, plain.ListArgs)
			}
		})
	}
}

func TestCCCommandFilter(t *testing.T) {
	ns := &Namespace{Name: "test"}

	filterOf := func(text, session string) *ron.Filter {
		t.Helper()

		c, err := minicli.Compile(text)
		if err != nil {
			t.Fatalf("Compile(%q): %v", text, err)
		}

		c.SetSession(session)

		f, err := ns.ccCommandFilter(c)
		if err != nil {
			t.Fatalf("ccCommandFilter(%q): %v", text, err)
		}

		return f
	}

	shared, _ := newCCFilter([]string{"os=shared"})
	own, _ := newCCFilter([]string{"os=own"})

	if got := filterOf("cc exec hostname", "a"); got != nil {
		t.Errorf("no filter set: filter = %+v, want none", got)
	}

	ns.ccFilters.set("", shared)
	ns.ccFilters.set("a", own)
	ns.ccFilters.set("", shared)

	for _, tt := range []struct {
		text, session string
		want          *ron.Filter
	}{
		{"cc exec hostname", "", &ron.Filter{OS: "shared"}},
		{"cc exec hostname", "other", &ron.Filter{OS: "shared"}},
		{"cc exec hostname", "a", &ron.Filter{OS: "own"}},
		{"cc with-filter os=named exec hostname", "a", &ron.Filter{OS: "named"}},
		{"cc with-filter os=named exec hostname", "", &ron.Filter{OS: "named"}},
		{"cc with-filter all exec hostname", "a", nil},
		{"cc with-filter all exec hostname", "", nil},
	} {
		if got := filterOf(tt.text, tt.session); !reflect.DeepEqual(got, tt.want) {
			t.Errorf("filter of %q in session %q = %+v, want %+v", tt.text, tt.session, got, tt.want)
		}
	}

	c, err := minicli.Compile("cc with-filter bogus exec hostname")
	if err != nil {
		t.Fatal(err)
	}

	if _, err := ns.ccCommandFilter(c); err == nil {
		t.Error("ccCommandFilter with a malformed filter succeeded, want an error")
	}

	// "cc with-filter" does not change a filter that was set.
	if got, _ := ns.ccFilters.get("a"); !reflect.DeepEqual(got, own) {
		t.Errorf("filter of session a = %+v after cc with-filter, want %+v", got, own)
	}

	if got, _ := ns.ccFilters.get(""); !reflect.DeepEqual(got, shared) {
		t.Errorf("shared filter = %+v after cc with-filter, want %+v", got, shared)
	}
}

func TestCCWithFilterCommand(t *testing.T) {
	for _, args := range ccFilterArgSets {
		for _, tt := range ccCommandExamples {
			if !tt.uses {
				continue
			}

			f, err := newCCFilter(args)
			if err != nil {
				t.Fatal(err)
			}

			c, err := minicli.Compile("cc   " + tt.rest)
			if err != nil {
				t.Fatal(err)
			}

			c.SetNamespace("exp")
			c.SetSession("a")
			c.SetPreprocess(true)

			c2, err := ccWithFilter(c, f)
			if err != nil {
				t.Fatalf("ccWithFilter(cc %v, %q): %v", tt.rest, args, err)
			}

			if c2.Namespace != "exp" || c2.Session != "a" || !c2.Preprocess || c2.Source != "" {
				t.Errorf("ccWithFilter(cc %v) = %+v, want the namespace, session and flags of the command", tt.rest, c2)
			}

			got, err := parseCCWithFilter(c2.StringArgs["filter"])
			if err != nil {
				t.Fatalf("filter of %q: %v", c2.Original, err)
			}

			if !reflect.DeepEqual(got, f) {
				t.Errorf("filter of %q = %+v, want %+v", c2.Original, got, f)
			}

			if !reflect.DeepEqual(c2.ListArgs, c.ListArgs) {
				t.Errorf("%q has list arguments %v, want %v", c2.Original, c2.ListArgs, c.ListArgs)
			}
		}
	}

	c, err := minicli.Compile("cc exec hostname")
	if err != nil {
		t.Fatal(err)
	}

	c2, err := ccWithFilter(c, mustCCFilter(t, "os=linux", "note=two words"))
	if err != nil {
		t.Fatal(err)
	}

	if want := `cc with-filter "os=linux \"note=two words\"" exec hostname`; c2.Original != want {
		t.Errorf("ccWithFilter(cc exec hostname) = %q, want %q", c2.Original, want)
	}

	for _, text := range []string{"cc", "cc clients", "cc filter os=linux"} {
		c, err := minicli.Compile(text)
		if err != nil {
			t.Fatal(err)
		}

		if c2, err := ccWithFilter(c, ccFilter{}); err == nil {
			t.Errorf("ccWithFilter(%q) = %q, want an error", text, c2.Original)
		}
	}
}

// The hosts of a namespace do not have the filter of a session, so the
// command that goes to them must name it.
func TestCCOriginNamesSessionFilterForHosts(t *testing.T) {
	ns, _ := newCCTestNamespace(t, "cc-origin", false)
	ns.Hosts["peer one"] = true

	run := func(text, session string) (*minicli.Command, minicli.Responses) {
		t.Helper()

		c, err := minicli.Compile(text)
		if err != nil {
			t.Fatalf("Compile(%q): %v", text, err)
		}

		c.SetNamespace(ns.Name)
		c.SetSession(session)

		out := make(chan minicli.Responses, 1)

		c2, done := ccOrigin(c, out)
		if done {
			return nil, <-out
		}

		return c2, nil
	}

	// A session with no filter of its own leaves the command as it is, for
	// the shared filter of each host.
	if c, _ := run("cc exec hostname", "a"); c == nil || c.Original != "cc exec hostname" {
		t.Fatalf("cc exec without a filter of its own = %+v, want the command unchanged", c)
	}

	if c, resps := run("cc filter os=linux uuid=abc", "a"); c == nil {
		t.Fatalf("cc filter was not sent to the hosts: %v", resps)
	}

	c, _ := run("cc exec hostname", "a")
	if c == nil || c.Original != `cc with-filter "os=linux uuid=abc" exec hostname` {
		t.Fatalf("cc exec with a filter of its own = %+v, want it to name the filter", c)
	}

	var local, mesh string

	for _, cmd := range namespaceCommands(ns, c) {
		if cmd.Source != ns.Name || cmd.Namespace != ns.Name {
			t.Errorf("%q: source = %q, namespace = %q, want %q", cmd.Original, cmd.Source, cmd.Namespace, ns.Name)
		}

		if strings.HasPrefix(cmd.Original, "mesh send") {
			mesh = cmd.Original
		} else {
			local = cmd.Original
		}
	}

	if want := `cc with-filter "os=linux uuid=abc" exec hostname`; local != want {
		t.Errorf("local command = %q, want %q", local, want)
	}

	if want := `mesh send "peer one" namespace "cc-origin" cc with-filter "os=linux uuid=abc" exec hostname`; mesh != want {
		t.Errorf("mesh command = %q, want %q", mesh, want)
	}

	// another session still has no filter of its own
	if c, _ := run("cc exec hostname", "b"); c == nil || c.Original != "cc exec hostname" {
		t.Errorf("cc exec in another session = %+v, want the command unchanged", c)
	}

	// a filter in the command wins, and is checked before the hosts get it
	if c, _ := run("cc with-filter uuid=def exec hostname", "a"); c == nil || c.Original != "cc with-filter uuid=def exec hostname" {
		t.Errorf("cc with-filter = %+v, want the command unchanged", c)
	}

	if c, resps := run("cc with-filter bogus exec hostname", "a"); c != nil || len(resps) != 1 || resps[0].Error != "malformed id=value pair: bogus" {
		t.Errorf("cc with-filter bogus = %+v, %v, want one error", c, resps)
	}

	if c, resps := run("cc filter bogus", "a"); c != nil || len(resps) != 1 || resps[0].Error != "malformed id=value pair: bogus" {
		t.Errorf("cc filter bogus = %+v, %v, want one error", c, resps)
	}

	// commands that use no filter are not changed
	if c, _ := run("cc clients", "a"); c == nil || c.Original != "cc clients" {
		t.Errorf("cc clients = %+v, want the command unchanged", c)
	}

	// The session sees its own filter, from this host alone.
	c, resps := run("cc filter", "a")
	if c != nil || len(resps) != 1 || len(resps[0].Tabular) != 1 || resps[0].Tabular[0][0] != "abc" || resps[0].Tabular[0][3] != "linux" {
		t.Errorf("cc filter in session a = %+v, %v, want its own filter", c, resps)
	}

	if c, _ := run("cc filter", "b"); c == nil {
		t.Error("cc filter in a session with no filter of its own was not sent to the hosts")
	}

	// After the session clears its filter, its commands must reach every
	// client, whatever the shared filter of a host is.
	clear, err := minicli.Compile("clear cc filter")
	if err != nil {
		t.Fatal(err)
	}

	clear.SetNamespace(ns.Name)
	clear.SetSession("a")
	clear.SetSource(ns.Name)

	if err := cliCCClear(ns, clear, &minicli.Response{}); err != nil {
		t.Fatal(err)
	}

	if c, _ := run("cc exec hostname", "a"); c == nil || c.Original != "cc with-filter all exec hostname" {
		t.Errorf("cc exec after clear cc filter = %+v, want it to name the filter all", c)
	}
}

// ccTestFilterString returns the filter as "cc commands" shows it, or "" for
// no filter.
func ccTestFilterString(f *ron.Filter) string {
	if f == nil {
		return ""
	}

	return f.String()
}

// ccTestClient is a cc client that records the commands it gets.
type ccTestClient struct {
	mu   sync.Mutex
	seen []string
}

// commands returns the sorted commands that the client got.
func (c *ccTestClient) commands() []string {
	c.mu.Lock()
	defer c.mu.Unlock()

	res := append([]string(nil), c.seen...)
	sort.Strings(res)

	return res
}

func (c *ccTestClient) has(command string) bool {
	for _, v := range c.commands() {
		if v == command {
			return true
		}
	}

	return false
}

// dialCCTestClient connects a client to the cc server that listens at path.
func dialCCTestClient(t *testing.T, path string, client *ron.Client) *ccTestClient {
	t.Helper()

	conn, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })

	if _, err := io.WriteString(conn, "RON"); err != nil {
		t.Fatal(err)
	}

	magic := make([]byte, len("RON"))
	if _, err := io.ReadFull(conn, magic); err != nil {
		t.Fatal(err)
	}

	enc, dec := gob.NewEncoder(conn), gob.NewDecoder(conn)

	hello := &ron.Message{Type: ron.MESSAGE_CLIENT, UUID: client.UUID, Version: "v1", Client: client}
	if err := enc.Encode(hello); err != nil {
		t.Fatal(err)
	}

	var ack ron.Message
	if err := dec.Decode(&ack); err != nil {
		t.Fatal(err)
	}

	res := &ccTestClient{}

	go func() {
		for {
			var m ron.Message
			if err := dec.Decode(&m); err != nil {
				return
			}

			if m.Type != ron.MESSAGE_COMMAND {
				continue
			}

			res.mu.Lock()
			for _, cmd := range m.Commands {
				res.seen = append(res.seen, strings.Join(cmd.Command, " "))
			}
			res.mu.Unlock()
		}
	}()

	return res
}

// newCCTestNamespace registers a namespace on this host alone with a cc server
// that needs no VMs. When listen is true, the cc server listens for clients at
// the returned path.
func newCCTestNamespace(t *testing.T, name string, listen bool) (*Namespace, string) {
	t.Helper()

	ccServer, err := ron.NewServer(t.TempDir(), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	ccServer.UseVMs = false
	t.Cleanup(ccServer.Destroy)

	ns := &Namespace{Name: name, Hosts: map[string]bool{hostname: true}, ccServer: ccServer}

	namespaceLock.Lock()
	namespaces[name] = ns
	namespaceLock.Unlock()

	t.Cleanup(func() {
		namespaceLock.Lock()
		delete(namespaces, name)
		namespaceLock.Unlock()
	})

	if !listen {
		return ns, ""
	}

	path := filepath.Join(t.TempDir(), "cc")
	if err := ccServer.ListenUnix(path); err != nil {
		t.Fatal(err)
	}

	// registered before the clients connect, so it runs after they close and
	// before Destroy
	t.Cleanup(func() {
		waitFor(t, "clients to disconnect", func() bool { return ccServer.Clients() == 0 })
	})

	return ns, path
}

// ccTestSocket serves the command socket in a new directory and returns the
// directory, for miniclient.Dial.
func ccTestSocket(t *testing.T) string {
	t.Helper()

	base := t.TempDir()

	ln, err := net.Listen("unix", filepath.Join(base, "minimega"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}

			go commandSocketHandle(conn)
		}
	}()

	return base
}

// ccTestConn is a connection to the command socket that runs commands in one
// namespace.
type ccTestConn struct {
	t    *testing.T
	ns   string
	conn *miniclient.Conn
}

func dialCCTestConn(t *testing.T, base, ns string) *ccTestConn {
	t.Helper()

	conn, err := miniclient.Dial(base)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })

	return &ccTestConn{t: t, ns: ns, conn: conn}
}

// run runs a command in the namespace of the connection and returns the
// responses. It fails the test on an error from minimega.
func (c *ccTestConn) run(command string) minicli.Responses {
	c.t.Helper()

	resps, err := c.try(command)
	if err != nil {
		c.t.Fatalf("%v: %v", command, err)
	}

	return resps
}

func (c *ccTestConn) try(command string) (minicli.Responses, error) {
	c.t.Helper()

	var (
		res minicli.Responses
		err error
	)

	for r := range c.conn.Run(fmt.Sprintf("namespace %q %v", c.ns, command)) {
		for _, resp := range r.Resp {
			if resp.Error != "" && err == nil {
				err = fmt.Errorf("%v", resp.Error)
			}

			res = append(res, resp)
		}
	}

	if connErr := c.conn.Error(); connErr != nil {
		c.t.Fatalf("%v: %v", command, connErr)
	}

	return res, err
}

// filter returns the filter that "cc filter" shows, as "uuid/os", or "" for
// no filter.
func (c *ccTestConn) filter() string {
	c.t.Helper()

	var rows []string

	for _, resp := range c.run("cc filter") {
		for _, row := range resp.Tabular {
			rows = append(rows, row[0]+"/"+row[3])
		}
	}

	return strings.Join(rows, ",")
}

// Two connections each set a filter and send commands. Each command must
// reach the clients of the filter of its own connection, whatever the other
// connection does in between.
func TestCCFilterPerConnection(t *testing.T) {
	const (
		uuid1 = "11111111-1111-1111-1111-111111111111"
		uuid2 = "22222222-2222-2222-2222-222222222222"
		uuid3 = "33333333-3333-3333-3333-333333333333"
	)

	ns, path := newCCTestNamespace(t, "cc-conn", true)
	other, _ := newCCTestNamespace(t, "cc-conn-other", false)

	clients := map[string]*ccTestClient{}
	for _, c := range []*ron.Client{
		{UUID: uuid1, OS: "linux"},
		{UUID: uuid2, OS: "linux"},
		{UUID: uuid3, OS: "windows"},
	} {
		clients[c.UUID] = dialCCTestClient(t, path, c)
	}

	waitFor(t, "clients to connect", func() bool { return ns.ccServer.Clients() == len(clients) })

	base := ccTestSocket(t)
	a := dialCCTestConn(t, base, ns.Name)
	b := dialCCTestConn(t, base, ns.Name)

	a.run("cc filter uuid=" + uuid1)
	b.run("cc filter uuid=" + uuid2)

	// each connection keeps its own filter
	a.run("cc exec a-1")
	b.run("cc exec b-1")

	if got := a.filter(); got != uuid1+"/" {
		t.Errorf("cc filter on a = %q, want its own filter %v", got, uuid1)
	}

	if got := b.filter(); got != uuid2+"/" {
		t.Errorf("cc filter on b = %q, want its own filter %v", got, uuid2)
	}

	// b clears its filter: b reaches every client, a is not changed
	b.run("clear cc filter")
	a.run("cc exec a-2")
	b.run("cc exec b-2")

	if got := b.filter(); got != "" {
		t.Errorf("cc filter on b after clear = %q, want none", got)
	}

	// a filter for one command does not use or change the filter of the
	// connection
	a.run("cc with-filter os=windows exec a-windows")
	a.run("cc with-filter all exec a-all")
	a.run(`cc with-filter "os=linux uuid=` + uuid2 + `" exec-once a-two-pairs`)
	a.run("cc exec a-3")

	if got := a.filter(); got != uuid1+"/" {
		t.Errorf("cc filter on a after cc with-filter = %q, want %v", got, uuid1)
	}

	// The filter of a connection is for one namespace.
	inOther := &ccTestConn{t: t, ns: other.Name, conn: a.conn}

	if got := inOther.filter(); got != "" {
		t.Errorf("cc filter on a in another namespace = %q, want none", got)
	}

	inOther.run("cc exec other-1")

	// A connection that never set a filter uses the last one that any
	// connection set, as separate "minimega -e" commands do.
	b.run("cc filter os=windows")

	c := dialCCTestConn(t, base, ns.Name)
	if got := c.filter(); got != "/windows" {
		t.Errorf("cc filter on a new connection = %q, want the shared filter os=windows", got)
	}

	c.run("cc exec c-1")
	a.run("cc exec a-4")

	// errors do not post a command
	if _, err := a.try("cc with-filter bogus exec a-bad"); err == nil || err.Error() != "malformed id=value pair: bogus" {
		t.Errorf("cc with-filter bogus = %v, want malformed id=value pair", err)
	}

	if _, err := a.try("cc with-filter uuid=" + uuid1 + " clients"); err == nil || !strings.Contains(err.Error(), "invalid command") {
		t.Errorf("cc with-filter with cc clients = %v, want invalid command", err)
	}

	// Every client gets the last command, after its other commands.
	a.run("cc with-filter all exec done")

	for uuid, client := range clients {
		waitFor(t, "client "+uuid+" to get the last command", func() bool { return client.has("done") })
	}

	want := map[string][]string{
		uuid1: {"a-1", "a-2", "a-3", "a-4", "a-all", "b-2", "done"},
		uuid2: {"a-all", "a-two-pairs", "b-1", "b-2", "done"},
		uuid3: {"a-all", "a-windows", "b-2", "c-1", "done"},
	}

	for uuid, client := range clients {
		if got := client.commands(); !reflect.DeepEqual(got, want[uuid]) {
			t.Errorf("client %v got commands %v, want %v", uuid, got, want[uuid])
		}
	}

	// "cc commands" shows the filter of each command.
	filters := map[string]string{}

	for _, cmd := range ns.ccServer.GetCommands() {
		filters[strings.Join(cmd.Command, " ")] = ccTestFilterString(cmd.Filter)
	}

	wantFilters := map[string]string{
		"a-1": "uuid=" + uuid1, "a-2": "uuid=" + uuid1, "a-3": "uuid=" + uuid1, "a-4": "uuid=" + uuid1,
		"b-1": "uuid=" + uuid2, "b-2": "",
		"a-windows": "os=windows", "a-all": "", "a-two-pairs": "uuid=" + uuid2 + " && os=linux",
		"c-1": "os=windows", "done": "",
	}

	if !reflect.DeepEqual(filters, wantFilters) {
		t.Errorf("filters of the commands = %v, want %v", filters, wantFilters)
	}

	var inOtherNS []string

	for _, cmd := range other.ccServer.GetCommands() {
		inOtherNS = append(inOtherNS, strings.Join(cmd.Command, " "))

		if cmd.Filter != nil {
			t.Errorf("command %v in the other namespace has filter %v, want none", cmd.Command, cmd.Filter)
		}
	}

	if !reflect.DeepEqual(inOtherNS, []string{"other-1"}) {
		t.Errorf("commands in the other namespace = %q, want [other-1]", inOtherNS)
	}

	// When a connection closes, its filter is dropped and the shared filter
	// stays.
	sessions := func(ns *Namespace) int {
		ns.ccFilters.mu.Lock()
		defer ns.ccFilters.mu.Unlock()

		return len(ns.ccFilters.sessions)
	}

	if got := sessions(ns); got != 2 {
		t.Errorf("namespace has the filters of %v sessions, want 2 (a and b)", got)
	}

	a.conn.Close()
	b.conn.Close()

	waitFor(t, "the filters of the closed connections to be dropped", func() bool { return sessions(ns) == 0 })

	if got := c.filter(); got != "/windows" {
		t.Errorf("cc filter on c after a and b closed = %q, want the shared filter os=windows", got)
	}
}

// Many connections set their own filter and send commands at the same time.
// No command may get the filter of another connection.
func TestCCFilterConcurrentConnections(t *testing.T) {
	const (
		workers    = 8
		iterations = 25
	)

	ns, _ := newCCTestNamespace(t, "cc-race", false)
	base := ccTestSocket(t)

	var wg sync.WaitGroup

	for i := 0; i < workers; i++ {
		wg.Add(1)

		go func(i int) {
			defer wg.Done()

			conn, err := miniclient.Dial(base)
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close()

			run := func(command string) {
				for r := range conn.Run(fmt.Sprintf("namespace %q %v", ns.Name, command)) {
					for _, resp := range r.Resp {
						if resp.Error != "" {
							t.Errorf("%v: %v", command, resp.Error)
						}
					}
				}
			}

			for j := 0; j < iterations; j++ {
				// odd workers set the filter of the connection, clear it,
				// and send a command that must reach every client
				if i%2 == 1 {
					run(fmt.Sprintf("cc filter uuid=worker-%d", i))
					run(fmt.Sprintf("cc exec filtered worker-%d", i))
					run("clear cc filter")
					run("cc exec cleared")

					continue
				}

				// even workers name the filter in the command, and set the
				// prefix that the connections share
				run(fmt.Sprintf("cc prefix worker-%d", i))
				run(fmt.Sprintf("cc with-filter uuid=worker-%d exec filtered worker-%d", i, i))
			}
		}(i)
	}

	wg.Wait()

	var filtered, cleared int

	for _, cmd := range ns.ccServer.GetCommands() {
		switch cmd.Command[0] {
		case "filtered":
			filtered++

			if want := "uuid=" + cmd.Command[1]; cmd.Filter == nil || cmd.Filter.String() != want {
				t.Errorf("command %v has filter %v, want %v", cmd.Command, cmd.Filter, want)
			}
		case "cleared":
			cleared++

			if cmd.Filter != nil {
				t.Errorf("command %v has filter %v, want none", cmd.Command, cmd.Filter)
			}
		}
	}

	if want := workers * iterations; filtered != want {
		t.Errorf("got %v filtered commands, want %v", filtered, want)
	}

	if want := workers / 2 * iterations; cleared != want {
		t.Errorf("got %v cleared commands, want %v", cleared, want)
	}
}

// "cc with-filter" rejects a pair that matches every client by itself.
func TestCCWithFilterRejectsEmptyPair(t *testing.T) {
	ns, _ := newCCTestNamespace(t, "cc-empty-pair", false)
	a := dialCCTestConn(t, ccTestSocket(t), ns.Name)

	for _, pair := range []string{"uuid=", "HostName=", "arch=", "os=", "ip=", "mac=", "tag=", "tag=:", "="} {
		for _, format := range []string{"cc with-filter %v exec x", `cc with-filter "os=linux %v" exec x`, "ns run cc with-filter %v exec x"} {
			command := fmt.Sprintf(format, pair)

			if _, err := a.try(command); err == nil || !strings.Contains(err.Error(), "no value in `"+pair+"`") {
				t.Errorf("%v = %v, want an error for %v", command, err, pair)
			}
		}
	}

	if got := ccTestCommandFilters(ns); len(got) != 0 {
		t.Errorf("commands = %v, want none", got)
	}

	// these match the clients that do not have the tag or the column
	a.run("cc with-filter name= exec column")
	a.run("cc with-filter tag=foo exec tag")

	want := map[string]string{"column": "name=", "tag": "foo="}
	if got := ccTestCommandFilters(ns); !reflect.DeepEqual(got, want) {
		t.Errorf("filters of the commands = %v, want %v", got, want)
	}
}

// "cc filter" accepts a pair that matches every client, and the last pair of a
// field counts. The commands of the connection must use exactly that filter.
func TestCCFilterKeepsEmptyPair(t *testing.T) {
	ns, _ := newCCTestNamespace(t, "cc-keep-empty-pair", false)
	a := dialCCTestConn(t, ccTestSocket(t), ns.Name)

	for i, filter := range []string{"uuid=", "uuid=abc uuid=", "uuid= uuid=abc", "os=linux ip=", "tag="} {
		a.run("cc filter " + filter)

		own, _ := ns.ccFilters.get("")

		for _, command := range []string{"direct", "ns-run"} {
			name := fmt.Sprintf("%v-%d", command, i)
			if command == "direct" {
				a.run("cc exec " + name)
			} else {
				a.run("ns run cc exec " + name)
			}

			if got, want := ccTestCommandFilters(ns)[name], ccTestFilterString(own.filter); got != want {
				t.Errorf("cc filter %v: filter of %v = %q, want %q", filter, name, got, want)
			}
		}
	}
}

// Another connection can change the active namespace while a command that names
// no namespace runs. The command must get the filter that the connection has in
// the namespace that it is sent to.
func TestCCFilterActiveNamespaceChanges(t *testing.T) {
	const iterations = 300

	names := []string{"cc-active-a", "cc-active-b"}
	base := ccTestSocket(t)

	var both []*Namespace

	conn, err := miniclient.Dial(base)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	run := func(command string) {
		t.Helper()

		for r := range conn.Run(command) {
			for _, resp := range r.Resp {
				if resp.Error != "" {
					t.Errorf("%v: %v", command, resp.Error)
				}
			}
		}
	}

	for _, name := range names {
		ns, _ := newCCTestNamespace(t, name, false)
		both = append(both, ns)
		run(fmt.Sprintf("namespace %v cc filter uuid=%v", name, name))
	}

	setActive := func(name string) (old string) {
		namespaceLock.Lock()
		defer namespaceLock.Unlock()

		old, namespace = namespace, name

		return old
	}

	old := setActive(names[0])
	defer setActive(old)

	stop, stopped := make(chan struct{}), make(chan struct{})

	go func() {
		defer close(stopped)

		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
				setActive(names[i%len(names)])
			}
		}
	}()

	for i := 0; i < iterations; i++ {
		run("cc exec direct")
		run("ns run cc exec ns-run")
	}

	close(stop)
	<-stopped

	var total int

	for _, ns := range both {
		for _, cmd := range ns.ccServer.GetCommands() {
			total++

			if want := "uuid=" + ns.Name; ccTestFilterString(cmd.Filter) != want {
				t.Errorf("%v in namespace %v has filter %q, want %q", cmd.Command, ns.Name, ccTestFilterString(cmd.Filter), want)
			}
		}
	}

	if want := 2 * iterations; total != want {
		t.Errorf("got %v commands, want %v", total, want)
	}
}

// A script that one connection reads sets and uses the filter of that
// connection.
func TestCCFilterReadScriptUsesSession(t *testing.T) {
	ns, _ := newCCTestNamespace(t, "cc-read", false)
	base := ccTestSocket(t)

	script := filepath.Join(t.TempDir(), "script.mm")
	if err := os.WriteFile(script, []byte("cc filter uuid=from-script\ncc exec in-script\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	a := dialCCTestConn(t, base, ns.Name)
	b := dialCCTestConn(t, base, ns.Name)

	b.run("cc filter uuid=b")
	a.run(minicli.Join([]string{"read", script}))
	b.run("cc filter uuid=b-again")
	a.run("cc exec after-script")

	want := map[string]string{"in-script": "uuid=from-script", "after-script": "uuid=from-script"}
	got := map[string]string{}

	for _, cmd := range ns.ccServer.GetCommands() {
		got[cmd.Command[0]] = ccTestFilterString(cmd.Filter)
	}

	if !reflect.DeepEqual(got, want) {
		t.Errorf("filters of the commands = %v, want %v", got, want)
	}
}

// ccTestCommandFilters returns the filter of each posted command, by the
// first word of the command.
func ccTestCommandFilters(ns *Namespace) map[string]string {
	res := map[string]string{}

	for _, cmd := range ns.ccServer.GetCommands() {
		res[cmd.Command[0]] = ccTestFilterString(cmd.Filter)
	}

	return res
}

// "ns run" sends a command to the hosts as a command of the namespace. A cc
// command that is sent this way must still use the filter of its connection.
func TestCCFilterNamespaceRunUsesSession(t *testing.T) {
	ns, _ := newCCTestNamespace(t, "cc-ns-run", false)
	base := ccTestSocket(t)

	a := dialCCTestConn(t, base, ns.Name)
	b := dialCCTestConn(t, base, ns.Name)

	a.run("cc filter uuid=a")
	b.run("cc filter uuid=b")

	a.run("ns run cc exec plain")
	a.run("ns run .annotate false cc exec wrapped")
	a.run("ns run cc with-filter uuid=named exec named")
	b.run("ns run cc exec other")

	if _, err := a.try("ns run cc with-filter bogus exec rejected"); err == nil || err.Error() != "malformed id=value pair: bogus" {
		t.Errorf("ns run cc with-filter bogus = %v, want a malformed pair", err)
	}

	// "ns run cc filter" shows the filter of the connection
	var shown []string

	for _, resp := range a.run("ns run cc filter") {
		for _, row := range resp.Tabular {
			shown = append(shown, row[0])
		}
	}

	if !reflect.DeepEqual(shown, []string{"a"}) {
		t.Errorf("ns run cc filter shows uuid %v, want [a]", shown)
	}

	// a rejected filter does not change the filter of the connection
	if _, err := a.try("ns run cc filter bogus"); err == nil || err.Error() != "malformed id=value pair: bogus" {
		t.Errorf("ns run cc filter bogus = %v, want a malformed pair", err)
	}

	a.run("cc exec after-rejected")

	want := map[string]string{
		"plain":          "uuid=a",
		"wrapped":        "uuid=a",
		"named":          "uuid=named",
		"other":          "uuid=b",
		"after-rejected": "uuid=a",
	}

	if got := ccTestCommandFilters(ns); !reflect.DeepEqual(got, want) {
		t.Errorf("filters of the commands = %v, want %v", got, want)
	}
}

// A "namespace" command that "ns run" sends runs its command in the namespace
// that it names. A cc command that is sent this way uses and changes the
// filter of the connection in that namespace, as it does without "ns run".
func TestCCFilterNamespaceRunNamedNamespace(t *testing.T) {
	red, _ := newCCTestNamespace(t, "cc-ns-run-red", false)
	blue, _ := newCCTestNamespace(t, "cc-ns-run-blue", false)
	base := ccTestSocket(t)

	a := dialCCTestConn(t, base, red.Name)
	aBlue := &ccTestConn{t: t, ns: blue.Name, conn: a.conn}
	// b changes the shared filter of blue, which a must not use
	b := dialCCTestConn(t, base, blue.Name)

	a.run("cc filter uuid=red")
	aBlue.run("cc filter uuid=blue")
	b.run("cc filter uuid=shared")

	inBlue := "ns run namespace " + blue.Name + " "

	// "cc filter" shows the filter of the connection in blue
	var shown []string

	for _, resp := range a.run(inBlue + "cc filter") {
		for _, row := range resp.Tabular {
			shown = append(shown, row[0])
		}
	}

	if !reflect.DeepEqual(shown, []string{"blue"}) {
		t.Errorf("ns run namespace %v cc filter shows uuid %v, want [blue]", blue.Name, shown)
	}

	a.run(inBlue + "cc exec run-exec")

	// the hosts get the name after the preprocessor
	t.Setenv("CC_TEST_NS", blue.Name)
	a.run("ns run namespace $CC_TEST_NS cc exec run-exec-env")

	a.run(inBlue + "cc filter uuid=x")
	b.run("cc filter uuid=shared-after-set")
	aBlue.run("cc exec blue-after-set")
	a.run("cc exec red-after-set")

	a.run(inBlue + "clear cc filter")
	b.run("cc filter uuid=shared-after-clear")
	aBlue.run("cc exec blue-after-clear")
	a.run("cc exec red-after-clear")

	wantBlue := map[string]string{
		"run-exec":         "uuid=blue",
		"run-exec-env":     "uuid=blue",
		"blue-after-set":   "uuid=x",
		"blue-after-clear": "",
	}

	if got := ccTestCommandFilters(blue); !reflect.DeepEqual(got, wantBlue) {
		t.Errorf("filters of the commands in %v = %v, want %v", blue.Name, got, wantBlue)
	}

	// "clear cc" drops the filter of the connection in blue, not in red. The
	// shared filter of red differs from the filter of a in red.
	dialCCTestConn(t, base, red.Name).run("cc filter uuid=red-shared")

	a.run(inBlue + "clear cc")
	b.run("cc filter uuid=shared-after-reset")
	aBlue.run("cc exec blue-after-reset")
	a.run("cc exec red-after-reset")

	// "clear cc" deleted the commands in blue that came before it
	wantBlue = map[string]string{"blue-after-reset": "uuid=shared-after-reset"}

	if got := ccTestCommandFilters(blue); !reflect.DeepEqual(got, wantBlue) {
		t.Errorf("filters of the commands in %v after clear cc = %v, want %v", blue.Name, got, wantBlue)
	}

	wantRed := map[string]string{
		"red-after-set":   "uuid=red",
		"red-after-clear": "uuid=red",
		"red-after-reset": "uuid=red",
	}

	if got := ccTestCommandFilters(red); !reflect.DeepEqual(got, wantRed) {
		t.Errorf("filters of the commands in %v = %v, want %v", red.Name, got, wantRed)
	}
}

// On the host where "ns run" was entered, a "namespace" command that names a
// namespace that does not exist there, or a name that is not valid, does not
// create a namespace or change the filters of another namespace.
func TestCCOriginRunNamedNamespace(t *testing.T) {
	const ghost = "cc-run-ghost"

	red, _ := newCCTestNamespace(t, "cc-run-red", false)
	red.ccFilters.set("a", mustCCFilter(t, "uuid=red"))

	t.Cleanup(func() {
		namespaceLock.Lock()
		delete(namespaces, ghost)
		namespaceLock.Unlock()
	})

	exists := func() bool {
		namespaceLock.Lock()
		defer namespaceLock.Unlock()

		_, ok := namespaces[ghost]

		return ok
	}

	for _, text := range []string{
		"namespace " + ghost + " cc exec hostname",
		"namespace " + ghost + " cc filter",
		"namespace " + ghost + " cc filter uuid=x",
		"namespace " + ghost + " clear cc filter",
		"namespace " + ghost + " clear cc",
		`namespace "not valid" cc exec hostname`,
		`namespace "not valid" cc filter uuid=x`,
		`namespace "not valid" clear cc filter`,
	} {
		c, err := minicli.Compile(text)
		if err != nil {
			t.Fatalf("Compile(%q): %v", text, err)
		}

		c.SetNamespace(red.Name)
		c.SetSession("a")

		out := make(chan minicli.Responses, 1)

		sub, update, done := ccOriginRun(c, out)
		if done {
			t.Errorf("%v: not sent to the hosts: %v", text, <-out)
			continue
		}

		if sub.Original != text {
			t.Errorf("%v: sent %q, want the command unchanged", text, sub.Original)
		}

		if update != nil {
			update.apply()
		}

		if exists() {
			t.Fatalf("%v: created namespace %v", text, ghost)
		}

		if f, own := red.ccFilters.get("a"); !own || ccTestFilterString(f.filter) != "uuid=red" {
			t.Errorf("%v: filter of the session in %v = %v (own %v), want uuid=red", text, red.Name, f.args, own)
		}
	}

	// A command with no session has no filter of a session to update.
	for _, text := range []string{
		"cc filter uuid=x",
		"clear cc filter",
		"clear cc",
		"namespace " + red.Name + " cc filter uuid=x",
	} {
		c, err := minicli.Compile(text)
		if err != nil {
			t.Fatalf("Compile(%q): %v", text, err)
		}

		c.SetNamespace(red.Name)

		out := make(chan minicli.Responses, 1)

		if sub, update, done := ccOriginRun(c, out); done || sub == nil || update != nil {
			t.Errorf("%v without a session: sub %v, update %v, done %v, want the command and no update", text, sub, update, done)
		}
	}
}

// A wrapper that rejects its argument does not run the "cc filter" or "clear
// cc filter" that "ns run" sends. The filter of the connection and the shared
// filter must not change.
func TestCCFilterNamespaceRunRejectedByWrapper(t *testing.T) {
	ns, _ := newCCTestNamespace(t, "cc-ns-run-rejected", false)
	base := ccTestSocket(t)

	a := dialCCTestConn(t, base, ns.Name)
	// c never sets a filter: it uses the filter that connections share
	c := dialCCTestConn(t, base, ns.Name)

	a.run("cc filter uuid=a")

	want := map[string]string{}

	for i, command := range []string{
		"ns run .width -1 cc filter uuid=c",
		"ns run .filter nonsense cc filter uuid=e",
		"ns run .width -1 clear cc filter",
	} {
		if _, err := a.try(command); err == nil {
			t.Errorf("%v: no error, want the wrapper to reject it", command)
		}

		a.run(fmt.Sprintf("cc exec session-%d", i))
		c.run(fmt.Sprintf("cc exec shared-%d", i))

		want[fmt.Sprintf("session-%d", i)] = "uuid=a"
		want[fmt.Sprintf("shared-%d", i)] = "uuid=a"
	}

	// ".filter" can drop the error of a wrapper inside it that rejected the
	// command
	for i, command := range []string{
		"ns run .filter host=no-such-host .width -1 cc filter uuid=z",
		"ns run .filter host=no-such-host .width -1 clear cc filter",
	} {
		a.run(command)
		a.run(fmt.Sprintf("cc exec hidden-%d", i))
		c.run(fmt.Sprintf("cc exec hidden-shared-%d", i))

		want[fmt.Sprintf("hidden-%d", i)] = "uuid=a"
		want[fmt.Sprintf("hidden-shared-%d", i)] = "uuid=a"
	}

	// a command that ".filter" drops all the responses of was not rejected
	a.run("ns run .filter host=no-such-host cc filter uuid=f")
	a.run("cc exec after-dropped")

	want["after-dropped"] = "uuid=f"

	if got := ccTestCommandFilters(ns); !reflect.DeepEqual(got, want) {
		t.Errorf("filters of the commands = %v, want %v", got, want)
	}
}

// The host where "ns run cc filter" was entered sets the filter of the
// connection. Only the hosts of the namespace set their shared filter, so it
// does not change on a host that is not one of them.
func TestCCFilterNamespaceRunNotAHost(t *testing.T) {
	ns, _ := newCCTestNamespace(t, "cc-ns-run-not-a-host", false)
	ns.Hosts = map[string]bool{}

	base := ccTestSocket(t)
	a := dialCCTestConn(t, base, ns.Name)

	a.run("ns run cc filter uuid=x")

	if f, own := ns.ccFilters.get(""); own || f.filter != nil || f.args != nil {
		t.Errorf("shared filter = %v (own %v), want none", f.args, own)
	}

	if got := a.filter(); got != "x/" {
		t.Errorf("cc filter of the connection = %q, want x/", got)
	}
}

// A "cc filter" or "clear cc filter" that "ns run" sends sets the filter of
// the connection, as it does without "ns run": a filter that another
// connection sets later does not change it. "ns run clear cc" makes the
// connection use the shared filter again.
func TestCCFilterNamespaceRunKeepsSession(t *testing.T) {
	t.Setenv("CC_TEST_RUN", "expanded")

	ns, _ := newCCTestNamespace(t, "cc-ns-run-keep", false)
	base := ccTestSocket(t)

	a := dialCCTestConn(t, base, ns.Name)
	b := dialCCTestConn(t, base, ns.Name)
	// c never sets a filter: it uses the filter that connections share
	c := dialCCTestConn(t, base, ns.Name)

	a.run("ns run cc filter uuid=a")
	c.run("cc exec shared-after-set")
	b.run("cc filter uuid=b")
	a.run("cc exec after-set")
	b.run("cc exec other-after-set")

	if got := a.filter(); got != "a/" {
		t.Errorf("cc filter after ns run cc filter = %q, want a/", got)
	}

	// a rejected filter does not change the filter of the connection
	if _, err := a.try("ns run cc filter bogus"); err == nil || err.Error() != "malformed id=value pair: bogus" {
		t.Errorf("ns run cc filter bogus = %v, want a malformed pair", err)
	}

	b.run("cc filter uuid=b-after-rejected")
	a.run("cc exec after-rejected")

	a.run("ns run .annotate false cc filter uuid=a-wrapped")
	b.run("cc filter uuid=b-after-wrapped")
	a.run("cc exec after-wrapped")

	// the pairs go through the preprocessor once, as they do on the hosts
	a.run("ns run cc filter note=$CC_TEST_RUN")
	b.run("cc filter uuid=b-after-preprocess")
	a.run("cc exec after-preprocess")

	a.run("ns run .preprocess false cc filter note=$CC_TEST_RUN")
	b.run("cc filter uuid=b-after-literal")
	a.run("cc exec after-literal")

	// "clear cc filter" is a filter of the connection's own
	a.run("ns run clear cc filter")
	c.run("cc exec shared-after-clear")
	b.run("cc filter uuid=b-after-clear")
	a.run("cc exec after-clear")
	b.run("cc exec other-after-clear")

	if got := a.filter(); got != "" {
		t.Errorf("cc filter after ns run clear cc filter = %q, want none", got)
	}

	want := map[string]string{
		"after-set":          "uuid=a",
		"shared-after-set":   "uuid=a",
		"other-after-set":    "uuid=b",
		"after-rejected":     "uuid=a",
		"after-wrapped":      "uuid=a-wrapped",
		"after-preprocess":   "note=expanded",
		"after-literal":      "note=$CC_TEST_RUN",
		"after-clear":        "",
		"shared-after-clear": "",
		"other-after-clear":  "uuid=b-after-clear",
	}

	if got := ccTestCommandFilters(ns); !reflect.DeepEqual(got, want) {
		t.Errorf("filters of the commands = %v, want %v", got, want)
	}

	// "clear cc" drops the filter of the connection
	a.run("cc filter uuid=a-last")
	a.run("ns run clear cc")
	b.run("cc filter uuid=b-last")
	a.run("cc exec after-reset")

	if got := ccTestCommandFilters(ns)["after-reset"]; got != "uuid=b-last" {
		t.Errorf("filter of after-reset = %q, want uuid=b-last", got)
	}
}

// "clear cc filter" gives the connection the filter that matches every
// client. "clear cc" puts the connection back as it was at first: it uses the
// filter that connections share.
func TestCCClearAndSessionFilter(t *testing.T) {
	ns, _ := newCCTestNamespace(t, "cc-clear", false)
	base := ccTestSocket(t)

	a := dialCCTestConn(t, base, ns.Name)
	b := dialCCTestConn(t, base, ns.Name)
	c := dialCCTestConn(t, base, ns.Name)

	// a connection that only resets cc has no filter of its own
	a.run("clear cc")
	b.run("cc filter uuid=b")
	a.run("cc exec shared-after-reset")

	// checked now, because the next "clear cc" deletes the command
	if got := ccTestCommandFilters(ns)["shared-after-reset"]; got != "uuid=b" {
		t.Errorf("filter of shared-after-reset = %q, want uuid=b", got)
	}

	// its own filter goes away with the reset, and so does the shared one
	a.run("cc filter uuid=a")
	a.run("clear cc")

	if got := a.filter(); got != "" {
		t.Errorf("cc filter after clear cc = %q, want none", got)
	}

	a.run("cc exec none-after-reset")
	c.run("cc exec none-for-others")

	b.run("cc filter uuid=b-again")
	a.run("cc exec shared-again")

	// "clear cc filter" is a filter of the connection's own
	a.run("clear cc filter")
	b.run("cc filter uuid=b-last")
	a.run("cc exec every-client")
	c.run("cc exec shared-for-others")

	// "clear cc" deleted the commands that came before it
	want := map[string]string{
		"none-after-reset":  "",
		"none-for-others":   "",
		"shared-again":      "uuid=b-again",
		"every-client":      "",
		"shared-for-others": "uuid=b-last",
	}

	if got := ccTestCommandFilters(ns); !reflect.DeepEqual(got, want) {
		t.Errorf("filters of the commands = %v, want %v", got, want)
	}
}

// The filter of a connection is final once it is set. The hosts must not put
// it through the preprocessor again when the command names it for them.
func TestCCSessionFilterIsNotPreprocessedAgain(t *testing.T) {
	t.Setenv("CC_TEST_HOME", "/expanded")
	t.Setenv("CC_TEST_NESTED", "$CC_TEST_HOME")

	ns, _ := newCCTestNamespace(t, "cc-preprocess", false)
	base := ccTestSocket(t)

	a := dialCCTestConn(t, base, ns.Name)

	// set without the preprocessor, used with it
	a.run(".preprocess false cc filter note=$CC_TEST_HOME")
	a.run("cc exec literal")

	// expanded once when it is set, to a value that could be expanded again
	a.run("cc filter note=$CC_TEST_NESTED")
	a.run("cc exec once")

	a.run("cc filter note=$CC_TEST_HOME")
	a.run("cc exec expanded")

	// the filter of "cc with-filter" is used as it is written, and the rest
	// of the command still goes through the preprocessor
	a.run("cc with-filter note=$CC_TEST_HOME exec named $CC_TEST_HOME")

	want := map[string]string{
		"literal":  "note=$CC_TEST_HOME",
		"once":     "note=$CC_TEST_HOME",
		"expanded": "note=/expanded",
		"named":    "note=$CC_TEST_HOME",
	}

	if got := ccTestCommandFilters(ns); !reflect.DeepEqual(got, want) {
		t.Errorf("filters of the commands = %v, want %v", got, want)
	}

	for _, cmd := range ns.ccServer.GetCommands() {
		if cmd.Command[0] == "named" && !reflect.DeepEqual(cmd.Command, []string{"named", "/expanded"}) {
			t.Errorf("command = %q, want the argument expanded", cmd.Command)
		}
	}
}

// ccPatternExample returns a command that the pattern compiles.
func ccPatternExample(items []minicli.PatternItem) string {
	var words []string

	for _, item := range items {
		switch {
		case item.IsOptional():
			// left out
		case item.IsLiteral():
			words = append(words, item.Text)
		case item.IsChoice():
			words = append(words, item.Options[0])
		default:
			words = append(words, "x")
		}
	}

	return strings.Join(words, " ")
}

// Every pattern of "cc" either uses a filter and has a "cc with-filter"
// pattern, or uses no filter and has none. A new cc command must be added to
// ccUsesFilter and to the patterns together.
func TestCCWithFilterCoversPatterns(t *testing.T) {
	var cc *minicli.Handler

	for i := range ccCLIHandlers {
		if ccCLIHandlers[i].SharedPrefix == "cc" {
			cc = &ccCLIHandlers[i]
		}
	}

	if cc == nil {
		t.Fatal("no handler for cc")
	}

	var plain, named []string

	for _, items := range cc.PatternItems {
		example := ccPatternExample(items)

		if rest, ok := strings.CutPrefix(example, "cc with-filter x "); ok {
			named = append(named, "cc "+rest)
			continue
		}

		c, err := minicli.Compile(example)
		if err != nil || c == nil {
			t.Fatalf("Compile(%q) = %v, %v", example, c, err)
		}

		if ccHandlerPrefix(c) != "cc" {
			t.Errorf("%q has the handler %q, want cc", example, ccHandlerPrefix(c))
		}

		if ccUsesFilter(c) {
			plain = append(plain, example)
		}
	}

	sort.Strings(plain)
	sort.Strings(named)

	if len(named) == 0 || !reflect.DeepEqual(plain, named) {
		t.Errorf("commands that use a filter:\n%v\ncommands that cc with-filter accepts:\n%v", strings.Join(plain, "\n"), strings.Join(named, "\n"))
	}
}
