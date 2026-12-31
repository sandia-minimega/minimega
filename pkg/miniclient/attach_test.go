// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package miniclient

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/peterh/liner"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

const attachBanner = "CAUTION: calling 'quit' will cause the minimega daemon to exit\n" +
	"use 'disconnect' or ^d to exit just the minimega command line\n\n"

const quitWarning = "If you really want to stop the minimega daemon, enter 'quit' again"

func TestAttach(t *testing.T) {
	tests := []struct {
		name             string
		ns               string
		input            string
		wantCmds         []string
		wantPrompts      int
		wantQuitWarnings int
		wantErr          string
		wantLog          string
	}{
		{
			name:        "blank lines then disconnect",
			input:       "\n   \necho one\ndisconnect\necho never\n",
			wantCmds:    []string{"echo one"},
			wantPrompts: 4,
		},
		{
			name:        "end of input",
			input:       "echo one",
			wantCmds:    []string{"echo one"},
			wantPrompts: 2,
		},
		{
			name:             "quit twice",
			input:            "quit\nquit\n",
			wantCmds:         []string{"quit"},
			wantPrompts:      3,
			wantQuitWarnings: 1,
		},
		{
			name:             "command resets quit",
			input:            "quit\necho x\nquit\n",
			wantCmds:         []string{"echo x"},
			wantPrompts:      4,
			wantQuitWarnings: 2,
		},
		{
			name:             "namespace",
			ns:               "lab",
			input:            "echo one\nquit\nquit\n",
			wantCmds:         []string{`namespace "lab" echo one`, `namespace "lab" quit`},
			wantPrompts:      4,
			wantQuitWarnings: 1,
		},
		{
			name:        "server disconnects",
			input:       "die\necho never\n",
			wantCmds:    []string{"die"},
			wantPrompts: 1,
			wantErr:     "server disconnected",
		},
		// Bug: Attach looped forever when Prompt returned an error other than EOF or an abort.
		{
			name:    "invalid prompt",
			ns:      "bad\tns",
			input:   "echo never\n",
			wantLog: liner.ErrInvalidPrompt.Error(),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TERM", "dumb")

			fs := newFakeServer(t, serveCommands)
			mm := dial(t, fs.dir)
			rec := &fakePager{}
			mm.Pager = rec

			var logs bytes.Buffer
			log.AddLogger(t.Name(), &logs, log.ERROR, false)
			t.Cleanup(func() { log.DelLogger(t.Name()) })

			withStdin(t, tc.input)

			stdout, _ := captureOutput(t, func() {
				polltest.Within(t, "Attach", func() { mm.Attach(tc.ns) })
			})

			var gotCmds []string
			for _, r := range fs.requests() {
				gotCmds = append(gotCmds, r.Command)
			}

			if diff := cmp.Diff(tc.wantCmds, gotCmds, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("server commands mismatch (-want +got):\n%s", diff)
			}

			var wantPages []string
			for _, c := range tc.wantCmds {
				if c != "die" {
					wantPages = append(wantPages, "ran: "+c)
				}
			}

			if diff := cmp.Diff(wantPages, rec.pages, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("pages mismatch (-want +got):\n%s", diff)
			}

			if !strings.HasPrefix(stdout, attachBanner) {
				t.Errorf("stdout = %q, want the prefix %q", stdout, attachBanner)
			}

			url := filepath.Join(fs.dir, "minimega")
			prompt := "minimega:" + url + "$ "

			if tc.ns != "" {
				prompt = "minimega:" + url + "[" + tc.ns + "]$ "
			}

			if got := strings.Count(stdout, prompt); got != tc.wantPrompts {
				t.Errorf("stdout has %d prompts %q, want %d; stdout:\n%s", got, prompt, tc.wantPrompts, stdout)
			}

			if got := strings.Count(stdout, quitWarning); got != tc.wantQuitWarnings {
				t.Errorf("stdout has %d quit warnings, want %d; stdout:\n%s", got, tc.wantQuitWarnings, stdout)
			}

			got := ""
			if err := mm.Error(); err != nil {
				got = err.Error()
			}
			if got != tc.wantErr {
				t.Errorf("Error() = %q, want %q", got, tc.wantErr)
			}

			if got := logs.String(); !strings.Contains(got, tc.wantLog) {
				t.Errorf("log = %q, want it to contain %q", got, tc.wantLog)
			}
		})
	}
}
