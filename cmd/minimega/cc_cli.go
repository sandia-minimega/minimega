// Copyright 2015-2023 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"encoding/base64"
	"encoding/gob"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/iomeshage"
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

// matches reports whether s, the argument of "clear cc mount", selects the
// mount of the VM with the UUID. An empty s selects each mount.
func (m ccMount) matches(uuid, s string) bool {
	return s == "" || s == uuid || s == m.Name || s == m.Path
}

// ccStart is a "cc mount" that still runs.
type ccStart struct {
	// ccMount is the record that the mount gets. Its Addr has only the host.
	ccMount

	serves  bool // a clear can end the UFS session, protected by ccMu
	stopped bool // a clear ends the mount, protected by ccMu

	done chan struct{} // closed when the command has ended
}

// errCCMountStopped is the error of a "cc mount" that a clear ended.
var errCCMountStopped = errors.New("a clear ended the mount before it was ready")

func init() {
	// for serializing Data across the mesh
	gob.Register([]ron.Command{})
	gob.Register([]ron.ClientInfo{})
	gob.Register([]ron.ClientResponse{})
	gob.Register(map[string][]string{})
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
command. A new command deletes the old responses with its ID, such as those from
before "clear cc commands".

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

Without a value, the filter matches the VMs that have the tag, whatever its
value is:

	cc filter tag=foo

If users wish, they may drop the tag= prefix and key=value pairs will be
treated as tags:

	cc filter foo=bar

Users can also filter by any column in "vm info" using a similar syntax:

	cc filter name=server
	cc filter vlan=DMZ

"vm info" columns take precedence over tags when both define the same key. This
does not apply to "tag=<key>" without a value, which looks only at the tags.

"cc mount" allows direct access to a guest's filesystem over the command and
control connection. When given a VM uuid or name and a path, the VM's
filesystem is mounted to the local machine at the provided path. "cc mount"
without arguments displays the existing mounts. Users can use "clear cc mount"
to unmount the filesystem of one or all VMs. This should be done before killing
or stopping the VM ("clear namespace <name>" will handle this automatically).
"clear cc mount" also ends a "cc mount" that still runs, for example because the
guest does not answer.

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

For more documentation, see the article "Command and Control API Tutorial".`,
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
// selects for each command. The broadcast wrapper is cliCCBroadcast.
func wrapCCCLI(fn wrappedCLIFunc) minicli.CLIFunc {
	broadcast := minicli.CLIFunc(cliCCBroadcast)
	vmTarget := wrapVMTargetCLI(fn)
	rtunnel := wrapCCRTunnelCLI(fn)

	return func(c *minicli.Command, respChan chan<- minicli.Responses) {
		ccCLIWrapper(c, broadcast, vmTarget, rtunnel)(c, respChan)
	}
}

// ccCLIWrapper returns rtunnel for "cc rtunnel", vmTarget for a cc subcommand
// with a VM name or UUID, and broadcast for the other cc subcommands. vmTarget
// ignores the "vm not found" errors from the hosts that do not run the VM.
func ccCLIWrapper(c *minicli.Command, broadcast, vmTarget, rtunnel minicli.CLIFunc) minicli.CLIFunc {
	if c.BoolArgs["rtunnel"] && !c.BoolArgs["list"] {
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

	return requireHosts(func(c *minicli.Command, respChan chan<- minicli.Responses) {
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
	})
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
	if ccPosts(c) {
		requireHosts(wrapBroadcastCLI(cliCC))(c, respChan)
		return
	}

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

// ccPosts reports whether the cc command c posts a command to the clients.
func ccPosts(c *minicli.Command) bool {
	if c.BoolArgs["process"] {
		return !c.BoolArgs["list"]
	}

	for _, k := range []string{"send", "recv", "exec", "exec-once", "background", "background-once", "log", "test-conn"} {
		if c.BoolArgs[k] {
			return true
		}
	}

	return false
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
			if v == Wildcard && errors.Is(err, ron.ErrNoTunnel) {
				continue
			} else if err != nil {
				return err
			}

			var ids []int
			for id := range forwards {
				ids = append(ids, id)
			}

			sort.Ints(ids)

			for _, id := range ids {
				// source:host:destination, where an IPv6 host has colons too
				src, dst, _ := strings.Cut(forwards[id], ":")
				i := strings.LastIndex(dst, ":")

				resp.Tabular = append(resp.Tabular, []string{
					name,
					strconv.Itoa(id),
					src,
					dst[:i],
					dst[i+1:],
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

		vms[vm.GetName()] = vm.GetUUID()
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

	return ns.ccServer.Reverse(ns.getCCFilter(), src, c.StringArgs["host"], dst)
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
	data := []ron.ClientResponse{}
	var match bool
	var noResponses error // of the first command, when no command has a response

	commands := ns.ccServer.GetCommands()
	for _, id := range slices.Sorted(maps.Keys(commands)) {
		if commands[id].Prefix != s {
			continue
		}

		r, err := ns.ccServer.GetResponse(id, raw)
		if errors.Is(err, ron.ErrNoResponses) {
			if noResponses == nil {
				noResponses = err
			}
			continue
		} else if err != nil {
			return err
		}

		d, err := ns.ccServer.GetClientResponses(&id)
		if err != nil {
			return err
		}

		resp.Response += r + "\n"
		data = append(data, d...)

		match = true
	}

	if !match {
		if noResponses != nil {
			return noResponses
		}
		return fmt.Errorf("no such prefix: `%v`", s)
	}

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
	lookup := ns.VMs.FindVM(vm)
	if lookup != nil {
		vm = lookup.GetUUID()
	}

	code, err := ns.ccServer.GetExitCode(id, vm)
	if lookup == nil && errors.Is(err, ron.ErrUnknownClient) {
		// not on this host, see ccCLIWrapper
		return vmNotFound(vm)
	} else if err != nil {
		return fmt.Errorf("unable to get exit code: %w", err)
	}

	resp.Response = strconv.Itoa(code)
	return nil
}

// prefix
func cliCCPrefix(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	if prefix, ok := c.StringArgs["prefix"]; ok {
		ns.setCCPrefix(prefix)
		return nil
	}

	resp.Response = ns.getCCPrefix()
	return nil
}

// parseCCFilter returns the filter that args, the id=value pairs of "cc filter",
// give.
func parseCCFilter(args []string) (*ron.Filter, error) {
	filter := &ron.Filter{}
	// anyVal is true for a filter that has no value for the key
	setTag := func(key, val string, anyVal bool) error {
		if _, ok := filter.Tags[key]; ok && filter.HasTags[key] != anyVal {
			// a guest can set the tag, so it must not replace the value
			return fmt.Errorf("filter has tag=%v and also a value for %v", key, key)
		}
		if filter.Tags == nil {
			filter.Tags = make(map[string]string)
		}
		filter.Tags[key] = val
		if anyVal {
			if filter.HasTags == nil {
				filter.HasTags = make(map[string]bool)
			}
			filter.HasTags[key] = true
		}
		return nil
	}

	for _, v := range args {
		parts := strings.SplitN(v, "=", 2)
		if len(parts) != 2 {
			return nil, fmt.Errorf("malformed id=value pair: %v", v)
		}

		switch strings.ToLower(parts[0]) {
		case "uuid":
			filter.UUID = strings.ToLower(parts[1])
		case "hostname":
			filter.Hostname = parts[1]
		case "arch":
			filter.Arch = parts[1]
		case "os":
			filter.OS = parts[1]
		case "ip":
			filter.IP = parts[1]

			// the two forms that ron compares with the IPs of a client
			_, _, err := net.ParseCIDR(filter.IP)
			if filter.IP != "" && err != nil && net.ParseIP(filter.IP) == nil {
				return nil, fmt.Errorf("invalid IP or CIDR: `%v`", filter.IP)
			}
		case "mac":
			filter.MAC = parts[1]
		case "tag":
			// Explicit filter on a tag: `tag=foo=bar`, `tag=foo:bar`, or
			// `tag=foo` for each value. `=` takes precedence.
			key, val, ok := strings.Cut(parts[1], "=")
			if !ok {
				key, val, ok = strings.Cut(parts[1], ":")
			}
			if err := setTag(key, val, !ok); err != nil {
				return nil, err
			}
		default:
			// Implicit filter on a tag or `vm info` field
			if err := setTag(parts[0], parts[1], false); err != nil {
				return nil, err
			}
		}
	}

	return filter, nil
}

// filter
func cliCCFilter(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	if args := c.ListArgs["filter"]; len(args) > 0 {
		filter, err := parseCCFilter(args)
		if err != nil {
			return err
		}

		ns.setCCFilter(filter)
		return nil
	}

	// Summary of current filter
	if filter := ns.getCCFilter(); filter != nil {
		resp.Header = []string{"uuid", "hostname", "arch", "os", "ip", "mac", "tags"}
		row := []string{
			filter.UUID,
			filter.Hostname,
			filter.Arch,
			filter.OS,
			fmt.Sprintf("%v", filter.IP),
			fmt.Sprintf("%v", filter.MAC),
		}

		// encode the tags using JSON
		tags, err := json.Marshal(filter.Tags)
		if err != nil {
			log.Warn("Unable to json marshal tags: %v", err)
		} else if filter.Tags == nil {
			tags = []byte("{}")
		}
		row = append(row, string(tags))

		resp.Tabular = append(resp.Tabular, row)
	}

	return nil
}

// ccSendFetch is a variable so that tests can replace the mesh.
var ccSendFetch = iomHelper

// send
func cliCCFileSend(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	files := make([]string, len(c.ListArgs["file"]))

	// Ensure each file to be sent to the VM is present locally before sending.
	for i, file := range c.ListArgs["file"] {
		original := file

		// Strip base path from the file if it's present since the base path gets
		// prepended to the relative path somewhere along the way.
		if rel, err := filepath.Rel(*f_iomBase, file); err == nil && filepath.IsLocal(rel) {
			file = rel
		}

		get := func(file string) error {
			_, err := ccSendFetch(file, c.Source)
			return err
		}

		file, err := fetchCCSendFile(ns.Name, file, get)
		if err != nil {
			return fmt.Errorf("unable to get file %s via the mesh: %w", original, err)
		}

		files[i] = file
	}

	cmd, err := ns.ccServer.NewFilesSendCommand(files)
	if err != nil {
		return err
	}

	resp.Data = ns.NewCommand(cmd)
	return nil
}

// fetchCCSendFile uses get to fetch a file for "cc send". When that fails, it
// tries the folder of the namespace. It returns the name that it fetched.
func fetchCCSendFile(namespace, file string, get func(string) error) (string, error) {
	err := get(file)
	if err == nil {
		return file, nil
	}

	// There's no namespace directory created for the default namespace.
	if namespace == DefaultNamespace {
		return "", err
	}

	// Try again, but this time with the namespace directory prepended.
	nsFile := filepath.Join(namespace, file)
	err2 := get(nsFile)
	if err2 == nil {
		return nsFile, nil
	}

	// ErrNotFound can also be about one file of a folder, so compare the text
	if err.Error() == fmt.Sprintf("get %v: %v", filepath.Clean(file), iomeshage.ErrNotFound) {
		return "", err2
	}

	return "", errors.Join(err, err2)
}

// recv
func cliCCFileRecv(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	cmd := &ron.Command{}

	// Add new files to receive
	for _, file := range c.ListArgs["file"] {
		cmd.FilesRecv = append(cmd.FilesRecv, file)
	}

	resp.Data = ns.NewCommand(cmd)
	return nil
}

// background (just exec with background==true)
func cliCCBackground(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	cmd, err := ccCommandPreProcess(c.ListArgs["command"])
	if err != nil {
		return err
	}

	cmd.Background = true

	resp.Data = ns.NewCommand(cmd)
	return nil
}

// background-once (just exec with background==true)
func cliCCBackgroundOnce(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	cmd, err := ccCommandPreProcess(c.ListArgs["command"])
	if err != nil {
		return err
	}

	cmd.Once = true
	cmd.Background = true

	resp.Data = ns.NewCommand(cmd)
	return nil
}

func cliCCProcessKill(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	// kill all processes
	if c.StringArgs["pid"] == Wildcard {
		cmd := &ron.Command{PID: -1}
		resp.Data = ns.NewCommand(cmd)

		return nil
	}

	// kill single process
	pid, err := strconv.Atoi(c.StringArgs["pid"])
	if err != nil || pid == 0 || pid < -1 {
		return fmt.Errorf("invalid PID: `%v`", c.StringArgs["pid"])
	}

	cmd := &ron.Command{PID: pid}
	resp.Data = ns.NewCommand(cmd)

	return nil
}

func cliCCProcessKillAll(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	if c.StringArgs["name"] == "" {
		return errors.New("empty process name")
	}

	cmd := &ron.Command{
		KillAll: c.StringArgs["name"],
	}

	resp.Data = ns.NewCommand(cmd)
	return nil
}

// exec
func cliCCExec(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	cmd, err := ccCommandPreProcess(c.ListArgs["command"])
	if err != nil {
		return err
	}

	resp.Data = ns.NewCommand(cmd)
	return nil
}

// exec-once
func cliCCExecOnce(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	cmd, err := ccCommandPreProcess(c.ListArgs["command"])
	if err != nil {
		return err
	}

	cmd.Once = true

	resp.Data = ns.NewCommand(cmd)
	return nil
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

	resp.Data = ns.NewCommand(cmd)
	return nil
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
			return clearCCResponses(ns)
		} else if v, err := strconv.Atoi(s); err == nil {
			return ns.ccServer.DeleteResponse(v)
		}

		return ns.ccServer.DeleteResponses(s)
	}

	return unreachable()
}

// clearCCResponses deletes the responses. A response that arrives during the
// delete can stay, so a folder that is not empty is not an error.
func clearCCResponses(ns *Namespace) error {
	if err := ns.ccServer.ClearResponses(); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}

	return nil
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

	host := c.StringArgs["ip"]
	if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
		host = "[" + host + "]" // an IPv6 address
	}

	test := ron.ConnTest{
		Endpoint: fmt.Sprintf("%s://%s:%s", scheme, host, c.StringArgs["port"]),
		Wait:     wait,
	}

	if packet := c.StringArgs["base64"]; len(packet) > 0 {
		var err error

		test.Packet, err = base64.StdEncoding.DecodeString(packet)
		if err != nil {
			return fmt.Errorf("unable to decode base64 packet string: %v", err)
		}
	}

	// the client waits for an answer, which it does not get with no packet
	if scheme == "udp" && len(test.Packet) == 0 {
		return errors.New("a udp test needs a base64 udp packet")
	}

	cmd := &ron.Command{ConnTest: &test}

	resp.Data = ns.NewCommand(cmd)
	return nil
}

// cliCCMount needs to collect mounts from both the local ccMounts for the
// namespace and across the cluster.
func cliCCMount(c *minicli.Command, respChan chan<- minicli.Responses) {
	ns := resolveNamespace(c)

	// makeResponse creates a response from the namespace's ccMounts
	makeResponse := func() *minicli.Response {
		resp := &minicli.Response{Host: hostname}

		resp.Header = []string{"name", "uuid", "addr", "path"}

		for uuid, mnt := range ns.listCCMounts() {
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
	if !ns.hostSet()[hostname] {
		res = append(res, makeResponse())
	}

	respChan <- res

	return
}

// ccMountMsize is the 9p message size for cc mounts. The kernel client
// allocates a contiguous buffer of this size per request, so it is kept small
// enough that the allocation cannot fail when host memory is fragmented.
const ccMountMsize = 32768

// The parts of "cc mount" that need a kernel or a peer are variables so that
// tests can replace them.
var (
	ccMountSyscall = syscall.Mount
	ccMountSend    = meshageSend
)

func ccMountOpts(port int) string {
	return fmt.Sprintf("trans=tcp,port=%v,version=9p2000,msize=%v", port, ccMountMsize)
}

// ccMountEndLimit is how long "clear namespace" waits for the mesh, and for a host
// to end a UFS session. The host can need 30 s for a guest that does not read.
// Tests make it shorter.
var ccMountEndLimit = time.Minute

// ccMountCommand returns the command that makes the host of the VM with the UUID
// serve the files of the VM.
func ccMountCommand(ns *Namespace, uuid string) *minicli.Command {
	cmd := minicli.MustCompilef("namespace %v cc mount %v", ns.Name, quoteArg(uuid))
	cmd.SetSource(ns.Name)
	cmd.SetRecord(false)

	return cmd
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

	if err := mountCC(ns, vm, path, resp); err != nil {
		resp.Error = err.Error()
	}

	respChan <- minicli.Responses{resp}
}

// mountCC mounts the filesystem of vm at path. Without a path, it only starts
// the UFS session and writes its port to resp.
func mountCC(ns *Namespace, vm VM, path string, resp *minicli.Response) error {
	uuid := vm.GetUUID()

	start, err := ns.startCCMount(uuid, ccMount{Name: vm.GetName(), Addr: vm.GetHost(), Path: path})
	if err != nil {
		return err
	}
	defer ns.endCCStart(uuid, start)

	if vm.GetHost() != hostname {
		return mountRemoteCC(ns, uuid, start)
	}

	// Start UFS
	port, err := ns.ccServer.ListenUFS(uuid)
	if err != nil {
		return err
	}

	log.Debug("ufs for %v started on %v", uuid, port)

	err = ns.finishCCMount(uuid, start, "127.0.0.1", port, func() { ns.endUFS(uuid) })
	if err == nil && path == "" {
		resp.Response = strconv.Itoa(port)
	}

	return err
}

// mountRemoteCC does the mount of start for a VM that runs on a different host.
func mountRemoteCC(ns *Namespace, uuid string, start *ccStart) error {
	host := start.Addr

	respChan, err := ccMountSend(ccMountCommand(ns, uuid), host)
	if err != nil {
		return err
	}

	var port int

	for resps := range respChan {
		for _, resp := range resps {
			// error from previous response... there should only be one
			if err != nil {
				continue
			}

			if resp.Error == "timed out" {
				// from meshageSend, which does not stop the command on the host
				err = fmt.Errorf("timed out: %v can still start the session, run `clear cc mount %v` to end it", host, quoteArg(start.Name))
			} else if resp.Error != "" {
				err = errors.New(resp.Error)
			} else {
				port, err = strconv.Atoi(resp.Response)
			}
		}
	}

	if err != nil {
		return err
	} else if port == 0 {
		return errors.New("unable to find UFS port")
	}

	// the host of the VM has the session, and refuses the next mount
	disconnect := func() {
		cmds := namespaceHostCommands(ns, []string{host}, minicli.MustCompile("clear cc mount "+quoteArg(uuid)))
		if err := consume(runCommands(cmds...)); err != nil {
			log.Error("unable to disconnect ufs for %v on %v: %v", uuid, host, err)
		}
	}

	addr, err := net.ResolveIPAddr("ip", host)
	if err != nil {
		disconnect()
		return err
	}

	log.Info("resolved host %v to %v", host, addr)

	// do the (remote) mount
	return ns.finishCCMount(uuid, start, addr.IP.String(), port, disconnect)
}

// endUFS ends the UFS session of the VM with the UUID, if there is one.
func (ns *Namespace) endUFS(uuid string) {
	if err := ns.ccServer.DisconnectUFS(uuid); err != nil {
		// the client left, or another command ended the session
		log.Debug("no ufs session for %v: %v", uuid, err)
	}
}

// finishCCMount mounts the files that the UFS session at addr and port serves,
// if start has a path, and adds the record. After an error or a clear, it calls
// disconnect, which ends the session, and leaves no mount. No lock is held during
// the mount: the guest may never answer it.
func (ns *Namespace) finishCCMount(uuid string, start *ccStart, addr string, port int, disconnect func()) error {
	var err error
	var mounted bool

	if start.Path != "" && ns.serveCCMount(start) {
		log.Info("mount for %v from %v:%v to %v", uuid, start.Addr, port, start.Path)

		err = ccMountSyscall(addr, start.Path, "9p", 0, ccMountOpts(port))
		mounted = err == nil
	}

	if err = ns.addCCMount(uuid, start, port, err); err == nil {
		return nil
	}

	disconnect()
	if mounted {
		detachCCMount(start.Path)
	}

	return err
}

// getCCFilter returns the filter for new commands. A filter does not change
// after setCCFilter stores it.
func (ns *Namespace) getCCFilter() *ron.Filter {
	ns.ccMu.Lock()
	defer ns.ccMu.Unlock()

	return ns.ccFilter
}

func (ns *Namespace) setCCFilter(f *ron.Filter) {
	ns.ccMu.Lock()
	defer ns.ccMu.Unlock()

	ns.ccFilter = f
}

// getCCPrefix returns the prefix for new commands.
func (ns *Namespace) getCCPrefix() string {
	ns.ccMu.Lock()
	defer ns.ccMu.Unlock()

	return ns.ccPrefix
}

func (ns *Namespace) setCCPrefix(prefix string) {
	ns.ccMu.Lock()
	defer ns.ccMu.Unlock()

	ns.ccPrefix = prefix
}

// listCCMounts returns a copy of the mounts.
func (ns *Namespace) listCCMounts() map[string]ccMount {
	ns.ccMu.Lock()
	defer ns.ccMu.Unlock()

	// the race detector does not see a read in maps.Clone
	mounts := make(map[string]ccMount, len(ns.ccMounts))
	maps.Copy(mounts, ns.ccMounts)

	return mounts
}

// listCCSessions is listCCMounts with the mounts that still start. It has the
// ones that a clear ends only if stopped is true: the host of the VM can have
// missed that clear.
func (ns *Namespace) listCCSessions(stopped bool) map[string]ccMount {
	ns.ccMu.Lock()
	defer ns.ccMu.Unlock()

	// one lock for both, because addCCMount moves a mount between them
	mounts := make(map[string]ccMount, len(ns.ccMounts)+len(ns.ccStarts))
	maps.Copy(mounts, ns.ccMounts)
	for uuid, start := range ns.ccStarts {
		if stopped || !start.stopped {
			mounts[uuid] = start.ccMount
		}
	}

	return mounts
}

// addCCMount adds the record of start, whose mount ended with err. It returns the
// error of the command. After it, a clear works on the record and not on start.
func (ns *Namespace) addCCMount(uuid string, start *ccStart, port int, err error) error {
	ns.ccMu.Lock()
	defer ns.ccMu.Unlock()

	delete(ns.ccStarts, uuid)
	if start.stopped {
		return errCCMountStopped
	} else if err != nil {
		return err
	}

	mnt := start.ccMount
	mnt.Addr = fmt.Sprintf("%v:%v", start.Addr, port)
	ns.ccMounts[uuid] = mnt

	return nil
}

func (ns *Namespace) delCCMount(uuid string) {
	ns.ccMu.Lock()
	defer ns.ccMu.Unlock()

	delete(ns.ccMounts, uuid)
}

// startCCMount lets one "cc mount" at a time work on the VM with the UUID, and
// none during a clear. mnt is the record to be, with only the host in Addr. Call
// endCCStart after it, before the response.
func (ns *Namespace) startCCMount(uuid string, mnt ccMount) (*ccStart, error) {
	ns.ccMu.Lock()
	defer ns.ccMu.Unlock()

	if mnt, ok := ns.ccMounts[uuid]; ok {
		return nil, fmt.Errorf("already connected to %v", mnt.Addr)
	}
	if ns.ccBusy[uuid] > 0 {
		return nil, fmt.Errorf("another command mounts or unmounts the filesystem of vm %v", uuid)
	}

	start := &ccStart{ccMount: mnt, done: make(chan struct{})}
	ns.ccBusy[uuid]++
	ns.ccStarts[uuid] = start

	return start, nil
}

// serveCCMount returns false if a clear ends the mount of start. Otherwise a
// later clear can end the UFS session if it is on this host. The clear of a
// session on another host goes to that host.
func (ns *Namespace) serveCCMount(start *ccStart) bool {
	ns.ccMu.Lock()
	defer ns.ccMu.Unlock()

	start.serves = start.Addr == hostname
	return !start.stopped
}

// markCCStarts marks each "cc mount" that s selects as stopped. It returns the
// ones whose UFS session the caller must end, with a claim for each that
// endCCMount ends. The others read the mark before or after their mount, and end
// their own session.
func (ns *Namespace) markCCStarts(s string) map[string]*ccStart {
	ns.ccMu.Lock()
	defer ns.ccMu.Unlock()

	res := map[string]*ccStart{}
	for uuid, start := range ns.ccStarts {
		if !start.matches(uuid, s) {
			continue
		}

		start.stopped = true
		if start.serves {
			ns.ccBusy[uuid]++
			res[uuid] = start
		}
	}

	return res
}

// endCCStart ends the claim of startCCMount.
func (ns *Namespace) endCCStart(uuid string, start *ccStart) {
	ns.ccMu.Lock()
	delete(ns.ccStarts, uuid)
	ns.ccMu.Unlock()

	ns.endCCMount(uuid)
	close(start.done)
}

// startCCUnmount returns false if mnt is no longer a mount of the VM with the
// UUID. Two clears can work on one mount. Call endCCMount after it.
func (ns *Namespace) startCCUnmount(uuid string, mnt ccMount) bool {
	ns.ccMu.Lock()
	defer ns.ccMu.Unlock()

	if ns.ccMounts[uuid] != mnt {
		return false
	}

	ns.ccBusy[uuid]++
	return true
}

// endCCMount ends the claim of startCCUnmount or markCCStarts.
func (ns *Namespace) endCCMount(uuid string) {
	ns.ccMu.Lock()
	defer ns.ccMu.Unlock()

	ns.ccBusy[uuid]--
	if ns.ccBusy[uuid] <= 0 {
		delete(ns.ccBusy, uuid)
	}
}

// ccMountsByPath returns the UUIDs of the VMs, by host, whose mount is gone after
// clearCCMount(id) when id is the path. The host of such a VM does not know the
// path, so it needs a clear with the UUID. mounts is listCCSessions(true) from
// before that call.
func (ns *Namespace) ccMountsByPath(id string, mounts map[string]ccMount) map[string][]string {
	res := map[string][]string{}
	left := ns.listCCSessions(false)
	for uuid, mnt := range mounts {
		host, _, _ := strings.Cut(mnt.Addr, ":")
		if _, ok := left[uuid]; ok || host == hostname || !mnt.matches(uuid, id) {
			continue
		}
		if !(ccMount{Name: mnt.Name}).matches(uuid, id) {
			res[host] = append(res[host], uuid)
		}
	}

	return res
}

// clearCCMountCommands creates the fan out of c after clearCCMount(id). mounts is
// listCCSessions(true) from before that call. The host of a VM whose mount failed
// to unmount must keep its connection, so instead of c it gets the commands in
// rest and a clear of each mount that is gone.
func clearCCMountCommands(ns *Namespace, c *minicli.Command, id string, mounts map[string]ccMount, rest ...string) []*minicli.Command {
	busy := map[string]bool{}
	gone := map[string][]string{}
	byPath := ns.ccMountsByPath(id, mounts)
	left := ns.listCCSessions(false)
	for uuid, mnt := range mounts {
		if !mnt.matches(uuid, id) {
			continue
		}

		host, _, _ := strings.Cut(mnt.Addr, ":")
		if _, ok := left[uuid]; !ok {
			gone[host] = append(gone[host], "clear cc mount "+quoteArg(uuid))
		} else if host != hostname {
			busy[host] = true
		}
	}

	var hosts []string
	var cmds []*minicli.Command
	for host := range ns.hostSet() {
		var lines []string
		if busy[host] {
			lines = slices.Concat(rest, gone[host])
		} else {
			hosts = append(hosts, host)
			if len(byPath[host]) > 0 {
				lines = gone[host]
			}
		}

		for _, line := range lines {
			cmds = append(cmds, namespaceHostCommands(ns, []string{host}, minicli.MustCompile(line))...)
		}
	}

	return append(namespaceHostCommands(ns, hosts, c), cmds...)
}

// endRemoteCCMounts ends the UFS session of each mount of a VM on another host,
// so that the unmount in Destroy cannot wait for the guest. A host that does not
// answer is not an error, because the mount goes away with the namespace.
//
// LOCK: The caller must not hold namespaceLock, because this waits for the hosts.
func (ns *Namespace) endRemoteCCMounts() {
	ns.ccMu.Lock()
	starts := slices.Collect(maps.Values(ns.ccStarts))
	ns.ccMu.Unlock()
	mounts := ns.listCCSessions(true)
	ns.stopCCStarts("")

	silent := map[string]bool{}
	for uuid, mnt := range mounts {
		host, _, _ := strings.Cut(mnt.Addr, ":")
		if host == hostname || silent[host] {
			continue
		}

		cmd := minicli.MustCompilef("namespace %q clear cc mount %v", ns.Name, quoteArg(uuid))
		cmd.SetSource(ns.Name)
		cmd.SetRecord(false)

		respChan, err := meshageSendWithin(cmd, host, ccMountEndLimit)
		if err == nil {
			err = consume(respChan)
		}
		if err != nil {
			log.Error("unable to end the cc mount of %v on %v: %v", mnt.Name, host, err)
			silent[host] = err.Error() == "timed out"
		}
		if errors.Is(err, errMeshageBusy) {
			return
		}
	}

	// The end of a start clears its session again. After the host cleared the
	// namespace, that would make the namespace there again.
	limit := time.After(ccMountEndLimit)
	for _, start := range starts {
		select {
		case <-start.done:
		case <-limit:
			return
		}
	}
}

func cliCCClear(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	// local behavior, see cli.go
	if c.Source != "" {
		var errs []error

		for what := range ccCliSubHandlers {
			// We only want to clear something if it was specified on the
			// command line or if we're clearing everything (nothing was
			// specified).
			if c.BoolArgs[what] || len(c.BoolArgs) == 0 {
				log.Debug("clearing %v in namespace `%v`", what, ns.Name)

				switch what {
				case "filter":
					ns.setCCFilter(nil)
				case "commands":
					ns.ccServer.ClearCommands()
				case "responses":
					if err := clearCCResponses(ns); err != nil {
						errs = append(errs, err)
					}
				case "prefix":
					ns.setCCPrefix("")
				}
			}
		}

		if len(c.BoolArgs) == 0 {
			// clear mounts too (not a sub handler)
			if err := ns.clearCCMount(""); err != nil {
				errs = append(errs, err)
			}
		}

		return errors.Join(errs...)
	}

	if len(c.BoolArgs) != 0 {
		return consume(runCommands(namespaceCommands(ns, c)...))
	}

	// local clean up, clear mounts too (not a sub handler)
	mounts := ns.listCCSessions(true)
	mountErr := ns.clearCCMount("")

	// fan out behavior, also after a failed unmount
	cmds := clearCCMountCommands(ns, c, "", mounts,
		"clear cc commands", "clear cc filter", "clear cc prefix", "clear cc responses")
	err := consume(runCommands(cmds...))
	if mountErr != nil {
		return mountErr
	}

	return err
}

func cliCCClearMount(c *minicli.Command, respChan chan<- minicli.Responses) {
	ns := resolveNamespace(c)

	resp := &minicli.Response{Host: hostname}

	id := c.StringArgs["uuid"]

	mounts := ns.listCCSessions(true)
	err := ns.clearCCMount(id)

	if c.Source != "" {
		// The host of the user sends the clears. A "mesh send" from here can end in
		// a deadlock: it needs meshageCommandLock, and other hosts wait for resp.
		if byPath := ns.ccMountsByPath(id, mounts); len(byPath) > 0 {
			resp.Data = byPath
		}
	} else {
		var clears []*minicli.Command

		cmds := clearCCMountCommands(ns, c, id, mounts)
		sent := map[string]bool{}
		for _, cmd := range cmds {
			sent[cmd.Original] = true
		}

		// the other hosts clear their mounts also after a failed unmount
		for resps := range runCommands(cmds...) {
			for _, resp := range resps {
				if resp.Error != "" && err == nil {
					err = errors.New(resp.Error)
				}

				byPath, _ := resp.Data.(map[string][]string)
				for host, uuids := range byPath {
					if _, ok := ns.hostSet()[host]; !ok {
						log.Error("%v gave mounts for %q, which is not in namespace %v", resp.Host, host, ns.Name)
						continue
					}

					for _, uuid := range uuids {
						// this host can report a mount that cmds has
						for _, cmd := range namespaceHostCommands(ns, []string{host}, minicli.MustCompile("clear cc mount "+quoteArg(uuid))) {
							if !sent[cmd.Original] {
								clears = append(clears, cmd)
							}
						}
					}
				}
			}
		}

		if err2 := consume(runCommands(clears...)); err == nil {
			err = err2
		}
	}

	if err != nil {
		resp.Error = err.Error()
	}

	respChan <- minicli.Responses{resp}
	return
}
