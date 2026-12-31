// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"go.uber.org/goleak"

	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

func TestMain(m *testing.M) {
	// main registers the handlers itself
	if os.Getenv(mainEnv) == "" {
		for i := range cliHandlers {
			minicli.MustRegister(&cliHandlers[i])
		}
		hostname = "h"

		// no command of rond has two responses
		minicli.MustRegister(&minicli.Handler{
			Patterns: []string{"test-two"},
			Call: func(_ *minicli.Command, out chan<- minicli.Responses) {
				out <- minicli.Responses{{Host: hostname, Response: "one"}}
				out <- minicli.Responses{{Host: hostname, Response: "two"}}
			},
		})
	}

	goleak.VerifyTestMain(m)
}

// Bug: rond -e split an argument with a space into two.
func TestJoinArgs(t *testing.T) {
	// one argument is a whole command
	for _, args := range [][]string{nil, {""}, {`exec echo "a b"`}, {"commands"}} {
		if got, want := joinArgs(args), strings.Join(args, ""); got != want {
			t.Errorf("joinArgs(%q) = %q, want %q", args, got, want)
		}
	}

	for _, args := range [][]string{
		{"exec", "a"},
		{"exec", "echo", "a b", "c"},
		{"exec", "sh", "-c", `echo "a\b" 'c'`},
		// minicli does not read each escape of strconv.Quote
		{"exec", "tab\tnew\nline\r", "a\u00a0b\x07"},
	} {
		line := joinArgs(args)
		c, err := minicli.Compile(line)
		if err != nil {
			t.Errorf("joinArgs(%q) = %q: %v", args, line, err)
		} else if diff := cmp.Diff(args[1:], c.ListArgs["command"]); diff != "" {
			t.Errorf("joinArgs(%q) = %q (-want +got):\n%v", args, line, diff)
		}
	}
}

// failingPrompter fails the given count of prompts and then gives io.EOF.
type failingPrompter struct {
	failures int

	prompts int
	history []string
}

func (p *failingPrompter) Prompt(string) (string, error) {
	p.prompts++
	if p.prompts <= p.failures {
		return "", errors.New("bad file descriptor")
	}

	return "", io.EOF
}

func (p *failingPrompter) AppendHistory(s string) { p.history = append(p.history, s) }

// A stdin that cannot be read, as nohup gives, made rond use a full core.
func TestREPLReadError(t *testing.T) {
	ring := log.NewRing(16)
	log.AddLogRing(t.Name(), ring, log.WARN)
	t.Cleanup(func() { log.DelLogger(t.Name()) })

	old := promptRetryDelay
	promptRetryDelay = 50 * time.Millisecond
	t.Cleanup(func() { promptRetryDelay = old })

	p := &failingPrompter{failures: 2}

	start := time.Now()
	repl(p)
	if d := time.Since(start); d < 2*promptRetryDelay {
		t.Errorf("repl took %v for two errors, want %v or longer", d, 2*promptRetryDelay)
	}

	if p.prompts != 3 {
		t.Errorf("repl prompted %d times, want 3", p.prompts)
	}
	if len(p.history) != 0 {
		t.Errorf("history = %q, want none", p.history)
	}

	if logged := ring.Dump(); len(logged) != 1 || !strings.Contains(logged[0], "bad file descriptor") {
		t.Errorf("log = %q, want the error one time", logged)
	}
}
