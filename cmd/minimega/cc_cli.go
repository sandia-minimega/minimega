// Copyright 2015-2023 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"encoding/base64"
	"encoding/gob"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/ron"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

type ccMount struct {
	// Name of the VM, kept to help with unmount
	Name string
	// Addr for UFS
	Addr string
	// Path where the filesystem is mounted
	Path string
}

func init() {
	// for serializing Data across the mesh
	gob.Register([]ron.Command{})
	gob.Register([]ron.ClientInfo{})
	gob.Register([]ron.ClientResponse{})
}

var ccCLIHandlers = []minicli.Handler{
	{ // cc
		HelpShort: "command and control commands",
		HelpLong: `
Command and control for VMs running the miniccc client. Commands may include
regular commands, backgrounded commands, and any number of sent and/or received
files. Commands will be executed in command creation order. For example, to
send a file 'foo' and display the contents on a remote VM:

	cc send foo
	cc exec cat foo

Files to be sent must be in the filepath directory, as set by the -filepath
flag when launching minimega.

Executed commands can have their stdio tied to pipes used by the plumb and pipe
APIs. To use named pipes, simply specify stdin, stdout, or stderr as a
key=value pair. For example:

	cc exec stderr=foo cat server.log
	cc background stdin=foo stdout=bar /usr/bin/program

Executed commands can also be marked to be sent to miniccc clients only once.
Each client gets the command once, including clients that connect after it was
posted. It is not sent again if the client restarts (for example, after a
reboot).

	cc exec-once shutdown -r now

Executed commands run as the miniccc client's own user. On Windows this is
normally a service, which cannot interact with the desktop. To run a command in
the logged-in user's desktop session instead, specify session.
"session=user" runs the command as a logged-in user, and "session=elevated"
tries to run with that user's administrator rights. For example:

	cc exec session=user whoami
	cc background session=elevated regedit.exe

On Windows, the command fails if no user is logged in or if "session=elevated"
is selected and the logged-in user does not have privileges. On Linux, the
session option is ignored and commands run as the miniccc client's own user.

A command can also have a time limit. When the time is up, the client kills the
command. On Linux, it also kills the processes in the process group of the
command. A process that left the group, for example with setsid, stays alive.
The limit is a duration such as "30s" or "5m". Without a limit, the client
waits for a foreground command to end, and does not start the next command
until then. The exception is a command that only kills processes, such as "cc
process kill". It runs at once, even while a foreground command runs. If the
server sends the kill together with an earlier command that can start a
process, the kill waits behind that command. A kill of a process that already
runs never waits. The commands that the server sends after a kill start after
the kill ends. A
foreground command that the limit stops returns exit code -1 and a note in its
stderr. A background command that the limit stops returns no note. For example:

	cc exec timeout=30s /usr/bin/program
	cc background timeout=1h /usr/bin/program

Responses are organized in a structure within <filepath>/miniccc_responses, and
include subdirectories for each client response named by the client's UUID.
Responses can also be displayed on the command line with the 'responses'
command.

Responses to executed commands (not backgrounded) will include the command's
exit code, which can be displayed with the 'exitcode' command. An updated
miniccc handles file transfer errors as follows. If a file transfer fails, the
response has the error in stderr and the exit code is -1. A command whose
'send' files did not arrive does not run. This applies only to the command that
has both the executable and the 'send' files. A separate later 'cc exec' is not
held back, and it can use an old copy of the file. An older miniccc only logs
the error and does not hold the command back.

If a 'send' file exists on the client, an updated client sends its size and
SHA-256 hash. An updated server sends the file only if the server copy differs.
A new copy replaces the old one when it is complete. An updated client always
gets a full transfer from an older server. An older client does not ask for a
file that it already has.

Filters may be set to limit which clients may execute a posted command.  For
example, to filter on VMs that are running windows and have a specific IP.

	cc filter os=windows ip=10.0.0.1

Users can also filter by VM tags. For example, to filter on VMs that have the
tag with key foo and value bar set:

	cc filter tag=foo:bar

If users wish, they may drop the tag= prefix and key=value pairs will be
treated as tags:

	cc filter foo=bar

Users can also filter by any column in "vm info" using a similar syntax:

	cc filter name=server
	cc filter type=kvm

"vm info" columns take precedence over tags when both define the same key.

Each connection, such as a "minimega -attach" session or a Python program, has
its own filter in each namespace once it has set or cleared one with "cc
filter" or "clear cc filter". Other connections cannot change that filter.
After "clear cc filter", the commands of the connection are sent to every
client until the connection sets a filter again.

A connection that has not set or cleared a filter in the namespace uses the
filter that was set most recently by any connection. Thus, separate "minimega
-e" commands still share one filter, and a filter that one program sets can
change which clients the commands of another program reach. "clear cc" clears
the filter and makes the connection use this shared filter again. "cc filter"
without arguments shows the filter that the connection uses. For a connection
with its own filter, only the host that the connection is to shows it.

To set the filter for a single command instead, use "cc with-filter". The
command is sent to the clients that match the given filter, and the filter
from "cc filter" is not used or changed. This is the safe way for a program to
send a command to one VM:

	cc with-filter uuid=99d2c66f-7e8f-4a26-af92-3876284d33f5 exec hostname
	cc with-filter name=server send script.sh

To give more than one id=value pair, quote them. To send a command to every
client, whatever filter is set, use "all":

	cc with-filter "os=linux ip=10.0.0.0/24" background-once /usr/bin/program
	cc with-filter all exec hostname

The filter of "cc with-filter" is used as it is written: environment variables
in it are not expanded. A uuid, hostname, arch, os, ip, or mac with no value is
an error, because it would match every client. All hosts of the namespace must
have "cc with-filter", which is also how a connection with its own filter sends
its commands to them.

"cc with-filter" works with send, recv, exec, exec-once, background,
background-once, process kill, process killall, log level, rtunnel, and
test-conn. "cc commands" shows the filter of each command.

"cc mount" allows direct access to a guest's filesystem over the command and
control connection. When given a VM uuid or name and a path, the VM's
filesystem is mounted to the local machine at the provided path. "cc mount"
without arguments displays the existing mounts. Users can use "clear cc mount"
to unmount the filesystem of one or all VMs. This should be done before killing
or stopping the VM ("clear namespace <name>" will handle this automatically).

"cc tunnel" allows users to tunnel TCP connections to a local port through a VM
to a remote port. The local port will be created on the minimega cluster host
that the tunneling VM is running on. The remote port can be on the same VM or on
a different VM the tunneling VM has network access to.

"cc rtunnel" creates reverse tunnels. Each connected client that matches the
current filter listens on the source port and tunnels TCP connections back to
the minimega cluster host that the client is connected to. That host then
connects to the destination host and port, which can be any host it has network
access to. For example, to connect port 4444 on each client to a web server:

	cc rtunnel 4444 myserver 80

"cc rtunnel list" shows the reverse tunnels that are open on each client, or
only on the given VM. "cc tunnel list" does not show reverse tunnels.

"cc rtunnel" returns an error if no client matches the filter. If a client does
not open its tunnel, the error gives the UUID of that client. The tunnels on the
other clients stay open.

"cc test-conn" allows users to test network connectivity from a guest to the
given IP or domain name and port. The wait timeout should be specified as a Go
duration string (e.g. 5s, 1m). If "udp" is used, a "base64 udp packet" that will
generate a valid response must be specified. Results of the test will be written
to the command's STDOUT file, whether it passed or failed. An example test is as
follows:

	cc test-conn tcp 10.0.0.68 443 wait 10s

If the above test passes, STDOUT for the command will contain the following:

	10.0.0.68:443 | pass

If it fails, STDOUT will instead contain the following:

	10.0.0.68:443 | fail

"cc auto-update true" lets miniccc clients replace their binary with a matching
miniccc binary from the files directory when the two binaries are different.
When you enable the setting, each host gets the binaries over the mesh. The
update kills the commands that the client runs, in the background or not. "cc clients"
shows the capabilities of each client. Clients without the "auto-update"
capability need a manual update.

For more documentation, see the article "Command and Control (cc)".`,
		Patterns: []string{
			"cc",
			"cc <listen,> <port>",
			"cc <auto-update,> [true,false]",
			"cc <clients,>",
			"cc <filter,> [filter]...",
			"cc <commands,>",

			"cc <prefix,> [prefix]",

			"cc <send,> <file>...",
			"cc <recv,> <file>...",
			"cc <exec,> <command>...",
			"cc <exec-once,> <command>...",
			"cc <background,> <command>...",
			"cc <background-once,> <command>...",

			"cc <process,> <list,> <vm name, uuid or all>",
			"cc <process,> <kill,> <pid or all>",
			"cc <process,> <killall,> <name>",

			"cc <log,> level <debug,info,warn,error,fatal>",

			"cc <responses,> <id or prefix or all> [raw,]",
			"cc <exitcode,> <id> <vm name, hostname, or uuid>",

			"cc <tunnel,> <vm name or uuid> <src port> <host> <dst port>",
			"cc <tunnel,> <close,> <vm name or uuid> <id>",
			"cc <tunnel,> <list,> <vm name, uuid, or all>",
			"cc <rtunnel,> <src port> <host> <dst port>",
			"cc <rtunnel,> <list,> [vm name, uuid, or all]",

			"cc <delete,> <command,> <id or prefix or all>",
			"cc <delete,> <response,> <id or prefix or all>",

			"cc <test-conn,> <tcp,udp> <ip or fqdn> <port> wait <timeout> [base64 udp packet]",

			// The same commands with a filter for the one command, see
			// ccUsesFilter.
			"cc <with-filter,> <filter> <send,> <file>...",
			"cc <with-filter,> <filter> <recv,> <file>...",
			"cc <with-filter,> <filter> <exec,> <command>...",
			"cc <with-filter,> <filter> <exec-once,> <command>...",
			"cc <with-filter,> <filter> <background,> <command>...",
			"cc <with-filter,> <filter> <background-once,> <command>...",
			"cc <with-filter,> <filter> <process,> <kill,> <pid or all>",
			"cc <with-filter,> <filter> <process,> <killall,> <name>",
			"cc <with-filter,> <filter> <log,> level <debug,info,warn,error,fatal>",
			"cc <with-filter,> <filter> <rtunnel,> <src port> <host> <dst port>",
			"cc <with-filter,> <filter> <test-conn,> <tcp,udp> <ip or fqdn> <port> wait <timeout> [base64 udp packet]",
		},
		Call: wrapCCCLI(cliCC),
	},
	{ // cc mount
		HelpShort: "list mounted filesystems",
		Patterns: []string{
			"cc mount",
		},
		Call: cliCCMount,
	},
	{ // cc mount uuid
		HelpShort: "mount VM filesystem",
		Patterns: []string{
			"cc mount <uuid or name> [path]",
		},
		Call: cliCCMountUUID,
	},
	{ // clear cc
		HelpShort: "reset command and control state",
		HelpLong: `
Resets state for the command and control infrastructure provided by minimega.
See "help cc" for more information.`,
		Patterns: []string{
			"clear cc",
			"clear cc <commands,>",
			"clear cc <filter,>",
			"clear cc <prefix,>",
			"clear cc <responses,>",
		},
		Call: wrapSimpleCLI(cliCCClear),
	},
	{ // clear cc mount
		HelpShort: "unmount VM filesystem",
		Patterns: []string{
			"clear cc mount [uuid or name or path]",
		},
		Call: cliCCClearMount,
	},
}

// wrapCCCLI wraps the cc subcommands with the wrapper that ccCLIWrapper
// selects for each command. The broadcast wrapper is cliCCBroadcast. On the
// host where the command was entered, ccOrigin handles the command first.
func wrapCCCLI(fn wrappedCLIFunc) minicli.CLIFunc {
	broadcast := minicli.CLIFunc(cliCCBroadcast)
	vmTarget := wrapVMTargetCLI(fn)
	rtunnel := wrapCCRTunnelCLI(fn)

	return func(c *minicli.Command, respChan chan<- minicli.Responses) {
		// See note in wrapBroadcastCLI.
		if c.Source == "" {
			// Another connection can change the active namespace. The filter
			// and the hosts must come from the same namespace.
			c.SetNamespace(resolveNamespace(c).Name)

			var done bool

			if c, done = ccOrigin(c, respChan); done {
				return
			}
		}

		ccCLIWrapper(c, broadcast, vmTarget, rtunnel)(c, respChan)
	}
}

// ccCLIWrapper returns rtunnel for "cc rtunnel", vmTarget for "cc rtunnel
// list" with a VM name or UUID, and broadcast for the other cc subcommands.
// vmTarget ignores the "vm not found" errors from the hosts that do not run
// the VM.
func ccCLIWrapper(c *minicli.Command, broadcast, vmTarget, rtunnel minicli.CLIFunc) minicli.CLIFunc {
	if !c.BoolArgs["rtunnel"] {
		return broadcast
	}

	if !c.BoolArgs["list"] {
		return rtunnel
	}

	if v := c.StringArgs["vm"]; v != "" && v != Wildcard {
		return vmTarget
	}

	return broadcast
}

// wrapCCRTunnelCLI broadcasts "cc rtunnel" to all hosts in the namespace like
// wrapBroadcastCLI, then merges the responses with mergeCCRTunnelResponses.
func wrapCCRTunnelCLI(fn wrappedCLIFunc) minicli.CLIFunc {
	localFunc := wrapSimpleCLI(fn)

	return func(c *minicli.Command, respChan chan<- minicli.Responses) {
		ns := resolveNamespace(c)

		// See note in wrapBroadcastCLI.
		if c.Source != "" {
			localFunc(c, respChan)
			return
		}

		res := minicli.Responses{}

		for resps := range runCommands(namespaceCommands(ns, c)...) {
			res = append(res, resps...)
		}

		respChan <- mergeCCRTunnelResponses(res)
	}
}

// mergeCCRTunnelResponses removes the responses from hosts that have no
// matching client. When every host has no matching client, it keeps the first
// of those responses so that the command still fails.
func mergeCCRTunnelResponses(resps minicli.Responses) minicli.Responses {
	res := minicli.Responses{}
	var noClients *minicli.Response

	for _, resp := range resps {
		if isNoCCClients(resp.Error) {
			if noClients == nil {
				noClients = resp
			}
			continue
		}

		res = append(res, resp)
	}

	if len(res) == 0 && noClients != nil {
		return minicli.Responses{noClients}
	}

	return res
}

// isNoCCClients reports whether err is the error text of ron.ErrNoClients.
// Responses from other hosts carry only the text of the error.
func isNoCCClients(err string) bool {
	return strings.HasPrefix(err, ron.ErrNoClients.Error()+" ")
}

// Functions pointers to the various handlers for the subcommands
var ccCliSubHandlers = map[string]wrappedCLIFunc{
	"background":      cliCCBackground,
	"background-once": cliCCBackgroundOnce,
	"clients":         cliCCClients,
	"commands":        cliCCCommand,
	"delete":          cliCCDelete,
	"exec":            cliCCExec,
	"exec-once":       cliCCExecOnce,
	"filter":          cliCCFilter,
	"log":             cliCCLog,
	"prefix":          cliCCPrefix,
	"process":         cliCCProcess,
	"recv":            cliCCFileRecv,
	"responses":       cliCCResponses,
	"exitcode":        cliCCExitCode,
	"rtunnel":         cliCCRTunnel,
	"send":            cliCCFileSend,
	"tunnel":          cliCCTunnel,
	"listen":          cliCCListen,
	"auto-update":     cliCCAutoUpdate,
	"test-conn":       cliCCTestConn,
}

func cliCC(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	// Dispatcher for a sub handler
	if len(c.BoolArgs) > 0 {
		for k, fn := range ccCliSubHandlers {
			if c.BoolArgs[k] {
				log.Debug("cc handler %v", k)
				return fn(ns, c, resp)
			}
		}

		return unreachable()
	}

	// If no sub handler, display the number of clients instead
	resp.Header = []string{"clients"}
	resp.Tabular = [][]string{
		[]string{
			strconv.Itoa(ns.ccServer.Clients()),
		},
	}

	return nil
}

// Values of Namespace.ccAutoUpdate.
const (
	ccAutoUpdateUnset int32 = iota
	ccAutoUpdateTrue
	ccAutoUpdateFalse
)

// cliCCBroadcast broadcasts cc commands to the hosts in the namespace. When
// "cc auto-update" succeeds on all hosts, it records the setting for hosts
// added later.
func cliCCBroadcast(c *minicli.Command, respChan chan<- minicli.Responses) {
	if c.Source != "" || !c.BoolArgs["auto-update"] || !(c.BoolArgs["true"] || c.BoolArgs["false"]) {
		wrapBroadcastCLI(cliCC)(c, respChan)
		return
	}

	out := make(chan minicli.Responses, 1)
	wrapBroadcastCLI(cliCC)(c, out)
	res := <-out

	ok := true
	for _, resp := range res {
		if resp.Error != "" {
			ok = false
		}
	}

	if ok {
		setting := ccAutoUpdateFalse
		if c.BoolArgs["true"] {
			setting = ccAutoUpdateTrue
		}
		resolveNamespace(c).ccAutoUpdate.Store(setting)
	}

	respChan <- res
}

func cliCCAutoUpdate(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	if c.BoolArgs["true"] || c.BoolArgs["false"] {
		enable := c.BoolArgs["true"]

		// iom is nil only when the mesh is not running, for example in tests
		if enable && iom != nil {
			subpath := ns.Name
			if ns.Name == DefaultNamespace {
				subpath = ""
			}

			get := func(file string) error {
				_, err := iomHelper(file, c.Source)
				return err
			}
			if err := fetchCCUpdateFiles(subpath, iom.Info, get); err != nil {
				return err
			}
		}

		ns.ccServer.SetAutoUpdate(enable)
		return nil
	}

	resp.Response = strconv.FormatBool(ns.ccServer.AutoUpdate())
	return nil
}

// fetchCCUpdateFiles uses list to find the miniccc update binaries on the mesh
// in the files directory and in subpath, and uses get to fetch each one.
func fetchCCUpdateFiles(subpath string, list func(string) []string, get func(string) error) error {
	dirs := []string{""}
	if subpath != "" {
		dirs = append(dirs, subpath)
	}

	seen := map[string]bool{}

	for _, dir := range dirs {
		for _, pattern := range []string{"miniccc", "miniccc.exe", "miniccc-*"} {
			for _, file := range list(filepath.Join(dir, pattern)) {
				file = filepath.Clean(file)
				if seen[file] || filepath.Dir(file) != filepath.Clean(dir) || !ron.IsUpdateFile(filepath.Base(file)) {
					continue
				}
				seen[file] = true

				if err := get(file); err != nil {
					return fmt.Errorf("unable to get file %s via the mesh: %w", file, err)
				}
			}
		}
	}

	if len(seen) == 0 {
		return errors.New("no miniccc binaries found on the mesh")
	}

	return nil
}

// tunnel
func cliCCTunnel(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	v := c.StringArgs["vm"]

	if c.BoolArgs["close"] {
		vm := ns.FindVM(v)
		if vm == nil {
			return vmNotFound(v)
		}

		id := c.StringArgs["id"]
		tid, err := strconv.Atoi(id)
		if err != nil {
			return fmt.Errorf("invalid format for tunnel ID")
		}

		if err := ns.ccServer.CloseForward(vm.GetUUID(), tid); err != nil {
			return err
		}

		return nil
	}

	if c.BoolArgs["list"] {
		names, vms, err := ccTunnelVMs(ns, v)
		if err != nil {
			return err
		}

		resp.Header = []string{"vm", "id", "src port", "dst", "dst port"}
		resp.Tabular = [][]string{}

		for _, name := range names {
			forwards, err := ns.ccServer.ListForwards(vms[name])
			if err != nil {
				return err
			}

			var ids []int
			for id := range forwards {
				ids = append(ids, id)
			}

			sort.Ints(ids)

			for _, id := range ids {
				tokens := strings.Split(forwards[id], ":")

				resp.Tabular = append(resp.Tabular, []string{
					name,
					strconv.Itoa(id),
					tokens[0],
					tokens[1],
					tokens[2],
				})
			}
		}

		return nil
	}

	src, err := strconv.Atoi(c.StringArgs["src"])
	if err != nil {
		return fmt.Errorf("non-integer src: %v : %v", c.StringArgs["src"], err)
	}

	dst, err := strconv.Atoi(c.StringArgs["dst"])
	if err != nil {
		return fmt.Errorf("non-integer dst: %v : %v", c.StringArgs["dst"], err)
	}

	host := c.StringArgs["host"]

	// get the vm uuid
	vm := ns.FindVM(v)
	if vm == nil {
		return vmNotFound(v)
	}

	log.Debug("got vm: %v %v", vm.GetID(), vm.GetName())

	uuid := vm.GetUUID()

	return ns.ccServer.Forward(uuid, src, host, dst)
}

// ccTunnelVMs returns the sorted names of the VMs that v selects and maps each
// name to the UUID of that VM. v is a VM name, a UUID, or Wildcard for every
// connected client.
func ccTunnelVMs(ns *Namespace, v string) ([]string, map[string]string, error) {
	// map VM name --> VM UUID
	vms := make(map[string]string)

	if v == Wildcard {
		clients := ns.ccServer.GetClients()

		for _, client := range clients {
			vm := ns.FindVM(client.UUID)
			if vm == nil {
				return nil, nil, vmNotFound(client.UUID)
			}

			vms[vm.GetName()] = client.UUID
		}
	} else {
		vm := ns.FindVM(v)
		if vm == nil {
			return nil, nil, vmNotFound(v)
		}

		vms[v] = vm.GetUUID()
	}

	var names []string
	for name := range vms {
		names = append(names, name)
	}

	sort.Strings(names)

	return names, vms, nil
}

// rtunnel
func cliCCRTunnel(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	if c.BoolArgs["list"] {
		return cliCCRTunnelList(ns, c, resp)
	}

	src, err := strconv.Atoi(c.StringArgs["src"])
	if err != nil {
		return fmt.Errorf("non-integer src: %v : %v", c.StringArgs["src"], err)
	}

	dst, err := strconv.Atoi(c.StringArgs["dst"])
	if err != nil {
		return fmt.Errorf("non-integer dst: %v : %v", c.StringArgs["dst"], err)
	}

	filter, err := ns.ccCommandFilter(c)
	if err != nil {
		return err
	}

	return ns.ccServer.Reverse(filter, src, c.StringArgs["host"], dst)
}

// rtunnel list
func cliCCRTunnelList(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	v := c.StringArgs["vm"]
	if v == "" {
		v = Wildcard
	}

	names, vms, err := ccTunnelVMs(ns, v)
	if err != nil {
		return err
	}

	resp.Header = []string{"vm", "src port", "dst", "dst port"}
	resp.Tabular = [][]string{}

	for _, name := range names {
		reverses, err := ns.ccServer.ListReverses(vms[name])
		if err != nil {
			return err
		}

		sort.SliceStable(reverses, func(i, j int) bool {
			return reverses[i].Source < reverses[j].Source
		})

		for _, r := range reverses {
			resp.Tabular = append(resp.Tabular, []string{
				name,
				strconv.Itoa(r.Source),
				r.Host,
				strconv.Itoa(r.Dest),
			})
		}
	}

	return nil
}

// responses
func cliCCResponses(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	s := c.StringArgs["id"]
	raw := c.BoolArgs["raw"]

	if s == Wildcard {
		r, err := ns.ccServer.GetResponses(raw)
		if err != nil {
			return err
		}

		data, err := ns.ccServer.GetClientResponses(nil)
		if err != nil {
			return err
		}

		resp.Response = r
		resp.Data = data
		return nil
	} else if v, err := strconv.Atoi(s); err == nil {
		r, err := ns.ccServer.GetResponse(v, raw)
		if err != nil {
			return err
		}

		data, err := ns.ccServer.GetClientResponses(&v)
		if err != nil {
			return err
		}

		resp.Response = r
		resp.Data = data
		return nil
	}

	// must be searching for a prefix
	var match bool
	data := []ron.ClientResponse{}

	for _, c := range ns.ccServer.GetCommands() {
		if c.Prefix == s {
			s, err := ns.ccServer.GetResponse(c.ID, raw)
			if err != nil {
				return err
			}

			d, err := ns.ccServer.GetClientResponses(&c.ID)
			if err != nil {
				return err
			}

			resp.Response += s + "\n"
			data = append(data, d...)

			match = true
		}
	}

	if !match {
		return fmt.Errorf("no such prefix: `%v`", s)
	}

	sort.Slice(data, func(i, j int) bool {
		if data[i].ID != data[j].ID {
			return data[i].ID < data[j].ID
		}
		return data[i].UUID < data[j].UUID
	})
	resp.Data = data

	return nil
}

// exit code
func cliCCExitCode(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	id, err := strconv.Atoi(c.StringArgs["id"])
	if err != nil {
		return fmt.Errorf("invalid command ID provided")
	}

	vm := c.StringArgs["vm"]
	if lookup := ns.VMs.FindVM(vm); lookup != nil {
		vm = lookup.GetUUID()
	}

	code, err := ns.ccServer.GetExitCode(id, vm)
	if err != nil {
		return fmt.Errorf("unable to get exit code: %w", err)
	}

	resp.Response = strconv.Itoa(code)
	return nil
}

// prefix
func cliCCPrefix(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	if prefix, ok := c.StringArgs["prefix"]; ok {
		ns.ccPrefix.set(prefix)
		return nil
	}

	resp.Response = ns.ccPrefix.get()
	return nil
}

// filter
func cliCCFilter(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	if args := c.ListArgs["filter"]; len(args) > 0 {
		f, err := newCCFilter(args)
		if err != nil {
			return err
		}

		ns.ccFilters.set(c.Session, f)
		return nil
	}

	// Summary of current filter
	f, _ := ns.ccFilters.get(c.Session)
	f.table(resp)

	return nil
}

// send
func cliCCFileSend(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	files := make([]string, len(c.ListArgs["file"]))

	// Ensure each file to be sent to the VM is present locally before sending.
	for i, file := range c.ListArgs["file"] {
		original := file

		// Strip base path from the file if it's present since the base path gets
		// prepended to the relative path somewhere along the way.
		if strings.HasPrefix(file, *f_iomBase) {
			rel, err := filepath.Rel(*f_iomBase, file)
			if err != nil {
				return err
			}

			file = rel
		}

		_, err := iomHelper(file, c.Source)
		if err != nil {
			// There's no namespace directory created for the default namespace.
			if ns.Name == DefaultNamespace {
				return fmt.Errorf("unable to get file %s via the mesh: %w", original, err)
			}

			file = filepath.Join(ns.Name, file)

			// Try again, but this time with the namespace directory prepended.
			_, err := iomHelper(file, c.Source)
			if err != nil {
				return fmt.Errorf("unable to get file %s via the mesh: %w", original, err)
			}
		}

		files[i] = file
	}

	cmd, err := ns.ccServer.NewFilesSendCommand(files)
	if err != nil {
		return err
	}

	return ns.ccPost(c, cmd, resp)
}

// recv
func cliCCFileRecv(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	cmd := &ron.Command{}

	// Add new files to receive
	for _, file := range c.ListArgs["file"] {
		cmd.FilesRecv = append(cmd.FilesRecv, file)
	}

	return ns.ccPost(c, cmd, resp)
}

// background (just exec with background==true)
func cliCCBackground(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	cmd, err := ccCommandPreProcess(c.ListArgs["command"])
	if err != nil {
		return err
	}

	cmd.Background = true

	return ns.ccPost(c, cmd, resp)
}

// background-once (just exec with background==true)
func cliCCBackgroundOnce(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	cmd, err := ccCommandPreProcess(c.ListArgs["command"])
	if err != nil {
		return err
	}

	cmd.Once = true
	cmd.Background = true

	return ns.ccPost(c, cmd, resp)
}

func cliCCProcessKill(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	// kill all processes
	if c.StringArgs["pid"] == Wildcard {
		cmd := &ron.Command{PID: -1}

		return ns.ccPost(c, cmd, resp)
	}

	// kill single process
	pid, err := strconv.Atoi(c.StringArgs["pid"])
	if err != nil {
		return fmt.Errorf("invalid PID: `%v`", c.StringArgs["pid"])
	}

	cmd := &ron.Command{PID: pid}

	return ns.ccPost(c, cmd, resp)
}

func cliCCProcessKillAll(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	cmd := &ron.Command{
		KillAll: c.StringArgs["name"],
	}

	return ns.ccPost(c, cmd, resp)
}

// exec
func cliCCExec(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	cmd, err := ccCommandPreProcess(c.ListArgs["command"])
	if err != nil {
		return err
	}

	return ns.ccPost(c, cmd, resp)
}

// exec-once
func cliCCExecOnce(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	cmd, err := ccCommandPreProcess(c.ListArgs["command"])
	if err != nil {
		return err
	}

	cmd.Once = true

	return ns.ccPost(c, cmd, resp)
}

// process
func cliCCProcess(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	if c.BoolArgs["kill"] {
		return cliCCProcessKill(ns, c, resp)
	} else if c.BoolArgs["killall"] {
		return cliCCProcessKillAll(ns, c, resp)
	}

	// list processes
	v := c.StringArgs["vm"]

	var activeVms []string

	if v == Wildcard {
		clients := ns.ccServer.GetClients()
		for _, client := range clients {
			activeVms = append(activeVms, client.UUID)
		}
	} else {
		// get the vm uuid
		vm := ns.FindVM(v)
		if vm == nil {
			return vmNotFound(v)
		}
		log.Debug("got vm: %v %v", vm.GetID(), vm.GetName())
		activeVms = []string{vm.GetUUID()}
	}

	resp.Header = []string{"name", "uuid", "pid", "command"}
	for _, uuid := range activeVms {
		vm := ns.FindVM(uuid)
		if vm == nil {
			return vmNotFound(v)
		}

		processes, err := ns.ccServer.GetProcesses(uuid)
		if err != nil {
			return err
		}

		for _, p := range processes {
			resp.Tabular = append(resp.Tabular, []string{
				vm.GetName(),
				vm.GetUUID(),
				fmt.Sprintf("%v", p.PID),
				strings.Join(p.Command, " "),
			})
		}
	}

	return nil
}

// ccCommandPreProcess pops the leading key/value options off of the command
// list and returns a command with those options set.
func ccCommandPreProcess(c []string) (*ron.Command, error) {
	cmd := &ron.Command{}

	for i, v := range c {
		key, val, ok := strings.Cut(v, "=")
		if !ok {
			cmd.Command = c[i:]
			return cmd, nil
		}

		switch key {
		case "stdin":
			cmd.Stdin = val
		case "stdout":
			cmd.Stdout = val
		case "stderr":
			cmd.Stderr = val
		case "session":
			session := ron.Session(val)
			if !slices.Contains(ron.ValidSessions, session) {
				return nil, fmt.Errorf("invalid session: `%v`", val)
			}

			cmd.Session = session
		case "timeout":
			d, err := time.ParseDuration(val)
			if err != nil || d <= 0 {
				return nil, fmt.Errorf("invalid timeout: `%v`", val)
			}

			cmd.Timeout = d
		default:
			// perhaps some goofy filename with an = in it
			cmd.Command = c[i:]
			return cmd, nil
		}
	}

	return nil, errors.New("missing command")
}

func cliCCLog(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	// search for level in BoolArgs, we know that one of the BoolArgs will
	// parse without error thanks to minicli.
	var level log.Level
	for k := range c.BoolArgs {
		v, err := log.ParseLevel(k)
		if err == nil {
			level = v
			break
		}
	}

	cmd := &ron.Command{
		Level: &level,
	}

	return ns.ccPost(c, cmd, resp)
}

// clients
func cliCCClients(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	resp.Header = []string{
		"uuid", "hostname", "arch", "os", "ip", "mac", "capabilities",
	}

	resp.Data = ns.ccServer.GetClientInfo()

	for _, c := range ns.ccServer.GetClients() {
		row := []string{
			c.UUID,
			c.Hostname,
			c.Arch,
			c.OS,
			fmt.Sprintf("%v", c.IPs),
			fmt.Sprintf("%v", c.MACs),
			strings.Join(c.Capabilities, ","),
		}

		resp.Tabular = append(resp.Tabular, row)
	}

	return nil
}

// command
func cliCCCommand(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	resp.Header = []string{
		"id", "prefix", "command", "responses", "issued", "background", "once",
		"sent", "received", "connectivity", "level", "filter",
	}
	resp.Tabular = [][]string{}

	commands := ns.ccServer.GetCommands()

	// create sorted list of IDs
	var ids []int
	for id := range commands {
		ids = append(ids, id)
	}
	sort.Ints(ids)

	data := make([]ron.Command, 0, len(ids))

	for _, id := range ids {
		v := commands[id]
		data = append(data, *v)
		row := []string{
			strconv.Itoa(v.ID),
			v.Prefix,
			fmt.Sprintf("%v", v.Command),
			strconv.Itoa(len(v.CheckedIn)),
			strconv.Itoa(v.Issued),
			strconv.FormatBool(v.Background),
			strconv.FormatBool(v.Once),
			fmt.Sprintf("%v", v.FilesSend),
			fmt.Sprintf("%v", v.FilesRecv),
		}

		if v.ConnTest != nil {
			row = append(row, fmt.Sprintf("%s (%v wait)", v.ConnTest.Endpoint, v.ConnTest.Wait))
		} else {
			row = append(row, "")
		}

		if v.Level != nil {
			row = append(row, v.Level.String())
		} else {
			row = append(row, "")
		}

		row = append(row, fmt.Sprintf("%v", v.Filter))

		resp.Tabular = append(resp.Tabular, row)
	}

	resp.Data = data

	return nil
}

func cliCCDelete(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	s := c.StringArgs["id"]

	if c.BoolArgs["command"] {
		if s == Wildcard {
			ns.ccServer.ClearCommands()
			return nil
		} else if v, err := strconv.Atoi(s); err == nil {
			return ns.ccServer.DeleteCommand(v)
		}

		return ns.ccServer.DeleteCommands(s)
	} else if c.BoolArgs["response"] {
		if s == Wildcard {
			ns.ccServer.ClearResponses()
			return nil
		} else if v, err := strconv.Atoi(s); err == nil {
			return ns.ccServer.DeleteResponse(v)
		}

		return ns.ccServer.DeleteResponses(s)
	}

	return unreachable()
}

func cliCCListen(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	port, err := strconv.Atoi(c.StringArgs["port"])
	if err != nil {
		return err
	}

	return ns.ccServer.Listen(port)
}

func cliCCTestConn(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	if _, err := strconv.Atoi(c.StringArgs["port"]); err != nil {
		return fmt.Errorf("invalid port %s: %v", c.StringArgs["port"], err)
	}

	wait, err := time.ParseDuration(c.StringArgs["timeout"])
	if err != nil {
		return fmt.Errorf("invalid wait duration %s: %v", c.StringArgs["timeout"], err)
	}

	scheme := "tcp"
	if c.BoolArgs["udp"] {
		scheme = "udp"
	}

	test := ron.ConnTest{
		Endpoint: fmt.Sprintf("%s://%s:%s", scheme, c.StringArgs["ip"], c.StringArgs["port"]),
		Wait:     wait,
	}

	if packet := c.StringArgs["base64"]; len(packet) > 0 {
		var err error

		test.Packet, err = base64.StdEncoding.DecodeString(packet)
		if err != nil {
			return fmt.Errorf("unable to decode base64 packet string: %v", err)
		}
	}

	cmd := &ron.Command{ConnTest: &test}

	return ns.ccPost(c, cmd, resp)
}

// cliCCMount needs to collect mounts from both the local ccMounts for the
// namespace and across the cluster.
func cliCCMount(c *minicli.Command, respChan chan<- minicli.Responses) {
	ns := resolveNamespace(c)

	// makeResponse creates a response from the namespace's ccMounts
	makeResponse := func() *minicli.Response {
		resp := &minicli.Response{Host: hostname}

		resp.Header = []string{"name", "uuid", "addr", "path"}

		for uuid, mnt := range ns.ccMounts {
			resp.Tabular = append(resp.Tabular, []string{
				mnt.Name,
				uuid,
				mnt.Addr,
				mnt.Path,
			})
		}

		return resp
	}

	// local behavior, see cli.go
	if c.Source != "" {
		respChan <- minicli.Responses{makeResponse()}
		return
	}

	var res minicli.Responses

	for resps := range runCommands(namespaceCommands(ns, c)...) {
		for _, resp := range resps {
			res = append(res, resp)
		}
	}

	// if local node is not in namespace, append local response too
	if !ns.Hosts[hostname] {
		res = append(res, makeResponse())
	}

	respChan <- res

	return
}

// ccMountMsize is the 9p message size for cc mounts. The kernel client
// allocates a contiguous buffer of this size per request, so it is kept small
// enough that the allocation cannot fail when host memory is fragmented.
const ccMountMsize = 32768

func ccMountOpts(port int) string {
	return fmt.Sprintf("trans=tcp,port=%v,version=9p2000,msize=%v", port, ccMountMsize)
}

func cliCCMountUUID(c *minicli.Command, respChan chan<- minicli.Responses) {
	ns := resolveNamespace(c)

	resp := &minicli.Response{Host: hostname}

	id := c.StringArgs["uuid"]
	path := c.StringArgs["path"]

	if path == "" && c.Source == "" {
		// TODO: we could generate a sane default
		resp.Error = "must provide a mount path"

		respChan <- minicli.Responses{resp}
		return
	}

	if _, err := os.Stat(path); path != "" && os.IsNotExist(err) {
		resp.Error = "mount point does not exist"

		respChan <- minicli.Responses{resp}
		return
	}

	var vm VM

	// If we're doing the local behavior, only look at the local VMs.
	// Otherwise, look globally. See note in cli.go.
	if c.Source == "" {
		for _, vm2 := range globalVMs(ns) {
			if vm2.GetName() == id || vm2.GetUUID() == id {
				vm = vm2
				break
			}
		}
	} else {
		vm = ns.VMs.FindVM(id)
	}

	if vm == nil {
		resp.Error = vmNotFound(id).Error()

		respChan <- minicli.Responses{resp}
		return
	}

	// sanity check
	if c.Source != "" && vm.GetHost() != hostname {
		resp.Error = "holy heisenvm"

		respChan <- minicli.Responses{resp}
		return
	}

	if vm.GetHost() == hostname {
		// VM is running locally
		if mnt, ok := ns.ccMounts[vm.GetUUID()]; ok {
			resp.Error = fmt.Sprintf("already connected to %v", mnt.Addr)

			respChan <- minicli.Responses{resp}
			return
		}

		// Start UFS
		port, err := ns.ccServer.ListenUFS(vm.GetUUID())
		if err != nil {
			resp.Error = err.Error()

			respChan <- minicli.Responses{resp}
			return
		}

		log.Debug("ufs for %v started on %v", vm.GetUUID(), port)

		mnt := ccMount{
			Name: vm.GetName(),
			Addr: fmt.Sprintf("%v:%v", vm.GetHost(), port),
			Path: path,
		}

		if path == "" {
			ns.ccMounts[vm.GetUUID()] = mnt

			resp.Response = strconv.Itoa(port)

			respChan <- minicli.Responses{resp}
			return
		}

		log.Info("mount for %v from :%v to %v", vm.GetUUID(), port, path)

		// do the mount
		opts := ccMountOpts(port)

		if err := syscall.Mount("127.0.0.1", path, "9p", 0, opts); err != nil {
			if err := ns.ccServer.DisconnectUFS(vm.GetUUID()); err != nil {
				// zombie UFS
				log.Error("unable to disconnect ufs for %v: %v", vm.GetUUID(), err)
			}
			resp.Error = err.Error()

			respChan <- minicli.Responses{resp}
			return
		}

		ns.ccMounts[vm.GetUUID()] = mnt

		respChan <- minicli.Responses{resp}
		return
	}

	if mnt, ok := ns.ccMounts[vm.GetUUID()]; ok {
		resp.Error = fmt.Sprintf("already connected to %v", mnt.Addr)

		respChan <- minicli.Responses{resp}
		return
	}

	// VM is running on a remote host
	cmd := minicli.MustCompilef("namespace %v cc mount %v", ns.Name, vm.GetUUID())
	cmd.SetSource(ns.Name)
	cmd.SetRecord(false)

	respChan2, err := meshageSend(cmd, vm.GetHost())
	if err != nil {
		resp.Error = err.Error()

		respChan <- minicli.Responses{resp}
		return
	}

	var port int

	for resps := range respChan2 {
		for _, resp := range resps {
			// error from previous response... there should only be one
			if err != nil {
				continue
			}

			if resp.Error != "" {
				err = errors.New(resp.Error)
			} else {
				port, err = strconv.Atoi(resp.Response)
			}
		}
	}

	if err != nil {
		resp.Error = err.Error()
	} else if port == 0 {
		resp.Error = "unable to find UFS port"
	} else {
		log.Info("remote mount for %v from %v:%v to %v", vm.GetUUID(), vm.GetHost(), port, path)

		addr, err := net.ResolveIPAddr("ip", vm.GetHost())
		if err != nil {
			resp.Error = err.Error()

			respChan <- minicli.Responses{resp}
			return
		}

		log.Info("resolved host %v to %v", vm.GetHost(), addr)

		// do the (remote) mount
		opts := ccMountOpts(port)

		if err := syscall.Mount(addr.IP.String(), path, "9p", 0, opts); err != nil {
			resp.Error = err.Error()
		} else {
			ns.ccMounts[vm.GetUUID()] = ccMount{
				Name: vm.GetName(),
				Addr: fmt.Sprintf("%v:%v", vm.GetHost(), port),
				Path: path,
			}
		}
	}

	respChan <- minicli.Responses{resp}
	return
}

func cliCCClear(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	// local behavior, see cli.go
	if c.Source != "" {
		for what := range ccCliSubHandlers {
			// We only want to clear something if it was specified on the
			// command line or if we're clearing everything (nothing was
			// specified).
			if c.BoolArgs[what] || len(c.BoolArgs) == 0 {
				log.Debug("clearing %v in namespace `%v`", what, ns.Name)

				switch what {
				case "filter":
					ns.ccFilters.set(c.Session, ccFilter{})
				case "commands":
					ns.ccServer.ClearCommands()
				case "responses":
					ns.ccServer.ClearResponses()
				case "prefix":
					ns.ccPrefix.set("")
				}
			}
		}

		if len(c.BoolArgs) == 0 {
			// clear mounts too (not a sub handler)
			if err := ns.clearCCMount(""); err != nil {
				return err
			}
		}

		return nil
	}

	// The filter of a session is kept on this host only. The hosts clear
	// their shared filter when they get the command.
	switch {
	case c.BoolArgs["filter"]:
		// From now on the session reaches every client, whatever filter
		// other sessions set.
		ns.ccFilters.set(c.Session, ccFilter{})
	case len(c.BoolArgs) == 0:
		// "clear cc" puts the session back as it was at first: it uses the
		// shared filter.
		ns.ccFilters.drop(c.Session)
	}

	// local clean up
	if len(c.BoolArgs) == 0 {
		// clear mounts too (not a sub handler)
		if err := ns.clearCCMount(""); err != nil {
			return err
		}
	}

	// fan out behavior
	return consume(runCommands(namespaceCommands(ns, c)...))
}

func cliCCClearMount(c *minicli.Command, respChan chan<- minicli.Responses) {
	ns := resolveNamespace(c)

	resp := &minicli.Response{Host: hostname}

	id := c.StringArgs["uuid"]

	if err := ns.clearCCMount(id); err != nil {
		resp.Error = err.Error()

		respChan <- minicli.Responses{resp}
		return
	}

	if c.Source == "" {
		err := consume(runCommands(namespaceCommands(ns, c)...))
		if err != nil {
			resp.Error = err.Error()
		}
	}

	respChan <- minicli.Responses{resp}
	return
}
