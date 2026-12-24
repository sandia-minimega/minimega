// Copyright (2012) Sandia Corporation.
// Under the terms of Contract DE-AC04-94AL85000 with Sandia Corporation,
// the U.S. Government retains certain rights in this software.

package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// logStateLock guards logLevel, logFile, logRing, and logMeshNode, and their
// loggers in minilog. Do not hold it during a dial or an open.
var logStateLock sync.Mutex

var (
	// current log level
	logLevel log.Level
	// file that we are currently logging to
	logFile *os.File

	logRing *log.Ring
)

var logCLIHandlers = []minicli.Handler{
	{ // log level
		HelpShort: "set or print the log level",
		HelpLong: `
Set the log level to one of [debug,info,warn,error,fatal]. Log levels inherit
lower levels, so setting the level to error will also log fatal, and setting
the mode to debug will log everything.`,
		Patterns: []string{
			"log level [debug,info,warn,error,fatal]",
		},
		Call: wrapSimpleCLI(cliLogLevel),
	},
	{ // log stderr
		HelpShort: "enable or disable logging to stderr",
		Patterns: []string{
			"log stderr [true,false]",
		},
		Call: wrapSimpleCLI(cliLogStderr),
	},
	{ // log file
		HelpShort: "enable logging to a file",
		HelpLong: `
Log to a file. To disable file logging, call "clear log file".`,
		Patterns: []string{
			"log file [file]",
		},
		Call: wrapSimpleCLI(cliLogFile),
	},
	{ // log mesh
		HelpShort: "enable logging to a mesh node",
		HelpLong: `
Log to a mesh node. To disable mesh logging, call "clear log mesh".`,
		Patterns: []string{
			"log mesh [node]",
		},
		Call: wrapSimpleCLI(cliLogMesh),
	},
	{ // log ring
		HelpShort: "enable, disable, or dump log ring",
		HelpLong: `
The log ring contains recent log messages, if it is enabled. By default
the ring is not enabled. When enabling it, the user can specify a size. The
larger the size, the more memory the logs will consume. The log ring can be
cleared by re-enabling it with the same (or different) size.

To disable the log ring, call "clear log ring".`,
		Patterns: []string{
			"log ring [size]",
		},
		Call: wrapSimpleCLI(cliLogRing),
	},
	{ // log filter
		HelpShort: "filter logging messages",
		HelpLong: `
Control what data gets logged based on matching text. For example, to filter
out all logging messages containing the word "foo":

	log filter foo`,
		Patterns: []string{
			"log filter [filter]",
		},
		Call: wrapSimpleCLI(cliLogFilter),
	},
	{ // log syslog
		HelpShort: "log to syslog",
		HelpLong: `
Log to a syslog daemon on the provided network and address. For example, to log
over UDP to a syslog server foo on port 514:

	log syslog udp foo:514`,
		Patterns: []string{
			"log syslog remote <tcp,udp> <address>",
			"log syslog <local,>",
		},
		Call: wrapSimpleCLI(cliLogSyslog),
	},
	{ // clear log
		HelpShort: "reset state for logging",
		HelpLong: `
Resets state for logging. The level and the logging to stderr go back to the
values of the -level and -v flags. See "help log ..." for more information.`,
		Patterns: []string{
			"clear log",
			"clear log <file,>",
			"clear log <mesh,>",
			"clear log <level,>",
			"clear log <stderr,>",
			"clear log <filter,>",
			"clear log <syslog,>",
			"clear log <ring,>",
		},
		Call: wrapSimpleCLI(cliLogClear),
	},
}

// setLogLevel sets the level of all loggers. The caller holds logStateLock.
func setLogLevel(level log.Level) {
	// Meshage events get included in debug logs... if we propagate those to the
	// meshage logger we end up in a memory-consuming loop.
	if level == log.DEBUG {
		for _, logger := range log.Loggers() {
			if logger == "meshage" {
				log.SetLevel(logger, log.INFO)
			} else {
				log.SetLevel(logger, level)
			}
		}
	} else {
		log.SetLevelAll(level)
	}

	logLevel = level
}

func cliLogLevel(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	logStateLock.Lock()
	defer logStateLock.Unlock()

	if len(c.BoolArgs) == 0 {
		// Print the level
		resp.Response = logLevel.String()
		return nil
	}

	// Bool args should only have a single key that is the log level
	for k := range c.BoolArgs {
		level, _ := log.ParseLevel(k)

		setLogLevel(level)
	}

	return nil
}

func cliLogStderr(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	logStateLock.Lock()
	defer logStateLock.Unlock()

	if c.BoolArgs["false"] {
		// Turn off logging to stderr
		log.DelLogger("stderr")
	} else if len(c.BoolArgs) == 0 {
		// Print true or false depending on whether stderr is enabled
		_, err := log.GetLevel("stderr")
		resp.Response = strconv.FormatBool(err == nil)
	} else if c.BoolArgs["true"] {
		startStderrLogger()
	}

	return nil
}

// startStderrLogger enables logging to stderr if it is not already enabled. The
// caller holds logStateLock.
func startStderrLogger() {
	if _, err := log.GetLevel("stderr"); err != nil {
		log.AddLogger("stderr", os.Stderr, logLevel, true)
	}
}

func cliLogFile(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	if len(c.StringArgs) == 0 {
		logStateLock.Lock()
		defer logStateLock.Unlock()

		// Print true or false depending on whether file is enabled
		if logFile != nil {
			resp.Response = logFile.Name()
		}

		return nil
	}

	err := os.MkdirAll(filepath.Dir(c.StringArgs["file"]), 0755)
	if err != nil {
		return err
	}

	flags := os.O_WRONLY | os.O_APPEND | os.O_CREATE
	f, err := os.OpenFile(c.StringArgs["file"], flags, 0660)
	if err != nil {
		return err
	}

	logStateLock.Lock()
	defer logStateLock.Unlock()

	// Enable logging to file if it's not already enabled
	if logFile != nil {
		if err := stopFileLogger(); err != nil {
			f.Close()
			return err
		}
	}

	logFile = f
	log.AddLogger("file", logFile, logLevel, false)
	return nil
}

func cliLogMesh(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	logStateLock.Lock()
	defer logStateLock.Unlock()

	if len(c.StringArgs) == 0 {
		if logMeshNode == "" {
			resp.Response = "mesh logging disabled"
		} else {
			resp.Response = fmt.Sprintf("sending all logs to node %s", logMeshNode)
		}

		return nil
	}

	node := c.StringArgs["node"]

	if node == hostname {
		return errors.New("cannot use self as destination node for mesh logging")
	}

	if _, ok := meshageNode.Mesh()[node]; !ok {
		return fmt.Errorf("node %s not in mesh", node)
	}

	// reset logging to mesh if it's already enabled
	log.DelLogger("meshage")
	logMeshNode = ""

	return setupMeshageLogging(node)
}

func cliLogRing(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	logStateLock.Lock()
	defer logStateLock.Unlock()

	if c.StringArgs["size"] == "" {
		// must want a log dump
		if logRing == nil {
			return errors.New("cannot dump log ring, not enabled")
		}

		resp.Response = strings.Join(logRing.Dump(), "")
		return nil
	}

	// make sure they passed a valid size
	size, err := strconv.Atoi(c.StringArgs["size"])
	if err != nil {
		return err
	}
	if size <= 0 {
		return fmt.Errorf("invalid log ring size: %v", size)
	}

	if logRing != nil {
		log.Info("re-enabling log ring")

		log.DelLogger("ring")
	}

	logRing = log.NewRing(size)
	log.AddLogRing("ring", logRing, logLevel)
	return nil
}

func cliLogSyslog(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	var network string
	var address string

	if c.BoolArgs["local"] {
		network = "local"
	} else {
		address = c.StringArgs["address"]
		if c.BoolArgs["tcp"] {
			network = "tcp"
		} else {
			network = "udp"
		}
	}

	logStateLock.Lock()
	level := logLevel
	logStateLock.Unlock()

	if err := log.AddSyslog(network, address, "minimega", level); err != nil {
		return err
	}

	logStateLock.Lock()
	defer logStateLock.Unlock()

	// "log level" can run during the dial
	log.SetLevel("syslog", logLevel)
	return nil
}

func cliLogFilter(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	logStateLock.Lock()
	defer logStateLock.Unlock()

	if len(c.StringArgs) == 0 {
		var filters []string
		loggers := log.Loggers()

		for _, l := range loggers {
			filt, _ := log.Filters(l)
			for _, f := range filt {
				var found bool
				for _, v := range filters {
					if v == f {
						found = true
					}
				}
				if !found {
					filters = append(filters, f)
				}
			}
		}

		if len(filters) != 0 {
			resp.Response = fmt.Sprintf("%v", filters)
		}

		return nil
	}

	filter := c.StringArgs["filter"]

	for _, l := range log.Loggers() {
		err := log.AddFilter(l, filter)
		if err != nil {
			return err
		}
	}

	return nil
}

func cliLogClear(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	logStateLock.Lock()
	defer logStateLock.Unlock()

	// Reset file if explicitly cleared or we're clearing everything
	if c.BoolArgs["file"] || len(c.BoolArgs) == 0 {
		if err := stopFileLogger(); err != nil {
			return err
		}
	}

	// Reset mesh if explicitly cleared or we're clearing everything
	if c.BoolArgs["mesh"] || len(c.BoolArgs) == 0 {
		log.DelLogger("meshage")
		logMeshNode = ""
	}

	// Reset syslog if explicitly cleared or we're clearing everything
	if c.BoolArgs["syslog"] || len(c.BoolArgs) == 0 {
		log.DelSyslog()
	}

	// Reset level if explicitly cleared or we're clearing everything
	if c.BoolArgs["level"] || len(c.BoolArgs) == 0 {
		// Reset to level from command line flags
		setLogLevel(log.LevelFlag)
	}

	// Reset stderr if explicitly cleared or we're clearing everything
	if c.BoolArgs["stderr"] || len(c.BoolArgs) == 0 {
		// Reset to the command line flag -v
		if log.VerboseFlag {
			startStderrLogger()
		} else {
			log.DelLogger("stderr")
		}
	}

	// Reset log ring if explicitly cleared or we're clearing everything
	if c.BoolArgs["ring"] || len(c.BoolArgs) == 0 {
		log.DelLogger("ring")
		logRing = nil
	}

	if c.BoolArgs["filter"] || len(c.BoolArgs) == 0 {
		loggers := log.Loggers()

		for _, l := range loggers {
			filt, _ := log.Filters(l)
			for _, f := range filt {
				log.DelFilter(l, f)
			}
		}
	}

	return nil
}

// stopFileLogger gets rid of the previous file logger. The caller holds
// logStateLock.
func stopFileLogger() error {
	log.DelLogger("file")

	// no op
	if logFile == nil {
		return nil
	}

	// the file is gone also after an error, and a second close always fails
	err := logFile.Close()
	logFile = nil
	if err != nil {
		log.Error("error closing log file: %v", err)
	}

	return err
}
