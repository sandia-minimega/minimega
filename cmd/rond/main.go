// Copyright 2017-2021 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/sandia-minimega/minimega/v2/internal/ron"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
	"github.com/sandia-minimega/minimega/v2/pkg/minipager"

	"github.com/peterh/liner"
)

var (
	f_port    = flag.Int("port", 9005, "port to listen on")
	f_path    = flag.String("path", "/tmp/rond", "path for files")
	f_nostdin = flag.Bool("nostdin", false, "disable reading from stdin")

	f_e = flag.Bool("e", false, "execute command on running rond")
)

var (
	rond     *ron.Server
	hostname string
)

// getHostname is os.Hostname; a test makes it fail.
var getHostname = os.Hostname

func main() {
	flag.Parse()

	log.Init()

	// register CLI handlers
	for i := range cliHandlers {
		err := minicli.Register(&cliHandlers[i])
		if err != nil {
			log.Fatal("invalid handler, `%v` -- %v", cliHandlers[i].HelpShort, err)
		}
	}

	if *f_e {
		rond, err := Dial(filepath.Join(*f_path, "rond"))
		if err != nil {
			log.Fatal("unable to dial: %v", err)
		}
		rond.Pager = minipager.DefaultPager

		cmd := joinArgs(flag.Args())
		log.Info("got command: `%v`", cmd)

		err = rond.RunAndPrint(cmd, false)
		if errors.Is(err, errDisconnect) && !endsRond(cmd) {
			log.Fatalln(err)
		} else if errors.Is(err, errCommand) {
			os.Exit(1)
		}
		return
	}

	var err error
	hostname, err = getHostname()
	if err != nil {
		log.Fatal("unable to get hostname: %v", err)
	}

	rond, err = ron.NewServer(*f_path, "", nil)
	if err != nil {
		log.Fatal("unable to create server: %v", err)
	}

	if err := rond.Listen(*f_port); err != nil {
		log.Fatal("unable to listen: %v", err)
	}
	rond.UseVMs = false

	if *f_nostdin {
		commandSocket()
	} else {
		localREPL()
	}
}

// endsRond reports whether line is a command that stops rond without a response.
func endsRond(line string) bool {
	cmd, err := minicli.Compile(line)
	if err != nil {
		return false
	}

	for ; cmd != nil; cmd = cmd.Subcommand {
		if cmd.Pattern() == "quit" {
			return true
		}
	}

	return false
}

// argEscaper writes only the escapes that minicli reads.
var argEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\r", `\r`, "\n", `\n`, "\t", `\t`)

// joinArgs returns the command for the arguments of -e. A single argument is
// the whole command. Otherwise it quotes each one that has a space.
func joinArgs(args []string) string {
	if len(args) == 1 {
		return args[0]
	}

	quoted := make([]string, len(args))
	for i, arg := range args {
		if strings.ContainsFunc(arg, unicode.IsSpace) {
			arg = `"` + argEscaper.Replace(arg) + `"`
		}
		quoted[i] = arg
	}

	return strings.Join(quoted, " ")
}

// prompter is the part of liner.State that repl uses.
type prompter interface {
	Prompt(string) (string, error)
	AppendHistory(string)
}

// promptRetryDelay is the pause after a failed read of the command line.
var promptRetryDelay = time.Second

func localREPL() {
	input := liner.NewLiner()
	defer input.Close()

	input.SetCtrlCAborts(true)
	input.SetTabCompletionStyle(liner.TabPrints)

	repl(input)
}

// repl runs the commands from input until EOF.
func repl(input prompter) {
	failed := false

	for {
		line, err := input.Prompt("rond$ ")
		if err == liner.ErrPromptAborted {
			continue
		} else if err == io.EOF {
			break
		} else if err != nil {
			// under nohup every read of stdin fails, so log it once
			if !failed {
				log.Error("unable to read the command line: %v", err)
				failed = true
			}

			time.Sleep(promptRetryDelay)
			continue
		}

		log.Debug("got line from stdin: `%s`", line)
		input.AppendHistory(line)

		resps, err := minicli.ProcessString(line, false)
		if err != nil {
			log.Errorln(err)
			continue
		}

		for resp := range resps {
			minipager.DefaultPager.Page(resp.String())

			errs := resp.Error()
			if errs != "" {
				fmt.Fprintln(os.Stderr, errs)
			}
		}
	}
}

func commandSocket() {
	l, err := commandSocketListen(filepath.Join(*f_path, "rond"))
	if err != nil {
		log.Fatal("commandSocket: %v", err)
	}

	commandSocketAccept(l)
}

// commandSocketListen listens on the socket path. rond does not remove its
// socket on exit, so this removes a stale one that refuses connections.
func commandSocketListen(path string) (net.Listener, error) {
	l, err := net.Listen("unix", path)
	if !errors.Is(err, syscall.EADDRINUSE) {
		return l, err
	}

	// a connection to a file that is not a socket is refused too
	if fi, statErr := os.Lstat(path); statErr != nil || fi.Mode().Type() != os.ModeSocket {
		return nil, err
	}

	conn, dialErr := net.Dial("unix", path)
	if dialErr == nil {
		conn.Close()
	}
	if !errors.Is(dialErr, syscall.ECONNREFUSED) {
		return nil, err
	}

	log.Info("removing stale socket %v", path)
	if err := os.Remove(path); err != nil {
		return nil, err
	}

	return net.Listen("unix", path)
}

var acceptRetryDelay = time.Second

// commandSocketAccept handles each client of l until l closes.
func commandSocketAccept(l net.Listener) {
	for {
		conn, err := l.Accept()
		if errors.Is(err, net.ErrClosed) {
			return
		} else if err != nil {
			// out of file descriptors, Accept fails immediately every time
			log.Error("commandSocket: accept: %v", err)
			time.Sleep(acceptRetryDelay)
			continue
		}
		log.Infoln("client connected")

		go commandSocketHandle(conn)
	}
}

func commandSocketHandle(c net.Conn) {
	defer c.Close()

	enc := json.NewEncoder(c)
	dec := json.NewDecoder(c)

	var err error

	for err == nil {
		var r Request

		if err = dec.Decode(&r); err != nil {
			break
		}

		log.Debug("got commands from socket: `%v`", r.Command)

		resps, cmdErr := minicli.ProcessString(r.Command, false)
		if cmdErr != nil {
			resp := &minicli.Response{Host: hostname, Error: cmdErr.Error()}
			err = sendLocalResp(enc, minicli.Responses{resp}, false)
			continue
		}

		// HAX: Work around so that we can add the more boolean.
		var prev minicli.Responses

		// Keep sending until we hit the first error, then just consume the
		// channel to ensure that we release any locks acquired by cmd.
		for resp := range resps {
			if prev != nil && err == nil {
				err = sendLocalResp(enc, prev, true)
			} else if err != nil && len(resp) > 0 {
				log.Info("dropping resp from %v", resp[0].Host)
			}

			prev = resp
		}

		if err == nil {
			err = sendLocalResp(enc, prev, false)
		}
	}

	if err == io.EOF {
		// the client exited after its last command
		log.Debug("client disconnected: %v", err)
		return
	}

	log.Errorln(err)
}

func sendLocalResp(enc *json.Encoder, resp minicli.Responses, more bool) error {
	r := Response{
		More: more,
	}
	if resp != nil {
		r.Resp = resp
		r.Rendered = resp.FullString()
	}

	return enc.Encode(&r)
}
