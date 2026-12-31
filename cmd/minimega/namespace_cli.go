// Copyright 2015-2023 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"math/rand"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/bridge"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
	"github.com/sandia-minimega/minimega/v2/pkg/ranges"
)

var namespaceCLIHandlers = []minicli.Handler{
	{ // namespace
		HelpShort: "display or change namespace",
		HelpLong: `
With no arguments, "namespace" prints summary info about namespaces:

- name   : name of the namespace
- vlans  : range of VLANs, empty if not set
- active : active or not

When a namespace is specified, it changes the active namespace or runs a single
command in the different namespace.`,
		Patterns: []string{
			"namespace [name]",
			"namespace <name> (command)",
		},
		Call: cliNamespace,
		Suggest: wrapSuggest(func(_ *Namespace, val, prefix string) []string {
			if val == "name" {
				return cliNamespaceSuggest(prefix, false)
			}
			return nil
		}),
	},
	{ // ns
		HelpShort: "tinker with active namespace",
		HelpLong: `
Display or modify the active namespace.

- hosts     : list hosts
- add-hosts : add comma-separated list of hosts to the namespace
- del-hosts : delete comma-separated list of hosts from the namespace
- load      : display or change host load is computed for scheduler, based on:
  - cpucommit : total CPU commit divided by number of CPUs (default)
  - netcommit : total NIC
  - memcommit : total memory commit divided by total memory
- queue     : display VM queue
- flush     : clear the VM queue
- queueing  : toggle VMs queueing when launching (default false)
- schedule  : run scheduler (same as "vm launch")
  - dry-run : determine VM placement and print out VM -> host assignments
  - dump    : print out VM -> host assignments (after dry-run)
  - mv      : manually edit VM placement in schedule (after dry-run)
  - status  : display scheduling status
- bridge    : create a bridge, defaults to GRE mesh between hosts
- del-bridge: destroy a bridge
- snapshot  : **DEPRECATED**: Use 'ns save'
- save      : Save all supported VMs in the namespace or print save progress
- run       : run a command on all nodes in the namespace

add-hosts starts the running namespace captures on the new hosts. del-hosts
stops them on the removed hosts. See "help capture pcap namespace".

flush and del-hosts also clear the VM -> host assignments of a dry-run.

Note: namespace save records Android VM configuration so Android VMs can be
relaunched, but it does not capture Android Emulator runtime state, AVD data
changes, guest IP addresses, guest policy routing, or guest firewall state.
`,
		Patterns: []string{
			"ns <hosts,>",
			"ns <add-hosts,> <hostname or range or all>",
			"ns <del-hosts,> <hostname or range or all>",
			"ns <load,>",
			"ns <load,> <cpucommit,>",
			"ns <load,> <netcommit,>",
			"ns <load,> <memcommit,>",
			"ns <queue,>",
			"ns <flush,>",
			"ns <queueing,> [true,false]",
			"ns <schedule,>",
			"ns <schedule,> <dry-run,>",
			"ns <schedule,> <dump,>",
			"ns <schedule,> <mv,> <vm target> <dst>",
			"ns <schedule,> <status,>",
			"ns <bridge,> <bridge> [vxlan,gre]",
			"ns <del-bridge,> <bridge>",
			"ns <snapshot,> [name]",
			"ns <save,> [name]",
			"ns <run,> (command)",
		},
		Call: cliNS,
		Suggest: wrapSuggest(func(_ *Namespace, val, prefix string) []string {
			if val == "hostname" {
				return cliHostnameSuggest(prefix, true, false, true)
			}
			return nil
		}),
	},
	{ // clear namespace
		HelpShort: "unset or delete namespace",
		HelpLong: `
Without an argument, "clear namespace" will reset the namespace to the default
namespace, minimega.

With an argument, "clear namespace <name>" will destroy the specified
namespace, cleaning up all state associated with it. You may use "all" to
destroy all namespaces. This command is broadcast to the cluster to clean up
any remote state as well.`,
		Patterns: []string{
			"clear namespace [name]",
		},
		Call: cliClearNamespace,
		Suggest: wrapSuggest(func(_ *Namespace, val, prefix string) []string {
			if val == "name" {
				return cliNamespaceSuggest(prefix, true)
			}
			return nil
		}),
	},
}

// Functions pointers to the various handlers for the subcommands
var nsCliHandlers = map[string]minicli.CLIFunc{
	"hosts":      wrapSimpleCLI(cliNamespaceHosts),
	"add-hosts":  wrapSimpleCLI(cliNamespaceAddHost),
	"del-hosts":  wrapSimpleCLI(cliNamespaceDelHost),
	"load":       wrapSimpleCLI(cliNamespaceLoad),
	"queue":      wrapSimpleCLI(cliNamespaceQueue),
	"queueing":   wrapSimpleCLI(cliNamespaceQueueing),
	"flush":      wrapSimpleCLI(cliNamespaceFlush),
	"schedule":   wrapSimpleCLI(cliNamespaceSchedule),
	"bridge":     wrapSimpleCLI(cliNamespaceBridge),
	"del-bridge": wrapSimpleCLI(cliNamespaceDelBridge),
	"snapshot":   cliNamespaceSave,
	"save":       cliNamespaceSave,
	"run":        cliNamespaceRun,
}

func cliNamespace(c *minicli.Command, respChan chan<- minicli.Responses) {
	resp := &minicli.Response{Host: hostname}

	if name, ok := c.StringArgs["name"]; ok {
		// check the name is sane
		if err := checkNamespaceName(name); err != nil {
			resp.Error = err.Error()
			respChan <- minicli.Responses{resp}
			return
		}

		// validates the name and creates the namespace if it is new
		GetOrCreateNamespace(name)

		if c.Subcommand != nil {
			// Tag the subcommand (rather than switching the active namespace
			// around it)
			c.Subcommand.SetNamespace(name)

			// we don't want to see both:
			// 		namespace foo vm info
			// 		vm info
			// in the logs (well, we would actually see them in reverse order
			// because the inner command runs first).
			c.Subcommand.Record = false
			if staysOutOfHistory(c.Subcommand) {
				c.Record = false
			}

			// Run the subcommand and forward the responses.
			forward(runCommands(c.Subcommand), respChan)
			return
		}

		// Setting namespace for future commands
		if err := SetNamespace(name); err != nil {
			resp.Error = err.Error()
		}
		respChan <- minicli.Responses{resp}
		return
	}

	resp.Header = []string{"namespace", "vlans", "active"}
	for _, info := range InfoNamespaces() {
		row := []string{
			info.Name,
			"",
			strconv.FormatBool(info.Active),
		}

		if info.MinVLAN != 0 || info.MaxVLAN != 0 {
			row[1] = fmt.Sprintf("%v-%v", info.MinVLAN, info.MaxVLAN)
		}

		resp.Tabular = append(resp.Tabular, row)
	}

	respChan <- minicli.Responses{resp}
}

func cliNS(c *minicli.Command, respChan chan<- minicli.Responses) {
	// Dispatcher for a sub handler
	for k, fn := range nsCliHandlers {
		if c.BoolArgs[k] {
			fn(c, respChan)
			return
		}
	}
}

func cliNamespaceHosts(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	resp.Response = ranges.UnsplitList(ns.hostSlice())
	return nil
}

// addHostsList returns the hosts that "ns add-hosts" adds for the given names:
// each listed host, plus all peers when the wildcard is one of the names.
func addHostsList(names []string, peers map[string]bool) ([]string, error) {
	var hosts []string
	var all bool

	// Test that the host is actually in the mesh. If it's not, we could
	// try to mesh dial it... Returning an error is simpler, for now.
	for _, host := range names {
		if host == Wildcard {
			all = true
			continue
		}

		// Resolve `localhost` to actual hostname
		if host == Localhost {
			host = hostname
		}

		// Otherwise, ensure that the peer is in the mesh
		if host != hostname && !peers[host] {
			return nil, fmt.Errorf("unknown host: `%v`", host)
		}

		hosts = append(hosts, host)
	}

	// Add all the peers if we saw a wildcard
	if all {
		hosts = slices.AppendSeq(hosts, maps.Keys(peers))
	}

	return hosts, nil
}

func cliNamespaceAddHost(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	hosts, err := ranges.SplitList(c.StringArgs["hostname"])
	if err != nil {
		return fmt.Errorf("invalid hosts -- %v", err)
	}

	peers := map[string]bool{}
	for _, peer := range meshageNode.BroadcastRecipients() {
		peers[peer] = true
	}

	hosts, err = addHostsList(hosts, peers)
	if err != nil {
		return err
	}

	ns.configLock.Lock()
	defer ns.configLock.Unlock()

	// copy the map: other commands read the current one
	next := maps.Clone(ns.hostSet())

	// After all have been checked, updated the namespace
	var added []string
	for _, host := range hosts {
		if !next[host] {
			added = append(added, host)
		}
		next[host] = true
	}
	ns.setHosts(next)

	err = nsCaptureAddHosts(ns, hosts)
	return errors.Join(err, ns.sendCCAutoUpdate(added))
}

// sendCCAutoUpdate sends the cc auto-update setting of the namespace to hosts
// that were added to it, when this node recorded a setting.
func (ns *Namespace) sendCCAutoUpdate(hosts []string) error {
	setting := ns.ccAutoUpdate.Load()
	if setting == ccAutoUpdateUnset || len(hosts) == 0 {
		return nil
	}

	cmd := minicli.MustCompilef("cc auto-update %v", setting == ccAutoUpdateTrue)
	if err := consume(runCommands(namespaceHostCommands(ns, hosts, cmd)...)); err != nil {
		return fmt.Errorf("unable to set cc auto-update on new hosts: %w", err)
	}

	return nil
}

func cliNamespaceDelHost(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	hosts, err := ranges.SplitList(c.StringArgs["hostname"])
	if err != nil {
		return fmt.Errorf("invalid hosts -- %v", err)
	}

	ns.configLock.Lock()
	defer ns.configLock.Unlock()

	next := maps.Clone(ns.hostSet())

	var removed []string
	for _, host := range hosts {
		if host == Wildcard {
			removed = slices.AppendSeq(removed, maps.Keys(next))
			next = map[string]bool{}
			break
		}

		// Resolve `localhost` to actual hostname
		if host == Localhost {
			host = hostname
		}

		delete(next, host)
		removed = append(removed, host)
	}
	if !maps.Equal(ns.hostSet(), next) {
		// the assignment can have VMs on the removed hosts
		ns.assignment = nil
	}
	ns.setHosts(next)

	nsCaptureDelHosts(ns.Name, removed)
	return nil
}

func cliNamespaceLoad(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	// check if we're updating the sort by func
	for k := range hostSortByFns {
		if c.BoolArgs[k] {
			ns.configLock.Lock()
			ns.HostSortBy = k
			ns.configLock.Unlock()
			return nil
		}
	}

	resp.Response = ns.loadBy()
	return nil
}

func cliNamespaceQueue(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	var buf bytes.Buffer

	for _, q := range ns.queued() {
		var names []string
		for _, n := range q.Names {
			if n != "" {
				names = append(names, n)
			}
		}

		fmt.Fprintf(&buf, "VMs: %v\n", len(q.Names))
		buf.WriteString("Names: ")
		buf.WriteString(ranges.UnsplitList(names))
		buf.WriteString("\n")
		buf.WriteString("VM Type: ")
		buf.WriteString(q.VMType.String())
		buf.WriteString("\n\n")
		buf.WriteString(q.VMConfig.String(ns.Name))
		buf.WriteString("\n\n")
	}

	resp.Response = buf.String()
	return nil
}

func cliNamespaceQueueing(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	if c.BoolArgs["true"] || c.BoolArgs["false"] {
		ns.configLock.Lock()
		ns.QueueVMs = c.BoolArgs["true"]
		ns.configLock.Unlock()

		if len(ns.queued()) > 0 {
			log.Warn("queueing behavior changed when VMs already queued")
		}
	} else {
		resp.Response = strconv.FormatBool(ns.queueing())
	}

	return nil
}

func cliNamespaceFlush(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	ns.configLock.Lock()
	defer ns.configLock.Unlock()

	ns.queue, ns.assignment = nil, nil
	return nil
}

func cliNamespaceSchedule(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	switch {
	case c.BoolArgs["dry-run"]:
		if err := ns.Schedule(true); err != nil {
			return err
		}

		fallthrough
	case c.BoolArgs["dump"]:
		ns.configLock.Lock()
		defer ns.configLock.Unlock()

		if ns.assignment == nil {
			return errors.New("must run dry-run first")
		}

		resp.Header = []string{"vm", "dst"}

		for k, vms := range ns.assignment {
			for _, vm := range vms {
				for _, v := range vm.Names {
					row := []string{v, k}

					resp.Tabular = append(resp.Tabular, row)
				}
			}
		}

		return nil
	case c.BoolArgs["mv"]:
		return ns.Reschedule(c.StringArgs["vm"], c.StringArgs["dst"])
	case c.BoolArgs["status"]:
		resp.Header = []string{
			"start", "end", "state", "launched", "failures", "total", "hosts",
		}

		for _, stats := range ns.scheduleStatus() {
			var end string
			if !stats.end.IsZero() {
				end = stats.end.Format(time.RFC822)
			}

			row := []string{
				stats.start.Format(time.RFC822),
				end,
				stats.state,
				strconv.Itoa(stats.launched),
				strconv.Itoa(stats.failures),
				strconv.Itoa(stats.total),
				strconv.Itoa(stats.hosts),
			}

			resp.Tabular = append(resp.Tabular, row)
		}

		return nil
	default:
		return ns.Schedule(false)
	}
}

func cliNamespaceBridge(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	b := c.StringArgs["bridge"]
	if b == "" {
		return errors.New("bridge name must not be empty string")
	}

	if len(ns.hostSet()) == 1 {
		return nil
	}

	tunnel := bridge.TunnelGRE
	if c.BoolArgs["vxlan"] {
		tunnel = bridge.TunnelVXLAN
	}

	// map from host to IP
	ips := map[string]string{}

	// create a copy that we can shuffle
	hosts := []string{}
	for host := range ns.hostSet() {
		hosts = append(hosts, host)

		res, err := net.LookupIP(host)
		if err != nil {
			return fmt.Errorf("failure looking up %v: %v", host, err)
		}
		// track whether we found a non-loopback IP address
		foundIP := false
		for _, element := range res {
			if !element.IsLoopback() {
				foundIP = true
				ips[host] = element.String()
				break
			}
		}
		if !foundIP {
			return errors.New("host has no non-loopback IP")
		}
	}

	cmds := []*minicli.Command{}

	// create a random key for these tunnels. VXLAN carries only 24 bits, and
	// Open vSwitch drops the packets of a longer key
	key := uint32(rand.Int31n(1<<24-1)) + 1

	quoted := forceQuoteArg(b)

	// compute targets for each host, pairwise for now
	for host, hosts := range mesh(hosts, true) {
		// enable rstp before creating any tunnels because loops are bad
		cmd := minicli.MustCompilef("mesh send %q bridge config %v rstp_enable=true", host, quoted)
		if host == hostname {
			cmd = minicli.MustCompilef("bridge config %v rstp_enable=true", quoted)
		}

		cmds = append(cmds, cmd)

		for _, host2 := range hosts {
			cmd := minicli.MustCompilef("mesh send %q bridge tunnel %v %v %v %v", host, tunnel, quoted, ips[host2], key)
			if host == hostname {
				cmd = minicli.MustCompilef("bridge tunnel %v %v %v %v", tunnel, quoted, ips[host2], key)
			}

			cmds = append(cmds, cmd)
		}
	}

	if err := consume(runCommands(cmds...)); err != nil {
		return err
	}

	// track bridge for later
	ns.configLock.Lock()
	defer ns.configLock.Unlock()

	ns.Bridges[b] = key

	return nil
}

func cliNamespaceDelBridge(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	b := c.StringArgs["bridge"]
	if b == "" {
		return errors.New("bridge name must not be empty string")
	}

	ns.configLock.Lock()
	_, ok := ns.Bridges[b]
	ns.configLock.Unlock()

	if !ok {
		return errors.New("bridge is not associated with namespace")
	}

	cmds := []*minicli.Command{}

	for host := range ns.hostSet() {
		cmd := minicli.MustCompilef("mesh send %q bridge destroy %v", host, forceQuoteArg(b))
		if host == hostname {
			cmd = minicli.MustCompilef("bridge destroy %v", forceQuoteArg(b))
		}

		cmds = append(cmds, cmd)
	}

	// a host without the bridge has nothing to destroy
	var err error
	for resps := range runCommands(cmds...) {
		for _, resp := range resps {
			if err == nil && resp.Error != "" && !strings.HasPrefix(resp.Error, "bridge not found: ") {
				err = errors.New(resp.Error)
			}
		}
	}
	if err != nil {
		return err
	}

	// stop tracking the bridge so clear namespace doesn't try to delete it again
	ns.configLock.Lock()
	defer ns.configLock.Unlock()

	delete(ns.Bridges, b)

	return nil
}

func cliNamespaceSave(c *minicli.Command, respChan chan<- minicli.Responses) {
	ns := resolveNamespace(c)

	resp := &minicli.Response{Host: hostname}

	if _, ok := c.StringArgs["name"]; !ok {
		cmd := minicli.MustCompile(".columns status vm save")

		var err error

		var total, completed int

		for resps := range runCommands(namespaceCommands(ns, cmd)...) {
			for _, resp := range resps {
				if resp.Error != "" {
					if err == nil {
						err = errors.New(resp.Error)
					}

					continue
				}

				for _, row := range resp.Tabular {
					if len(row) == 1 {
						if row[0] == "completed" {
							completed += 1
						}

						total += 1
					}
				}
			}
		}

		if err != nil {
			resp.Error = err.Error()
		} else {
			resp.Header = []string{"completed", "total"}
			resp.Tabular = append(resp.Tabular, []string{
				strconv.Itoa(completed),
				strconv.Itoa(total),
			})
		}

		respChan <- minicli.Responses{resp}
		return
	}

	// start new ns save
	var warnings []string
	if err := ns.Save(c.StringArgs["name"], func(s string) { warnings = append(warnings, s) }); err != nil {
		resp.Error = err.Error()
	}
	resp.Response = strings.Join(warnings, "\n")

	respChan <- minicli.Responses{resp}
}

func cliClearNamespace(c *minicli.Command, respChan chan<- minicli.Responses) {
	resp := &minicli.Response{Host: hostname}

	name := c.StringArgs["name"]
	if name == "" {
		// Going back to default namespace
		if err := SetNamespace(DefaultNamespace); err != nil {
			respChan <- errResp(err)
			return
		}

		respChan <- minicli.Responses{resp}
		return
	}

	// clean up any bridges that we created
	if c.Source == "" {
		var nss []*Namespace
		if name == Wildcard {
			nss = allNamespaces()
		} else {
			nss = append(nss, GetOrCreateNamespace(name))
		}

		cmds := []*minicli.Command{}

		for _, ns := range nss {
			ns.configLock.Lock()
			for b := range ns.Bridges {
				cmd := minicli.MustCompilef("namespace %q ns del-bridge %v", ns.Name, forceQuoteArg(b))
				cmds = append(cmds, cmd)
			}
			ns.configLock.Unlock()
		}

		if err := consume(runCommands(cmds...)); err != nil {
			respChan <- errResp(err)
			return
		}

		for _, ns := range nss {
			// Destroy refuses a namespace with a running scheduler: keep its mounts
			if !ns.schedulerRuns() {
				ns.endRemoteCCMounts(ccMountEndLimit)
			}
		}
	}

	// destroy the namespace locally first
	err := DestroyNamespace(name)
	if name == Wildcard {
		// a VM of a namespace that stays can use an alias that is gone now
		writeVLANState()
	}
	if err != nil {
		respChan <- errResp(err)
		return
	}

	// destroy the namespace on all remote hosts as well
	if c.Source == "" {
		// recompile and set source so that we don't try to broadcast again
		cmd := minicli.MustCompilef("%v", c.Original)
		cmd.Source = name

		respChan2, err := meshageSend(cmd, Wildcard)
		if err != nil {
			respChan <- errResp(err)
			return
		}

		res := minicli.Responses{resp}

		for resps := range respChan2 {
			for _, resp := range resps {
				// suppress warnings if we created and deleted the namespace
				// locally without actually running any commands to create the
				// namespace remotely.
				if strings.HasPrefix(resp.Error, "unknown namespace:") {
					resp.Error = ""
				}

				res = append(res, resp)
			}
		}

		respChan <- res
		return
	}

	respChan <- minicli.Responses{resp}
}

func cliNamespaceRun(c *minicli.Command, respChan chan<- minicli.Responses) {
	// HAX: prevent running as a subcommand
	if c.Source == SourceMeshage {
		err := fmt.Errorf("cannot run `%s` via meshage", c.Original)
		respChan <- errResp(err)
		return
	}

	// HAX: Make sure we don't run strange nested commands. We have to test for
	// these explicitly rather than allow the handlers to check because the
	// Source for the locally executed commands will be the current namespace
	// and not "Meshage".
	for _, forbidden := range []string{"read", "mesh send", "ns run", "vm launch"} {
		if hasCommand(c.Subcommand, forbidden) {
			err := fmt.Errorf("cannot run `%s` using `ns run`", c.Subcommand.Original)
			respChan <- errResp(err)
			return
		}
	}

	ns := resolveNamespace(c)

	res := minicli.Responses{}

	// see wrapBroadcastCLI
	for resps := range runCommands(namespaceCommands(ns, c.Subcommand)...) {
		for _, resp := range resps {
			res = append(res, resp)
		}
	}

	respChan <- res
}

// cliNamespaceSuggest suggests namespaces that have the given prefix. If wild
// is true, Wildcard is included in the list of suggestions.
func cliNamespaceSuggest(prefix string, wild bool) []string {
	res := []string{}

	if wild && strings.HasPrefix(Wildcard, prefix) {
		res = append(res, Wildcard)
	}

	for _, name := range ListNamespaces() {
		if strings.HasPrefix(name, prefix) {
			res = append(res, name)
		}
	}

	return res
}
