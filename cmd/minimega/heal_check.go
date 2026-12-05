package main

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/meshheal"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// healQueryTimeout bounds every mesh query of heal.
const healQueryTimeout = 10 * time.Second

// healCountEvery is the number of ticks between two reads of the VM count of
// all hosts. Hosts that just came back are read at every tick.
const healCountEvery = 6

// healQueryHandlers are the two read-only queries that heal sends over the
// mesh. They are not heal commands: they change nothing, and they must run
// when they come from meshage.
var healQueryHandlers = []minicli.Handler{
	{ // mesh healer
		HelpShort: "report if heal runs on this node",
		HelpLong: `
Report "on" when "mesh heal on" runs on this node, else "off". Heal sends this
query to the mesh before it starts, to find another healer.`,
		Patterns: []string{"mesh <healer,>"},
		Call: wrapSimpleCLI(func(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
			resp.Response = "off"
			if theHealer.isOn() {
				resp.Response = "on"
			}
			return nil
		}),
	},
	{ // mesh vmcount
		HelpShort: "report the number of VMs on this node",
		HelpLong: `
Report the number of live VMs on this node, in all namespaces. A live VM is
building, running or paused. Heal sends this query to a node that came back,
to see if its VMs are still there.`,
		Patterns: []string{"mesh <vmcount,>"},
		Call: wrapSimpleCLI(func(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
			n := 0
			for _, x := range allNamespaces() {
				n += x.VMs.countLive()
			}
			resp.Response = strconv.Itoa(n)
			return nil
		}),
	},
}

// countLive counts the VMs that build, run or pause. A QUIT or ERROR VM is
// left from before a crash, so a recovery that lost every VM must not look
// complete.
func (vms *VMs) countLive() int {
	vms.mu.Lock()
	defer vms.mu.Unlock()

	n := 0
	for _, vm := range vms.m {
		if vm.GetState()&(VM_BUILDING|VM_RUNNING|VM_PAUSED) != 0 {
			n++
		}
	}
	return n
}

// healSend sends a command over the mesh. Tests replace it.
var healSend = meshageSend

// healMeshQuery sends a command to hosts over the mesh and returns the
// response text of each host that answered without an error. It waits at most
// d, and that includes the wait for the lock of meshageSend: the send runs in
// a goroutine. After the time ends, the answers are read and dropped in the
// background, so the mesh send never blocks on an unread channel.
func healMeshQuery(query string, hosts []string, d time.Duration) (map[string]string, error) {
	cmd := minicli.MustCompile(query)
	cmd.SetSource(SourceMeshage)

	type sent struct {
		in  <-chan minicli.Responses
		err error
	}
	start := time.Now()
	send := healSend
	ch := make(chan sent)
	go func() {
		in, err := send(cmd, strings.Join(hosts, ","))
		ch <- sent{in, err}
	}()

	select {
	case s := <-ch:
		if s.err != nil {
			return nil, s.err
		}
		return healCollect(s.in, d-time.Since(start))
	case <-time.After(d):
		go func() {
			if s := <-ch; s.err == nil {
				for range s.in { // read and drop the late answers
				}
			}
		}()
		return nil, errors.New("no answer in time")
	}
}

// healCollect reads responses from in until it closes or d passes.
func healCollect(in <-chan minicli.Responses, d time.Duration) (map[string]string, error) {
	done := make(chan map[string]string, 1)
	go func() {
		out := map[string]string{}
		for rs := range in {
			for _, r := range rs {
				if r.Error == "" {
					out[r.Host] = r.Response
				}
			}
		}
		done <- out
	}()

	select {
	case out := <-done:
		return out, nil
	case <-time.After(d):
		return nil, errors.New("no answer in time")
	}
}

// isOn reports whether heal runs.
func (h *healer) isOn() bool {
	h.mu.Lock()
	defer h.mu.Unlock()

	return h.stop != nil
}

// otherHealer asks the mesh if another node runs heal. It returns the name of
// the first one that does. A failed query is a warning, not a refusal: a
// mesh in trouble is when heal is needed.
func (h *healer) otherHealer() string {
	res, err := h.send("mesh healer", []string{Wildcard}, healQueryTimeout)
	if err != nil {
		log.Warn("heal: cannot ask the mesh for another healer: %v", err)
		return ""
	}
	for host, r := range res {
		if strings.TrimSpace(r) == "on" {
			return host
		}
	}
	return ""
}

// pause sets or clears the pause flag of a host.
func (h *healer) pause(host string, paused bool) error {
	if err := h.load(); err != nil {
		return err
	}
	if !h.list.SetPaused(host, paused) {
		return fmt.Errorf("unknown host %v", host)
	}
	if paused {
		h.cancel(host)
	}
	return h.save()
}

// refresh starts a read of VM counts, unless one runs. present is the set of
// mesh names in the mesh now. Hosts that came back are read at every tick, all
// others every healCountEvery ticks. It never blocks.
func (h *healer) refresh(present map[string]int) {
	tick := h.ticks.Add(1)

	want := h.m.NeedVMs()
	if tick%healCountEvery == 1 {
		want = nil
		for _, x := range h.list.Snapshot() {
			if _, ok := present[x.MeshName]; ok && !x.Paused && x.MeshName != "" {
				want = append(want, x.MeshName)
			}
		}
	}
	if len(want) == 0 || !h.inflight.CompareAndSwap(false, true) {
		return
	}

	h.wg.Add(1)
	go func() {
		defer h.wg.Done()
		defer h.inflight.Store(false)
		h.readCounts(want)
	}()
}

// readCounts asks hosts for their VM count and feeds the answers to the state
// machine and the host list.
func (h *healer) readCounts(meshNames []string) {
	res, err := h.send("mesh vmcount", meshNames, healQueryTimeout)
	if err != nil {
		log.Debug("heal: vm count query: %v", err)
		return
	}

	changed := false
	for _, x := range h.list.Snapshot() {
		s, ok := res[x.MeshName]
		if !ok {
			continue
		}
		n, err := strconv.Atoi(strings.TrimSpace(s))
		if err != nil {
			continue
		}

		st, first := h.m.VMs(x.SSHName, n)
		if first {
			h.restoreNamespaces(x)
		}
		if st != meshheal.StateOK {
			continue // keep the old count as the base of the warning
		}
		if n != x.VMCount {
			h.list.SetVMCount(x.SSHName, n)
			changed = true
		}
		if !first {
			if ns := h.nsOf(x.MeshName); !slices.Equal(ns, x.Namespaces) {
				h.list.SetNamespaces(x.SSHName, ns)
				changed = true
			}
		}
	}
	if changed {
		h.save()
	}
}

// restoreNamespaces puts a host that came back into its stored namespaces.
func (h *healer) restoreNamespaces(x meshheal.Host) {
	if len(x.Namespaces) == 0 {
		return
	}
	for _, w := range h.nsAdd(x.MeshName, x.Namespaces) {
		log.Warn("heal: %s: %s", x.SSHName, w)
	}
}

// healNamespacesOf returns the sorted names of the namespaces that list the
// mesh node as a host.
func healNamespacesOf(mesh string) []string {
	var out []string
	for _, ns := range allNamespaces() {
		ns.configLock.Lock()
		in := ns.Hosts[mesh]
		ns.configLock.Unlock()
		if in {
			out = append(out, ns.Name)
		}
	}
	sort.Strings(out)
	return out
}

// healNamespacesAdd adds the mesh node to each named namespace that lacks it.
// It returns a warning for each namespace that no longer exists.
func healNamespacesAdd(mesh string, names []string) []string {
	have := map[string]*Namespace{}
	for _, ns := range allNamespaces() {
		have[ns.Name] = ns
	}

	var warns []string
	for _, name := range names {
		ns := have[name]
		if ns == nil {
			warns = append(warns, fmt.Sprintf("namespace %q is gone, host not added", name))
			continue
		}
		ns.configLock.Lock()
		if !ns.Hosts[mesh] {
			ns.Hosts[mesh] = true
			log.Info("heal: %s added to namespace %s", mesh, name)
		}
		ns.configLock.Unlock()
	}
	return warns
}
