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
