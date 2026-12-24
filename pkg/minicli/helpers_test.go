// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package minicli

import "testing"

// startFlags are the default flags of the package, from before any test.
var startFlags = defaultFlags

// isolate gives the test a minicli of its own: the builtins and hs, the
// default flags, no aliases, no history, and the hostname "local". The state
// from before the test comes back in the cleanup.
func isolate(tb testing.TB, hs ...*Handler) {
	tb.Helper()

	oldHandlers, oldTrie, oldAliases, oldFlags := handlers, trie, aliases, defaultFlags
	oldHistory, oldTruncate, oldLen := history, firstHistoryTruncate, HistoryLen
	oldPreprocessor, oldHostname := Preprocessor, hostname

	tb.Cleanup(func() {
		handlers, trie, aliases, defaultFlags = oldHandlers, oldTrie, oldAliases, oldFlags
		history, firstHistoryTruncate, HistoryLen = oldHistory, oldTruncate, oldLen
		Preprocessor, hostname = oldPreprocessor, oldHostname
	})

	Reset()
	defaultFlags = startFlags
	aliases = map[string]string{}
	hostname = "local"

	for _, h := range builtinCLIHandlers {
		// Register appends to PatternItems, so a second registration must start without them
		h.PatternItems = nil
		MustRegister(&h)
	}

	for _, h := range hs {
		MustRegister(h)
	}
}

// canned returns a handler that sends each batch of batches, or none if
// batches is nil. The builtins write to the responses, so batches must build
// new ones for each call.
func canned(pattern string, batches func() []Responses) *Handler {
	return &Handler{
		Patterns: []string{pattern},
		Call: func(_ *Command, out chan<- Responses) {
			if batches == nil {
				return
			}

			for _, b := range batches() {
				out <- b
			}
		},
	}
}

// runLine runs line without recording it, and returns the batches in order.
func runLine(tb testing.TB, line string) []Responses {
	tb.Helper()

	out, err := ProcessString(line, false)
	if err != nil {
		tb.Fatalf("ProcessString(%q): %v", line, err)
	}

	var res []Responses
	for r := range out {
		res = append(res, r)
	}

	return res
}
