// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// CLI for the structured logging parts of minilog: JSON and OTLP files,
// repeat suppression and per-component levels. See doc/content/articles/logging.md.

var logSlogCLIHandlers = []minicli.Handler{
	{ // log json
		HelpShort: "log JSON lines to a file",
		HelpLong: `
Log one JSON object per line to a file. Keys: time, level, msg, src, and
when set component, node, vm, ns. To stop, call "clear log json". Calling it
again with the same file reopens the file, which is how you rotate by rename.

With no argument, print the current file.`,
		Patterns: []string{
			"log json [file]",
		},
		Call: wrapSimpleCLI(cliLogJSON),
	},
	{ // log otlp
		HelpShort: "log OpenTelemetry (OTLP/JSON) lines to a file",
		HelpLong: `
Log one OTLP/JSON ExportLogsServiceRequest per line to a file. The
OpenTelemetry Collector otlpjsonfile receiver reads the file as is. To stop,
call "clear log otlp".

With no argument, print the current file.`,
		Patterns: []string{
			"log otlp [file]",
		},
		Call: wrapSimpleCLI(cliLogOTLP),
	},
	{ // log dedup
		HelpShort: "set or print the repeat window",
		HelpLong: `
Equal INFO, WARN and ERROR lines inside the window print once. At the end of
the window one line "(repeated N more times in 5s)" shows how many were
hidden. The window is a duration such as 5s. Use 0 or off to turn this off.
Call "clear log dedup" to go back to the -logdedup flag.`,
		Patterns: []string{
			"log dedup [window]",
		},
		Call: wrapSimpleCLI(cliLogDedup),
	},
	{ // log level <level> <component>
		HelpShort: "set the log level of one component",
		HelpLong: `
Set the log level of one component, for example:

	log level debug ron
	log level warn bridge

A component is the Go package of the code that logs (ron, bridge, ...) or, for
the minimega command, the source file (kvm, vms, ...). The level replaces the
level of every log destination for that component. Use "log component" to
list them and "clear log component" to remove them.`,
		Patterns: []string{
			"log level <debug,info,warn,error,fatal> <component>",
		},
		Call: wrapSimpleCLI(cliLogLevelComponent),
	},
	{ // log component
		HelpShort: "list component log levels",
		HelpLong: `
List the component levels that are set and the components that have logged so
far.`,
		Patterns: []string{
			"log component",
		},
		Call: wrapSimpleCLI(cliLogComponent),
	},
	{ // clear log json|otlp|dedup|component
		HelpShort: "reset state for structured logging",
		HelpLong: `
Stop the JSON or OTLP file, reset the repeat window, or remove component
levels. See "help log json", "help log otlp", "help log dedup" and
"help log component".`,
		Patterns: []string{
			"clear log <json,>",
			"clear log <otlp,>",
			"clear log <dedup,>",
			"clear log component [name]",
		},
		Call: wrapSimpleCLI(cliLogClearSlog),
	},
}

func cliLogJSON(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	return cliLogFileSink(c, resp, "json", log.JSONPath, log.AddJSON)
}

func cliLogOTLP(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	return cliLogFileSink(c, resp, "otlp", log.OTLPPath, log.AddOTLP)
}

func cliLogFileSink(c *minicli.Command, resp *minicli.Response, name string, path func() string, add func(string) error) error {
	file := c.StringArgs["file"]
	if file == "" {
		resp.Response = path()
		return nil
	}

	if err := add(file); err != nil {
		return err
	}

	// follow the current level, like "log file"
	return log.SetLevel(name, logLevel)
}

func cliLogDedup(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	arg := c.StringArgs["window"]
	if arg == "" {
		if w := log.Dedup(); w > 0 {
			resp.Response = w.String()
		} else {
			resp.Response = "off"
		}
		return nil
	}

	if arg == "off" {
		arg = "0"
	}
	w, err := time.ParseDuration(arg)
	if err != nil {
		return err
	}
	if w < 0 {
		return errors.New("window must not be negative")
	}

	log.SetDedup(w)
	return nil
}

func cliLogLevelComponent(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	for k := range c.BoolArgs {
		level, err := log.ParseLevel(k)
		if err != nil {
			return err
		}

		log.SetComponentLevel(c.StringArgs["component"], level)
	}

	return nil
}

func cliLogComponent(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	var b strings.Builder

	set := log.ComponentLevels()
	names := make([]string, 0, len(set))
	for k := range set {
		names = append(names, k)
	}
	sort.Strings(names)

	b.WriteString("levels:")
	for _, k := range names {
		fmt.Fprintf(&b, " %s=%s", k, set[k])
	}
	fmt.Fprintf(&b, "\nseen: %s", strings.Join(log.SeenComponents(), " "))

	resp.Response = b.String()
	return nil
}

func cliLogClearSlog(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	if _, ok := c.StringArgs["name"]; ok || len(c.BoolArgs) == 0 {
		log.ClearComponentLevel(c.StringArgs["name"])
		return nil
	}

	return clearStructuredLogging(c.BoolArgs)
}

// clearStructuredLogging resets what "clear log" (no args, all) or
// "clear log <arg>" resets for the structured parts: the json and otlp
// files, the repeat window and, with level, the component levels.
func clearStructuredLogging(args map[string]bool) error {
	all := len(args) == 0

	var errs []error
	if all || args["json"] {
		errs = append(errs, log.DelJSON())
	}
	if all || args["otlp"] {
		errs = append(errs, log.DelOTLP())
	}
	if all || args["dedup"] {
		log.SetDedup(log.DedupFlag)
	}
	if all || args["level"] {
		log.ClearComponentLevel("")
	}

	return errors.Join(errs...)
}
