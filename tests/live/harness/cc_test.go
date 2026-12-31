// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package harness

import (
	"encoding/json"
	"net"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	"github.com/sandia-minimega/minimega/v2/pkg/miniclient"
)

// fakeCC is a minimega with one VM, host-a1, that answers each cc command it
// gets as command 7. The first `cc commands` after a command shows no
// responses yet.
type fakeCC struct {
	mu       sync.Mutex
	conns    int
	commands map[int][]string // by connection, without the namespace
	prefix   string
	posted   string // prefix of the posted command
	polls    int
	reject   string // text of the commands to answer with an error
}

func newFakeCC(t *testing.T) *fakeCC {
	t.Helper()

	f := &fakeCC{commands: make(map[int][]string)}

	oldFiles := MMFiles
	MMFiles = t.TempDir()
	t.Cleanup(func() { MMFiles = oldFiles })
	writeResponse(t, filepath.Join(MMFiles, Namespace, "miniccc_responses", "7"), "uuid-a1",
		map[string]string{"exitcode": "0", "stdout": "host-a1\n"})

	fakeMinimega(t, func(_ net.Conn, enc *json.Encoder, dec *json.Decoder) {
		f.mu.Lock()
		f.conns++
		conn := f.conns
		f.mu.Unlock()

		for {
			var r miniclient.Request
			if err := dec.Decode(&r); err != nil {
				return
			}
			resp := f.answer(conn, strings.TrimPrefix(r.Command, "namespace "+Namespace+" "))
			resp.Host = "minimega"
			enc.Encode(miniclient.Response{Resp: minicli.Responses{resp}})
		}
	})

	return f
}

func (f *fakeCC) answer(conn int, cmd string) *minicli.Response {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.commands[conn] = append(f.commands[conn], cmd)

	switch {
	case f.reject != "" && strings.Contains(cmd, f.reject):
		return &minicli.Response{Error: "rejected"}
	case cmd == "vm info":
		return &minicli.Response{Header: []string{"name", "uuid"}, Tabular: [][]string{{"host-a1", "uuid-a1"}}}
	case cmd == "cc commands":
		f.polls++
		responses := "0"
		if f.polls > 1 {
			responses = "1"
		}
		return &minicli.Response{
			Header: []string{"id", "prefix", "responses", "filter"},
			Tabular: [][]string{
				{"6", "other", "1", ""},
				{"7", f.posted, responses, "role=server && lan=a"},
			},
		}
	case cmd == "clear cc prefix":
		f.prefix = ""
	case strings.HasPrefix(cmd, "cc prefix "):
		f.prefix = strings.TrimPrefix(cmd, "cc prefix ")
	case strings.Contains(cmd, "exec "):
		f.posted, f.polls = f.prefix, 0
		return &minicli.Response{Data: 7}
	}

	return &minicli.Response{}
}

// sent returns the commands of a connection, counted from 1.
func (f *fakeCC) sent(conn int) []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]string(nil), f.commands[conn]...)
}

var wantCC = map[string]CCResult{"host-a1": {Stdout: "host-a1\n"}}

func TestCCRunNamesFilter(t *testing.T) {
	f := newFakeCC(t)
	if err := Connect(); err != nil {
		t.Fatal(err)
	}

	res, id := CCRun(t, "name=host-a1", "exec hostname", 1, 10*time.Second)
	if id != 7 || !reflect.DeepEqual(res, wantCC) {
		t.Errorf("CCRun = %v, %v, want %v, 7", res, id, wantCC)
	}

	sent := f.sent(1)
	if len(sent) == 0 || !strings.HasPrefix(sent[0], "cc prefix live") {
		t.Fatalf("sent %q, want a cc prefix first", sent)
	}
	want := []string{"cc with-filter name=host-a1 exec hostname", "clear cc prefix", "cc commands", "cc commands", "vm info"}
	if !reflect.DeepEqual(sent[1:], want) {
		t.Errorf("sent %q after the prefix, want %q", sent[1:], want)
	}

	if got, want := CCCommandFilter(t, id), "lan=a && role=server"; got != want {
		t.Errorf("CCCommandFilter = %q, want %q", got, want)
	}
	if got := CCResults(t, id); !reflect.DeepEqual(got, wantCC) {
		t.Errorf("CCResults = %v, want %v", got, wantCC)
	}
	if got := CCWait(t, id, 1, 10*time.Second); !reflect.DeepEqual(got, wantCC) {
		t.Errorf("CCWait = %v, want %v", got, wantCC)
	}
}

func TestCCRunClearsPrefixAfterError(t *testing.T) {
	f := newFakeCC(t)
	f.reject = "with-filter"
	if err := Connect(); err != nil {
		t.Fatal(err)
	}

	if _, _, err := ccTry("name=host-a1", "exec hostname", 1, 10*time.Second); err == nil || !strings.Contains(err.Error(), "rejected") {
		t.Errorf("error = %v, want the error of the command", err)
	}
	if sent := f.sent(1); len(sent) != 3 || sent[2] != "clear cc prefix" {
		t.Errorf("sent %q, want clear cc prefix last", sent)
	}
}

func TestConnCC(t *testing.T) {
	f := newFakeCC(t)

	a, b := NewConn(t), NewConn(t)
	a.MustRun(t, "cc filter name=host-a1")
	if rows := b.MustTable(t, "vm info"); len(rows) != 1 || rows[0]["name"] != "host-a1" {
		t.Errorf("vm info = %v, want host-a1", rows)
	}

	// the command goes out as given, on the connection that has the filter
	res, id := a.CC(t, "exec hostname", 1, 10*time.Second)
	if id != 7 || !reflect.DeepEqual(res, wantCC) {
		t.Errorf("CC = %v, %v, want %v, 7", res, id, wantCC)
	}
	res, id = a.CCCommand(t, "ns run cc exec hostname", 1, 10*time.Second)
	if id != 7 || !reflect.DeepEqual(res, wantCC) {
		t.Errorf("CCCommand = %v, %v, want %v, 7", res, id, wantCC)
	}

	// the connections can reach the server in either order
	first, second := f.sent(1), f.sent(2)
	if len(first) < len(second) {
		first, second = second, first
	}
	want := []string{
		"cc filter name=host-a1",
		"cc exec hostname", "cc commands", "cc commands", "vm info",
		"ns run cc exec hostname", "cc commands", "cc commands", "vm info",
	}
	if !reflect.DeepEqual(first, want) {
		t.Errorf("sent %q, want %q", first, want)
	}
	if want := []string{"vm info"}; !reflect.DeepEqual(second, want) {
		t.Errorf("other connection sent %q, want %q", second, want)
	}
}

func TestConnCCErrors(t *testing.T) {
	f := newFakeCC(t)
	f.reject = "bad"
	c := NewConn(t)

	if _, id, err := c.CCTry("exec bad", 1, 10*time.Second); err == nil || id != -1 {
		t.Errorf("rejected command: ID %v, error %v, want -1 and an error", id, err)
	}
	if _, id, err := c.CCTry("send file", 1, 10*time.Second); err == nil || id != -1 {
		t.Errorf("response without an ID: ID %v, error %v, want -1 and an error", id, err)
	}
	if _, id, err := c.CCTry("exec hostname", 2, 0); err == nil || id != 7 {
		t.Errorf("too few responses: ID %v, error %v, want 7 and an error", id, err)
	}

	c.Close()
	if _, err := c.Run("vm info"); err == nil {
		t.Error("ran a command on a closed connection")
	}
}
