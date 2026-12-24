// Copyright 2015-2023 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/sandia-minimega/minimega/v2/internal/qmp"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
	"github.com/sandia-minimega/minimega/v2/pkg/ranges"
)

var deployCLIHandlers = []minicli.Handler{
	{ // deploy
		HelpShort: "copy and run minimega on remote nodes",
		HelpLong: `
deploy copies and runs minimega on remote nodes, facilitating the deployment of
minimega to a cluster. By default, deploy will launch minimega with the same
flags used when starting this minimega, and add the -nostdin flag so that the
remote minimega can be backgrounded. deploy leaves out the flags that make
minimega print and exit or act as a client: -suggest, -completion, -e,
-version, -attach, -pipe and -cli. Flags set with "deploy flags" replace the
default flags. For example, to launch minimega on nodes kn1 and kn2:

	deploy launch kn[1-2]

deploy uses scp/ssh to copy and run minimega. By default, minimega will attempt
to login to remote nodes using the current user. This can be changed by
providing a username. If using a different username, you can optionally specify
the use of sudo when launching minimega (you typically need to run minimega as
root).

deploy gives an error for a host that does not answer for 30 seconds at the
start of a connection. If a host stops answering later, the limit is about 45
seconds.

In order to override the flags passed to remote minimega instances, provide
flags with 'deploy flags'. For example:

	deploy flags -base=/opt/minimega -level=debug

To customize stdout and stderr, use 'deploy stdout' and 'deploy stderr':

	deploy stdout /var/log/minimega.out
	deploy stderr /var/log/minimega.err

By default, stdout and stderr are written to /dev/null. With sudo, root opens
the two files. If you set one of them, the sudo rule must allow "nohup sh". Use
a folder that only root can write to. In another folder, a user can make root
overwrite a file with a symbolic link.
	`,
		Patterns: []string{
			"deploy <launch,> <hosts>",
			"deploy <launch,> <hosts> <user> [sudo,]",
			"deploy <flags,> [minimega flags]...",
			"deploy <stdout,> [path]",
			"deploy <stderr,> [path]",
		},
		Call: wrapSimpleCLI(cliDeploy),
	},
	{ // clear deploy
		HelpShort: "reset deploy flags",
		HelpLong: `
Reset the deploy flags to their default value, which is equal to the launch
flags used when launching minimega, less the flags that make minimega print and
exit or act as a client.`,
		Patterns: []string{
			"clear deploy flags",
		},
		Call: wrapSimpleCLI(cliDeployClear),
	},
}

var (
	// deployLock protects the three settings
	deployLock   sync.Mutex
	deployFlags  []string
	deployStdout string
	deployStderr string
)

// deploySSHOptions are for scp and ssh. A host that does not answer ends the
// connection: after 30 seconds at the start, and after 45 seconds (three times
// the interval) later.
var deploySSHOptions = []string{
	"-o", "StrictHostKeyChecking=no",
	"-o", "ConnectTimeout=30",
	"-o", "ServerAliveInterval=15",
}

func cliDeploy(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	hosts := c.StringArgs["hosts"]
	user := c.StringArgs["user"]
	sudo := c.BoolArgs["sudo"]
	flagsList := c.ListArgs["minimega"]

	// pathSetting returns the setting, or stores the argument "path" in it
	pathSetting := func(setting *string) {
		deployLock.Lock()
		defer deployLock.Unlock()

		if path := c.StringArgs["path"]; path == "" {
			resp.Response = *setting
		} else {
			*setting = path
		}
	}

	if c.BoolArgs["flags"] {
		if flagsList == nil {
			resp.Response = deployGetFlags(false)
			return nil
		}

		deployLock.Lock()
		defer deployLock.Unlock()

		deployFlags = flagsList
		return nil
	} else if c.BoolArgs["stdout"] {
		pathSetting(&deployStdout)
		return nil
	} else if c.BoolArgs["stderr"] {
		pathSetting(&deployStderr)
		return nil
	}

	hostsExpanded, err := ranges.SplitList(hosts)
	if err != nil {
		return err
	}
	log.Debug("got expanded hosts: %v", hostsExpanded)

	// scp and ssh would read these as options
	if strings.HasPrefix(user, "-") {
		return fmt.Errorf("invalid user %q: it starts with a dash", user)
	}
	for _, host := range hostsExpanded {
		if strings.HasPrefix(host, "-") {
			return fmt.Errorf("invalid host %q: it starts with a dash", host)
		}
	}

	// Append timestamp to filename so that each deploy produces a new binary
	// on the remote system. Using the timestamp allows us to quickly identify
	// the latest binary after multiple deployments.
	fname := fmt.Sprintf("minimega_deploy_%v", time.Now().Unix())
	remotePath := filepath.Join(os.TempDir(), fname)
	log.Debug("remotePath: %v", remotePath)

	// copy minimega
	copied, errs := deployCopy(hostsExpanded, user, remotePath)

	// launch minimega on each remote node that has the copy
	errs2 := deployRun(copied, user, remotePath, sudo)

	return makeErrSlice(append(errs, errs2...))
}

// deployCopy copies minimega to each host. It returns the hosts that have the
// copy, and the errors of the others.
func deployCopy(hosts []string, user, remotePath string) ([]string, []error) {
	log.Debug("deployCopy: %v, %v", hosts, user)

	var copied []string
	var errs []error

	minimegaBinary := fmt.Sprintf("/proc/%v/exe", os.Getpid())
	log.Debug("minimega binary: %v", minimegaBinary)

	for _, host := range hosts {
		command := append([]string{"scp", "-B"}, deploySSHOptions...)
		command = append(command, minimegaBinary)
		if user != "" {
			command = append(command, fmt.Sprintf("%v@%v:%v", user, host, remotePath))
		} else {
			command = append(command, fmt.Sprintf("%v:%v", host, remotePath))
		}
		log.Debug("scp command: %v", command)

		out, err := processWrapper(command...)
		if err != nil {
			errs = append(errs, fmt.Errorf("%v: %v: %v", host, err, out))
			continue
		}
		copied = append(copied, host)
	}

	return copied, errs
}

func deployRun(hosts []string, user, remotePath string, sudo bool) []error {
	log.Debug("deployRun: %v, %v", hosts, user)

	var errs []error

	minimegaCommand := deployCommand(remotePath, sudo)

	for _, host := range hosts {
		command := append([]string{"ssh"}, deploySSHOptions...)
		if user != "" {
			command = append(command, fmt.Sprintf("%v@%v", user, host))
		} else {
			command = append(command, fmt.Sprintf("%v", host))
		}
		command = append(command, minimegaCommand)
		log.Debug("ssh command: %v", command)

		out, err := processWrapper(command...)
		if err != nil {
			errs = append(errs, fmt.Errorf("%v: %v: %v", host, err, out))
		}
	}

	return errs
}

// deployCommand returns the command that starts minimega on a remote host. The
// status of a command in the background is lost, so the script first runs
// "minimega -version" and opens the output files in the foreground.
func deployCommand(remotePath string, sudo bool) string {
	flags := deployGetFlags(true)
	log.Debug("minimega flags: %v", flags)

	deployLock.Lock()
	stdout, stderr := deployStdout, deployStderr
	deployLock.Unlock()

	minimega := qmp.ShellQuote(remotePath)
	if sudo && (stdout != "" || stderr != "") {
		return "sh -c " + qmp.ShellQuote(deploySudoScript(minimega, stdout, stderr, flags))
	}

	check, start := minimega, "nohup "+minimega
	if sudo {
		// the sudo rule of a user can allow only nohup
		check, start = "sudo "+start, "sudo -b "+start
	}

	// no space after ">", so that stdout can be ">file", and stderr "&1"
	script := fmt.Sprintf("%v -version > /dev/null && exec >%v 2>%v && { %v %v & }",
		check, deployOutput(stdout), deployOutput(stderr), start, flags)

	// the login shell can have another syntax
	return "sh -c " + qmp.ShellQuote(script)
}

// deploySudoScript returns the script of deployCommand that opens the output
// files as root. The shell of the login user reads the text of the settings, so
// that "~" is the home folder of that user.
func deploySudoScript(minimega, stdout, stderr, flags string) string {
	outFile, outTo := deployRootOutput(stdout, `"$o"`)
	errFile, errTo := deployRootOutput(stderr, `"$e"`)
	if strings.HasPrefix(errFile, "&") {
		// "&1" is not a path
		errFile, errTo = "", errFile
	}

	root := `m=$1 o=$2 e=$3; shift 3; "$m" -version > /dev/null && exec >` + outTo + ` 2>` + errTo + ` && { "$m" "$@" & }`

	return fmt.Sprintf(`o=%v e=%v; sudo nohup sh -c %v sh %v "$o" "$e" %v`,
		outFile, errFile, qmp.ShellQuote(root), minimega, flags)
}

// deployRootOutput returns the text of the path that the login user reads, and
// the end of the redirect of root to name. The setting ">file" is to append.
func deployRootOutput(setting, name string) (path, redirect string) {
	if strings.HasPrefix(setting, ">") {
		return deployOutput(strings.TrimLeft(setting, "> \t")), ">" + name
	}

	return deployOutput(setting), name
}

// deployOutput returns the text for a redirect to path, which the user gave as
// the shell reads it. A space with no quote ends the path, so quote that one.
func deployOutput(path string) string {
	if path == "" {
		return "/dev/null"
	}
	if strings.ContainsFunc(path, unicode.IsSpace) && !strings.ContainsAny(path, `\"'`) {
		return qmp.ShellQuote(path)
	}

	return path
}

// deployGetFlags returns the flags of the remote minimega as text. If quote is
// true, it quotes the default flags for a shell.
func deployGetFlags(quote bool) string {
	deployLock.Lock()
	flags := deployFlags
	deployLock.Unlock()

	if flags != nil {
		// the user gives text for a shell, so quote does not change it
		f := strings.Join(flags, " ")

		if !strings.Contains(f, "nostdin") {
			f += " -nostdin=true"
		}

		return f
	}

	// Default to having all mesh nodes using this node as the head node for
	// logging and file transfer purposes.
	args := deployFlagArgs(flag.CommandLine, hostname)
	if quote {
		for i, arg := range args {
			args[i] = qmp.ShellQuote(arg)
		}
	}

	return strings.Join(args, " ")
}

// deployFlagArgs returns the flags of fs as arguments for a remote minimega,
// with headnode as its head node.
func deployFlagArgs(fs *flag.FlagSet, headnode string) []string {
	flags := []string{fmt.Sprintf("-headnode=%s", headnode)}

	fs.VisitAll(func(f *flag.Flag) {
		// ignore headnode setting for this node (will likely be empty)
		if f.Name == "headnode" {
			return
		}

		// A one-shot flag makes the remote minimega print and exit, or act
		// as a client, and not run as a node. An empty -suggest= counts as
		// set.
		if oneShotFlags[f.Name] {
			return
		}

		if f.Name == "nostdin" {
			flags = append(flags, fmt.Sprintf("-%v=true", f.Name))
		} else {
			flags = append(flags, fmt.Sprintf("-%v=%v", f.Name, f.Value.String()))
		}
	})

	return flags
}

func cliDeployClear(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	deployLock.Lock()
	defer deployLock.Unlock()

	deployFlags = nil
	return nil
}
