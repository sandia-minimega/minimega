// Copyright 2018-2021 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

type Command struct {
	Command   string   `json:"command"`
	Columns   []string `json:"columns"`
	Filters   []string `json:"filters"`
	Namespace string   `json:"-"`

	// UserText is true for a command that the user wrote. Only for this one,
	// minimega replaces variables, and URLs with the file behind them.
	UserText bool `json:"-"`
}

// argEscaper writes only the escapes that minicli reads. %q also writes escapes
// such as \u00a0, which do not compile.
var argEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\r", `\r`, "\n", `\n`, "\t", `\t`)

// quote quotes an argument for a minimega command.
func quote(s string) string {
	return `"` + argEscaper.Replace(s) + `"`
}

// NewCommand creates a command with the correct namespace.
func NewCommand(r *http.Request) *Command {
	namespace := *f_namespace
	if namespace == "" {
		namespace = r.URL.Query().Get("namespace")
	}

	return &Command{
		Namespace: namespace,
	}
}

// unknownNamespaceHeader marks responses for namespaces that don't exist so
// that the web UI can tell them apart from other errors.
const unknownNamespaceHeader = "X-Minimega-Unknown-Namespace"

// listNamespacesFunc is a test seam for the namespace lookup.
var listNamespacesFunc = listNamespaces

// listNamespaces returns the namespaces that minimega lists. It returns an
// error when minimega does not answer, so that an outage is not mistaken for
// an empty listing.
func listNamespaces() ([]string, error) {
	var (
		names    []string
		errs     []error
		answered bool
	)

	// read every response: the client blocks until the channel is drained
	for resps := range run(&Command{Command: "namespace"}) {
		for _, resp := range resps.Resp {
			if resp.Error != "" {
				errs = append(errs, errors.New(resp.Error))
				continue
			}

			answered = true
			for _, row := range resp.Tabular {
				names = append(names, tabularToMap(resp, row)["namespace"])
			}
		}
	}

	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	if !answered {
		return nil, errors.New("no response from minimega")
	}

	return names, nil
}

// requireNamespace responds with 404 to requests for a namespace that doesn't
// exist. Otherwise, the "namespace <name> ..." commands that miniweb runs for
// the request (e.g. from a page still polling a cleared namespace) would
// silently recreate it.
func requireNamespace(f http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// a namespace from the -namespace flag is ours to recreate
		if *f_namespace == "" {
			name := r.URL.Query().Get("namespace")
			if name != "" {
				names, err := listNamespacesFunc()
				if err != nil {
					log.Error("checking namespace %v: %v", name, err)
					http.Error(w, fmt.Sprintf("cannot check namespace %v: %v", name, err), http.StatusBadGateway)
					return
				}

				if !slices.Contains(names, name) {
					w.Header().Set(unknownNamespaceHeader, "true")
					http.Error(w, fmt.Sprintf("unknown namespace: %v", name), http.StatusNotFound)
					return
				}
			}
		}

		f(w, r)
	}
}

// blank reports whether c has no command, or only a comment. After "namespace x",
// such a text would select x for all clients of minimega.
func (c *Command) blank() bool {
	text := strings.TrimSpace(c.Command)
	return text == "" || strings.HasPrefix(text, minicli.CommentLeader)
}

func (c *Command) String() string {
	cmd := c.Command

	// apply filters first so we don't need to worry about the columns not
	// including the filtered fields.
	for _, f := range c.Filters {
		cmd = fmt.Sprintf(".filter %v %v", f, cmd)
	}

	if len(c.Columns) > 0 {
		columns := make([]string, len(c.Columns))

		// quote all the columns in case there are spaces
		for i := range c.Columns {
			columns[i] = quote(c.Columns[i])
		}

		cmd = fmt.Sprintf(".columns %v %v", strings.Join(columns, ","), cmd)
	}

	// if there's a namespace, use it
	if c.Namespace != "" {
		cmd = fmt.Sprintf("namespace %v %v", quote(c.Namespace), cmd)
	}

	if !c.UserText {
		cmd = ".preprocess false " + cmd
	}

	// don't record command in history
	cmd = fmt.Sprintf(".record false %v", cmd)

	log.Debug("built command: `%v`", cmd)
	return cmd
}
