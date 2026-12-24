// Copyright (2012) Sandia Corporation.
// Under the terms of Contract DE-AC04-94AL85000 with Sandia Corporation,
// the U.S. Government retains certain rights in this software.

package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/version"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// cpuProfileOut is the output file for the active CPU profile. This is created
// by `debug cpu start ...` and closed by `debug cpu stop` and teardown.
var cpuProfileOut io.WriteCloser

// cpuProfileLock guards cpuProfileOut.
var cpuProfileLock sync.Mutex

// profileFile keeps the first write error for Close, because runtime/pprof
// drops the write errors of the heap and CPU profiles.
type profileFile struct {
	*os.File
	err error
}

func (p *profileFile) Write(b []byte) (int, error) {
	n, err := p.File.Write(b)
	if p.err == nil {
		p.err = err
	}

	return n, err
}

func (p *profileFile) Close() error {
	err := p.File.Close()
	if p.err != nil {
		return p.err
	}

	return err
}

// cpuProfileExitWait is how long stopCPUProfileAtExit waits for the lock.
var cpuProfileExitWait = 2 * time.Second

// stopCPUProfileAtExit ends the CPU profile that runs. It waits for a stop that
// is in progress, but not without a limit: a blocked debug command must not
// stop the teardown.
func stopCPUProfileAtExit() {
	for deadline := time.Now().Add(cpuProfileExitWait); !cpuProfileLock.TryLock(); {
		if time.Now().After(deadline) {
			log.Warn("a debug command is blocked, the CPU profile can be incomplete")
			return
		}

		time.Sleep(10 * time.Millisecond)
	}
	defer cpuProfileLock.Unlock()

	if cpuProfileOut != nil {
		pprof.StopCPUProfile()
		cpuProfileOut.Close()
		cpuProfileOut = nil
	}
}

// writeProfile writes the named profile to f and closes f.
func writeProfile(f *profileFile, name string, debug int) error {
	err := pprof.Lookup(name).WriteTo(f, debug)
	if err2 := f.Close(); err == nil {
		err = err2
	}

	return err
}

var miscCLIHandlers = []minicli.Handler{
	{ // quit
		HelpShort: "quit minimega",
		HelpLong: `
Quit minimega. An optional integer argument X allows deferring the quit call
for X seconds. This is useful for telling a mesh of minimega nodes to quit. X
must be from 0 to 9223372036.

quit will not return a response to the cli, control socket, or meshage, it will
simply exit. meshage connected nodes catch this and will remove the quit node
from the mesh. External tools interfacing minimega must check for EOF on stdout
or the control socket as an indication that minimega has quit.`,
		Patterns: []string{
			"quit [delay]",
		},
		Call: wrapSimpleCLI(cliQuit),
	},
	{ // help
		HelpShort: "show command help",
		HelpLong: `
Show help on a command. If called with no arguments, show a summary of all
commands.`,
		Patterns: []string{
			"help [command]...",
		},
		Call: wrapSimpleCLI(cliHelp),
	},
	{ // read
		HelpShort: "read and execute a command file",
		HelpLong: `
Read a command file and execute it. This has the same behavior as if you typed
the file in manually. read stops if it reads an invalid command. read does not
stop if a command returns an error. Nested reads are not permitted.

To prevent issues with another script changing the namespace and commands being
run in a different namespace than originally intended, read records the active
namespace when it starts and prepends that namespace to all commands that it
reads from the file. If it reads a command that would change the active
namespace, read updates its state so that the new namespace is prepended
instead. "clear namespace" without a name changes it to minimega. "clear
namespace <name>" and "clear all" do not change it, but "clear all" changes the
active namespace to minimega. After "ns run clear namespace", read
keeps its namespace, but the active namespace of each host in the namespace
changes to minimega.

If the optional argument check is specified then read doesn't execute any of
the commands in the file. Instead, it checks that all the commands are
syntactically valid. This can identify mistyped commands in scripts before you
read them. It cannot check for semantic errors (e.g. killing a non-existent
VM). The check stops at the first invalid command.`,
		Patterns: []string{
			"read <file> [check,]",
		},
		Call: cliRead,
	},
	{ // status update frequency
		HelpShort: "view or set the status update frequency",
		HelpLong: `
View or set how often status updates should be published by long running
commands.

Long running commands, like launching a VM that requires the VM's disk image to
be transferred, can periodically publish status updates back to the original
caller to show progress.

By default, the status update frequency is 3s. Status updates can be disabled by
setting this value to 0. Otherwise, when setting update frequency, valid Go time
units must be used ("5s", "1m", etc.). The frequency cannot be negative.`,
		Patterns: []string{
			"status updates [frequency]",
		},
		Call: wrapSimpleCLI(cliStatusUpdates),
	},
	{ // debug
		HelpShort: "display internal debug information",
		HelpLong: `
debug can help find and resolve issues with minimega. Without arguments, debug
prints the go version, the number of goroutines, and the number of cgo calls.

With arguments, debug writes files that can be read using "go tool pprof":

- memory: sampling of all heap allocations
- cpu: starts CPU profiling (must be stopped before read)
- goroutine: stack traces of all current goroutines`,
		Patterns: []string{
			"debug",
			"debug <memory,> <file>",
			"debug <cpu,> <start,> <file>",
			"debug <cpu,> <stop,>",
			"debug <goroutine,> <file>",
		},
		Call: wrapSimpleCLI(cliDebug),
	},
	{ // version
		HelpShort: "display the minimega version",
		Patterns: []string{
			"version",
		},
		Call: wrapBroadcastCLI(cliVersion),
	},
	{ // echo
		HelpShort: "display input text after comment removal",
		Patterns: []string{
			"echo [args]...",
		},
		Call: wrapSimpleCLI(cliEcho),
	},
	{ // clear all
		HelpShort: "reset all resettable ",
		HelpLong: `
Runs all the "clear ..." handlers on the local instance -- as close to nuke as
you can get without restarting minimega. Restarting minimega is preferable.

"clear all" includes "clear namespace all", which also runs on each other node
in the mesh. So it kills the VMs and deletes the namespaces of all users of the
mesh. The other handlers run only on the local instance. To run them on the
other nodes too, use "mesh send all clear all".`,
		Patterns: []string{
			"clear all",
		},
		Call: wrapSimpleCLI(cliClearAll),
	},
	{ // args
		HelpShort: "display arguments used",
		HelpLong: `
Displays the CLI arguments minimega is using to run.
If an argument was not set by CLI, the default value is displayed.`,
		Patterns: []string{
			"args",
		},
		Call: wrapSimpleCLI(cliPrintArgs),
	},
}

// maxQuitDelay is the longest delay of quit in seconds that a Duration can hold.
const maxQuitDelay = int64(math.MaxInt64 / time.Second)

// parseQuitDelay returns the delay of quit in seconds.
func parseQuitDelay(v string) (int, error) {
	delay, err := strconv.Atoi(v)
	if err != nil {
		return 0, err
	}

	if delay < 0 || int64(delay) > maxQuitDelay {
		return 0, fmt.Errorf("delay must be from 0 to %v seconds", maxQuitDelay)
	}

	return delay, nil
}

func cliQuit(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	if v, ok := c.StringArgs["delay"]; ok {
		delay, err := parseQuitDelay(v)
		if err != nil {
			return err
		}

		go func() {
			time.Sleep(time.Duration(delay) * time.Second)
			Shutdown("quitting")
		}()

		resp.Response = fmt.Sprintf("quitting after %v seconds", delay)
		return nil
	}

	Shutdown("quitting")
	return unreachable()
}

func cliHelp(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	input := ""
	if args, ok := c.ListArgs["command"]; ok {
		input = strings.Join(args, " ")
	}

	resp.Response = minicli.Help(input)
	return nil
}

func cliRead(c *minicli.Command, respChan chan<- minicli.Responses) {
	// HAX: prevent running as a subcommand
	if c.Source == SourceMeshage {
		err := fmt.Errorf("cannot run `%s` via meshage", c.Original)
		respChan <- errResp(err)
		return
	}

	name := resolveNamespace(c).Name

	resp := &minicli.Response{Host: hostname}

	fname := c.StringArgs["file"]
	check := c.BoolArgs["check"]

	file, err := os.Open(fname)
	if err != nil {
		resp.Error = err.Error()
		respChan <- minicli.Responses{resp}
		return
	}

	defer file.Close()

	scanner := bufio.NewScanner(file)

	// line number
	var line int

	for scanner.Scan() {
		line += 1
		var cmd *minicli.Command

		command := scanner.Text()
		log.Debug("read command: %v", command)

		cmd, err = minicli.Compile(command)
		if err != nil {
			break
		}

		// Must have been a blank line. Don't try to run.
		if cmd == nil {
			continue
		}

		// HAX: Make sure we don't have a recursive read command
		if hasCommand(cmd, "read") {
			err = errors.New("cannot run nested `read` commands")
			break
		}

		// If we're checking the syntax, don't actually execute the command
		if check {
			continue
		}

		if commandSocketClosed.Load() {
			err = errShuttingDown
			break
		}

		// HAX: check to see if the command that we're about to run changes the
		// namespace. If it does, we need to adjust the namespace that we
		// prepend to all commands.
		var namespace string

		if !cmd.Nop {
			namespace = scriptNamespace(cmd)

			if namespace == "" {
				// no change in namespace so recompile the command to execute in
				// the original namespace
				cmd, err = minicli.Compilef("namespace %q %v", name, command)
				if err != nil {
					break
				}
			}
		}

		forward(runCommands(cmd), respChan)

		if namespace != "" {
			log.Info("read switching to namespace `%v`", namespace)

			// update the namespace that we prepend to match the newly
			// activated namespace
			name = namespace
			if checkNamespaceName(name) == nil {
				GetOrCreateNamespace(name)
			}
		}
	}

	if err != nil {
		resp.Error = fmt.Sprintf("%v:%v %v", filepath.Base(fname), line, err)
		respChan <- minicli.Responses{resp}
	}

	if err := scanner.Err(); err != nil {
		resp.Error = err.Error()
		respChan <- minicli.Responses{resp}
	}
}

// scriptNamespace returns the namespace that cmd changes a script to, or "" if
// cmd does not change it.
func scriptNamespace(cmd *minicli.Command) string {
	last := cmd
	for last.Subcommand != nil {
		last = last.Subcommand
	}

	name := last.StringArgs["name"]

	if hasCommand(last, "namespace") {
		return name
	}

	// "mesh send" clears the active namespace of other hosts. "ns run" can also
	// clear it on this node, but the script keeps its namespace.
	if hasCommand(last, "clear namespace") && name == "" && !hasCommand(cmd, "mesh send") && !hasCommand(cmd, "ns run") {
		return DefaultNamespace
	}

	return ""
}

func cliStatusUpdates(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	if len(c.StringArgs) == 0 {
		meshageStatusLock.RLock()
		period := meshageStatusPeriod
		meshageStatusLock.RUnlock()

		if period == math.MaxInt64 {
			resp.Response = "status updates disabled"
		} else {
			resp.Response = fmt.Sprintf("status update frequency: %v", period)
		}

		return nil
	}

	freq := c.StringArgs["frequency"]

	duration, err := time.ParseDuration(freq)
	if err != nil || duration < 0 {
		return fmt.Errorf("invalid frequency duration provided")
	}

	meshageStatusLock.Lock()
	if duration == 0 {
		// If a user is disabling status updates by setting frequency to 0, set the
		// status period to the maximum duration value (290 years) so checks like
		// `time.Since(last) >= meshageStatusPeriod` are always false.
		meshageStatusPeriod = math.MaxInt64
	} else {
		meshageStatusPeriod = duration
	}
	meshageStatusLock.Unlock()

	return nil
}

func cliDebug(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	dst := c.StringArgs["file"]

	if c.BoolArgs["cpu"] {
		cpuProfileLock.Lock()
		defer cpuProfileLock.Unlock()
	}

	if c.BoolArgs["cpu"] && c.BoolArgs["start"] && cpuProfileOut != nil {
		return errors.New("CPU profile still running")
	}

	f := &profileFile{}
	if dst != "" {
		// make sure path is relative to files if not absolute
		if !filepath.IsAbs(dst) {
			dst = path.Join(*f_iomBase, dst)
		}

		log.Info("writing debug info to %v", dst)

		var err error
		if f.File, err = os.Create(dst); err != nil {
			return err
		}
	}

	if c.BoolArgs["memory"] {
		return writeProfile(f, "heap", 0)
	} else if c.BoolArgs["goroutine"] {
		return writeProfile(f, "goroutine", 2)
	} else if c.BoolArgs["cpu"] && c.BoolArgs["start"] {
		if f.File == nil {
			return os.ErrInvalid
		}

		if err := pprof.StartCPUProfile(f); err != nil {
			f.Close()
			return err
		}

		cpuProfileOut = f
		return nil
	} else if c.BoolArgs["cpu"] && c.BoolArgs["stop"] {
		if cpuProfileOut == nil {
			return errors.New("CPU profile not running")
		}

		pprof.StopCPUProfile()
		err := cpuProfileOut.Close()
		cpuProfileOut = nil

		return err
	}

	// Otherwise, return information about the runtime environment
	resp.Header = []string{"goversion", "goroutines", "cgocalls"}
	resp.Tabular = [][]string{
		[]string{
			runtime.Version(),
			strconv.Itoa(runtime.NumGoroutine()),
			strconv.FormatInt(runtime.NumCgoCall(), 10),
		},
	}

	return nil
}

func cliVersion(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	resp.Response = fmt.Sprintf("minimega %v %v %v", version.Version, version.Revision, version.Date)
	return nil
}

func cliEcho(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	resp.Response = strings.Join(c.ListArgs["args"], " ")
	return nil
}

func cliClearAll(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	all := []string{
		// clear non-namespaced things (except history)
		"clear deploy flags",
		"dnsmasq kill all",
		// clear all namespaced things
		"clear namespace all",
		// clear vlan blacklist
		"clear vlans all",
		// clear plumbing and pipes
		"clear plumb",
		"clear pipe",
		// clear the history last
		"clear history",
	}

	var cmds []*minicli.Command

	for _, v := range all {
		cmd := minicli.MustCompile(v)
		// With no source, "clear namespace all" also goes to the mesh. The help
		// describes this, and the VLANs that this node frees depend on it.
		cmd.SetSource(c.Source)
		cmds = append(cmds, cmd)
	}

	return consume(runCommands(cmds...))
}

func cliPrintArgs(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	var header, values []string
	flag.VisitAll(func(f *flag.Flag) {
		header = append(header, f.Name)
		values = append(values, f.Value.String())
	})
	resp.Header = header
	resp.Tabular = [][]string{values}
	return nil
}
