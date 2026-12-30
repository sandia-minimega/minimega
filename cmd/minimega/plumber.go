// Copyright 2017-2021 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"

	"github.com/sandia-minimega/minimega/v2/internal/miniplumber"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	"github.com/sandia-minimega/minimega/v2/pkg/miniclient"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

const (
	TOKEN_MAX = 1024 * 1024
)

var (
	plumber *miniplumber.Plumber
)

var plumbCLIHandlers = []minicli.Handler{
	{ // plumb
		HelpShort: "plumb I/O between minimega, VMs, and external programs",
		HelpLong: `
Create pipelines composed of named pipes, external programs, and file
terminals. Pipelines pass data on standard I/O, with messages split on
newlines. Pipelines are constructed similar to that of UNIX pipelines. For
example, to pipeline named pipe "foo" through "sed" and into another pipe
"bar":

	plumb foo "sed -u s/foo/moo/" bar

When specifying pipelines, strings that are not found in $PATH are considered
named pipes, unless prefixed with "file://" in which case they are treated as
file terminals.

A file terminal (e.g. file:///foo/bar) may appear as the last element in a
pipeline to write all received data to that file. If the file already exists,
data is appended; otherwise the file is created.

	plumb foo file:///foo/bar

Pipelines can be composed into larger, nonlinear pipelines. For example, to
create a simple tree rooted at A with leaves B and C, simply specify multiple
pipelines:

	plumb a b
	plumb a c`,
		Patterns: []string{
			"plumb <src> <dst>...",
		},
		Call: wrapSimpleCLI(cliPlumbLocal),
	},
	{ // plumb
		Patterns: []string{
			"plumb",
		},
		Call: wrapBroadcastCLI(cliPlumbBroadcast),
	},
	{
		HelpShort: "reset plumber state",
		HelpLong:  ``,
		Patterns: []string{
			"clear plumb [pipeline]...",
		},
		Call: wrapBroadcastCLI(cliPlumbClear),
	},
	{ // pipe
		HelpShort: "write to and modify named pipes",
		HelpLong: `
Interact with named pipes. To write to a pipe, simply invoke the pipe API with
the pipe name and value:

	pipe foo "Hello pipes!"

Pipes have several message delivery modes. Based on the mode, messages written
to a pipe will be delivered to one or more readers. Mode "all" copies messages
to all readers, "round-robin" chooses a single reader, in-order, and "random"
selects a random reader.

Pipes can also have "vias", programs through which all written data is passed
before being sent to readers. Unlike pipelines, vias are run for every reader.
This allows for mutating data on a per-reader basis with a single write. For
example, to send a unique floating-point value on a normal distribution with a
written mean to all readers:

	pipe foo via normal -stddev 5.0
	pipe foo 1.5

Pipes in other namespaces can be referenced with the syntax <namespace>//<pipe>.`,
		Patterns: []string{
			"pipe",
			"pipe <pipe> <mode,> <all,round-robin,random>",
			"pipe <pipe> <log,> <true,false>",
		},
		Call: wrapBroadcastCLI(cliPipeBroadcast),
	},
	{ // pipe
		Patterns: []string{
			"pipe <pipe> <data>",
			"pipe <pipe> <via,> <command>...",
		},
		Call: wrapSimpleCLI(cliPipeLocal),
	},
	{
		HelpShort: "reset pipe state",
		HelpLong:  ``,
		Patterns: []string{
			"clear pipe [pipe]",
			"clear pipe <pipe> <mode,>",
			"clear pipe <pipe> <log,>",
			"clear pipe <pipe> <via,>",
		},
		Call: wrapBroadcastCLI(cliPipeClear),
	},
}

func plumberStart(node meshNode) {
	plumber = miniplumber.New(node)
}

func cliPlumbLocal(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	args := fqnsPipeline(ns, append([]string{c.StringArgs["src"]}, c.ListArgs["dst"]...))

	log.Debug("got plumber production: %v", args)

	return plumber.Plumb(args...)
}

// fqnsPipeline adds the namespace to each pipe of a pipeline, in place.
func fqnsPipeline(ns *Namespace, args []string) []string {
	for i, e := range args {
		// file:// terminals are passed through as-is
		if strings.HasPrefix(e, "file://") {
			continue
		}
		// This production is a little odd but we have to make choices
		// somewhere - if a field isn't already in the namespace//pipe
		// format AND doesn't exist in the path, then it must be a pipe
		// in this namespace.
		if fqnsPipe(ns, e) != e {
			f, err := miniplumber.Fields(e)
			if err != nil || len(f) == 0 {
				continue // Plumb rejects it
			}
			_, err = exec.LookPath(f[0])
			if err != nil {
				args[i] = fqnsPipe(ns, e)
			}
		}
	}

	return args
}

func cliPlumbBroadcast(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	resp.Header = []string{"pipeline"}
	resp.Tabular = [][]string{}

	// a pipeline is in the namespace if one of its pipes is
	prefix := fmt.Sprintf("%v//", ns)

	for _, v := range plumber.Pipelines() {
		if !strings.HasPrefix(v, prefix) && !strings.Contains(v, " "+prefix) {
			continue
		}
		resp.Tabular = append(resp.Tabular, []string{v})
	}

	return nil
}

// TODO: only clear pipelines in this namespace
func cliPlumbClear(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	if pipeline, ok := c.ListArgs["pipeline"]; ok {
		// first try the text that plumb lists, which has no quotes
		err := plumber.PipelineDelete(pipeline...)
		if err != nil && plumber.PipelineDelete(fqnsPipeline(ns, pipeline)...) == nil {
			return nil
		}
		return err
	} else {
		return plumber.PipelineDeleteAll()
	}
}

func cliPipeBroadcast(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	pipe := c.StringArgs["pipe"]

	// rewrite the pipe with the namespace prefix, if any
	pipe = fqnsPipe(ns, pipe)

	if c.BoolArgs["mode"] {
		var mode int
		if c.BoolArgs["all"] {
			mode = miniplumber.MODE_ALL
		} else if c.BoolArgs["round-robin"] {
			mode = miniplumber.MODE_RR
		} else if c.BoolArgs["random"] {
			mode = miniplumber.MODE_RND
		}
		plumber.Mode(pipe, mode)

		return nil
	} else if c.BoolArgs["log"] {
		if c.BoolArgs["true"] {
			plumber.Log(pipe, true)
		} else {
			plumber.Log(pipe, false)
		}
	} else {
		// get info on all named pipes
		resp.Header = []string{"name", "mode", "readers", "writers", "count", "via", "previous"}
		resp.Tabular = [][]string{}

		for _, v := range plumber.Pipes() {
			name := v.Name()
			if !strings.HasPrefix(name, fmt.Sprintf("%v//", ns)) {
				continue
			}
			resp.Tabular = append(resp.Tabular, []string{name, v.Mode(), fmt.Sprintf("%v", v.NumReaders()), fmt.Sprintf("%v", v.NumWriters()), fmt.Sprintf("%v", v.NumMessages()), v.GetVia(), strings.TrimSpace(v.Last())})
		}
	}

	return nil
}

func cliPipeLocal(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	pipe := fqnsPipe(ns, c.StringArgs["pipe"])

	if c.BoolArgs["via"] {
		plumber.Via(pipe, c.ListArgs["command"])
	} else {
		data := c.StringArgs["data"]
		plumber.Write(pipe, data)
	}
	return nil
}

// TODO: clearing all pipes should be restricted to this namespace
func cliPipeClear(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	pipe, ok := c.StringArgs["pipe"]
	pipe = fqnsPipe(ns, pipe)

	if c.BoolArgs["mode"] {
		plumber.Mode(pipe, miniplumber.MODE_ALL)
	} else if c.BoolArgs["log"] {
		plumber.Log(pipe, false)
	} else if c.BoolArgs["via"] {
		plumber.Via(pipe, []string{})
	} else {
		if ok {
			return plumber.PipeDelete(pipe)
		} else {
			return plumber.PipeDeleteAll()
		}
	}

	return nil
}

func pipeMMHandler() {
	pipe := *f_pipe

	if fields := strings.Split(pipe, "//"); len(fields) == 1 {
		pipe = DefaultNamespace + "//" + pipe
	}

	log.Debug("got pipe: %v", pipe)

	// connect to the running minimega as a plumber
	mm, err := miniclient.Dial(*f_base)
	if err != nil {
		log.Fatalln(err)
	}

	if err := pipeMM(mm, pipe, os.Stdin, os.Stdout); err != nil {
		log.Fatalln(err)
	}
}

// pipeMM attaches in and out to a named pipe over mm: lines read from in are
// written to the pipe, and lines written to the pipe are written to out. It
// returns nil once in is closed and minimega has given everything read from it
// to the plumber, or the first error. minimega logs a line that it cannot
// deliver.
func pipeMM(mm *miniclient.Conn, pipe string, in io.Reader, out io.Writer) error {
	r, w := mm.Pipe(pipe)
	if r == nil {
		return mm.Error()
	}

	// pipe to out, until minimega closes the connection
	outErr := make(chan error, 1)
	go func() {
		scanner := bufio.NewScanner(r)
		buf := make([]byte, 0, TOKEN_MAX)
		scanner.Buffer(buf, TOKEN_MAX)
		for scanner.Scan() {
			_, err := out.Write(append(scanner.Bytes(), '\n'))
			if err != nil {
				outErr <- err
				return
			}
		}
		outErr <- scanner.Err()
	}()

	// in to pipe, until in is closed
	inErr := make(chan error, 1)
	go func() {
		// tell minimega that there is nothing more to write
		defer w.Close()

		scanner := bufio.NewScanner(in)
		buf := make([]byte, 0, TOKEN_MAX)
		scanner.Buffer(buf, TOKEN_MAX)
		for scanner.Scan() {
			log.Debug("writing: %v", scanner.Text())
			_, err := w.Write(append(scanner.Bytes(), '\n'))
			if err != nil {
				inErr <- err
				return
			}
		}
		inErr <- scanner.Err()
	}()

	return pipeMMResult(outErr, inErr)
}

// pipeMMResult returns the result of a pipeMM session from the results of its
// output and input goroutines.
func pipeMMResult(outErr, inErr <-chan error) error {
	select {
	case err := <-outErr:
		if err == nil {
			// The session ended cleanly, which happens only after the input
			// was closed, perhaps because reading it failed.
			return <-inErr
		}
		// minimega closed the connection, or writing to out failed. Don't
		// wait for in, which may never be closed.
		return err
	case err := <-inErr:
		if err != nil {
			return err
		}
	}

	// We can't just return at this point: minimega may not have read
	// everything we sent yet, let alone written it to the pipe. It closes the
	// connection once it has, which ends the reader.
	return <-outErr
}

func fqnsPipe(ns *Namespace, p string) string {
	fields := strings.Split(p, "//")

	if len(fields) == 1 {
		return fmt.Sprintf("%v//%v", ns, p)
	}
	return p
}
