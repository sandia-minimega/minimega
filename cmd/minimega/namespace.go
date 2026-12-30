// Copyright 2015-2023 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bufio"
	"cmp"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/ron"
	"github.com/sandia-minimega/minimega/v2/internal/vlans"
	"github.com/sandia-minimega/minimega/v2/internal/vnc"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
	"github.com/sandia-minimega/minimega/v2/pkg/ranges"
)

const (
	SchedulerRunning   = "running"
	SchedulerCompleted = "completed"

	DefaultNamespace = "minimega"
)

// errEmptyQueue is returned by Schedule when there is no VM to launch.
var errEmptyQueue = errors.New("namespace must contain at least one queued VM to launch VMs")

type scheduleStat struct {
	start, end time.Time

	state string

	launched, failures, total, hosts int
}

// launchNames holds the VM names, as vmNameKeys, of one launch in flight.
type launchNames struct {
	given map[string]bool // names that the user gave its VMs
	taken map[string]bool // names that the launch must not generate
}

type Namespace struct {
	Name string

	// Hosts is never changed in place after NewNamespace. Use hostSet and
	// setHosts.
	Hosts   map[string]bool
	hostsMu sync.Mutex // protects Hosts

	// Queued VMs to launch
	queue []*QueuedVMs

	// scheduleMu serializes Schedule. Schedule runs commands while holding it,
	// so do not call Schedule with another lock held.
	scheduleMu sync.Mutex

	// Assignment created by dry-run that the user can tinker with. Used on the
	// next call to Schedule() unless invalidated.
	assignment map[string][]*QueuedVMs

	// takenNames holds the vmNameKey of each VM on the namespace's hosts and of
	// each given name of a launch in flight, as of the last findTakenNames.
	takenNames map[string]bool

	// launchNames has the launches in flight. Their VMs can be absent from VMs.
	launchNames map[*launchNames]bool

	// Status of launching things
	scheduleStats []*scheduleStat
	statsMu       sync.Mutex // protects scheduleStats and its entries

	// Names of host taps associated with this namespace
	Taps map[string]bool

	// Names of bridges associated with this namespace and there associated
	// tunnel keys
	Bridges map[string]uint32

	// Names of mirrors associated with this namespace
	Mirrors map[string]bool
	tapMu   sync.Mutex // protects Taps and Mirrors

	// How to determine which host is least loaded
	HostSortBy string

	VMs  // embed VMs for this namespace
	vmID *Counter

	// QueuedVMs toggles whether we should queue VMs or not when launching
	QueueVMs bool

	vmConfig      VMConfig
	savedVMConfig map[string]VMConfig

	// configLock protects vmConfig, savedVMConfig, queue, launching, assignment,
	// takenNames, launchNames and its maps, Bridges, HostSortBy, and QueueVMs. Hold
	// it to read them from a different goroutine. "ns add-hosts" and "ns del-hosts"
	// also hold it to serialize their changes of Hosts.
	configLock sync.Mutex

	// launching counts the queued VMs that are launching. These VMs can be
	// absent from queue and from VMs.
	launching map[*QueuedVMs]int

	// launchEnded wakes waitLaunch. It uses configLock.
	launchEnded sync.Cond

	captures // embed captures for this namespace

	// routersMu protects routers and the fields of each Router.
	routersMu sync.Mutex
	routers   map[int]*Router

	*vnc.Recorder // embed vnc recorder for this namespace
	*vnc.Player   // embed vnc player for this namespace

	// Command and control for this namespace
	ccServer *ron.Server
	ccFilter *ron.Filter
	ccPrefix string

	// ccAutoUpdate is the last cc auto-update setting that this node sent to
	// the hosts of the namespace. It is sent to hosts added later.
	ccAutoUpdate atomic.Int32

	ccMounts map[string]ccMount
	ccStarts map[string]*ccStart // "cc mount" commands in progress, by UUID
	ccBusy   map[string]int      // commands mounting or unmounting the VM, by UUID
	ccMu     sync.Mutex          // protects ccFilter, ccPrefix, ccMounts, ccStarts, and ccBusy

	// optimizations
	hugepagesMountPath string

	affinityEnabled bool
	affinityFilter  []string
	affinityMu      sync.Mutex // protects the affinity fields
	affinityCPUSets map[string][]int
}

type NamespaceInfo struct {
	Name    string
	VMs     int
	MinVLAN int
	MaxVLAN int
	Active  bool
}

var (
	namespace     string
	namespaces    = map[string]*Namespace{}
	namespaceLock sync.Mutex
)

// createLaunchFile is a variable so that tests can replace it.
var createLaunchFile = func(name string) (io.WriteCloser, error) { return os.Create(name) }

func NewNamespace(name string) *Namespace {
	log.Info("creating new namespace -- `%v`", name)

	// so many maps
	ns := &Namespace{
		Name:       name,
		Hosts:      map[string]bool{},
		Taps:       map[string]bool{},
		Bridges:    map[string]uint32{},
		Mirrors:    map[string]bool{},
		HostSortBy: "cpucommit",
		VMs: VMs{
			m: make(map[int]VM),
		},
		vmID:    NewCounter(),
		routers: make(map[int]*Router),
		captures: captures{
			m:       make(map[int]capture),
			counter: NewCounter(),
		},
		Recorder:      vnc.NewRecorder(),
		Player:        vnc.NewPlayer(*f_iomBase),
		vmConfig:      NewVMConfig(),
		savedVMConfig: make(map[string]VMConfig),
		ccMounts:      make(map[string]ccMount),
		ccStarts:      make(map[string]*ccStart),
		ccBusy:        make(map[string]int),
	}
	ns.VMs.stopVNC = ns.stopVMRecordings
	ns.VMs.dropPID = ns.dropAffinity

	if name == DefaultNamespace {
		// default only contains this node by default
		ns.Hosts[hostname] = true

		// default does not use a subpath
		ccServer, err := ron.NewServer(*f_iomBase, "", plumber)
		if err != nil {
			log.Fatal("creating cc node %v", err)
		}
		ns.ccServer = ccServer

		return ns
	}

	ccServer, err := ron.NewServer(*f_iomBase, name, plumber)
	if err != nil {
		log.Fatal("creating cc node %v", err)
	}
	ns.ccServer = ccServer

	// By default, every mesh-reachable node is part of the namespace
	// except for the local node which is typically the "head" node.
	for _, host := range meshageNode.BroadcastRecipients() {
		ns.Hosts[host] = true
	}

	// If there aren't any other nodes in the mesh, assume that minimega is
	// running in a single host environment and that we want to launch VMs
	// on localhost.
	if len(ns.Hosts) == 0 {
		log.Info("no meshage peers, adding localhost to the namespace")
		ns.Hosts[hostname] = true
	}

	return ns
}

// stopVMRecordings stops the VNC recordings, the kb playback, and the pastes
// of the named VM.
func (n *Namespace) stopVMRecordings(name string) {
	if err := n.Recorder.StopVM(name); err != nil {
		log.Warn("unable to stop vnc recordings of vm %v: %v", name, err)
	}

	if err := n.Player.Stop(name); err != nil && !errors.Is(err, vnc.ErrPlaybackNotFound) {
		log.Warn("unable to stop vnc playback of vm %v: %v", name, err)
	}
}

func (n *Namespace) String() string {
	return n.Name
}

// Destroy fails, and the namespace stays usable, if a VM cannot be killed. The
// caller holds namespaceLock, and writes the VLAN state after releasing it.
func (n *Namespace) Destroy() error {
	log.Info("destroying namespace: %v", n.Name)

	// TODO: We could kill the scheduler -- that wouldn't be too hard to do
	// (add a kill channel and close it here). Easier to make the user
	// wait, for now.
	if n.schedulerRuns() {
		return errors.New("scheduler still running for namespace")
	}

	// unmount
	n.stopCCStarts("")
	n.detachCCMounts()

	// Stop all captures: namespace captures first, with OpStop only
	nsCaptureDestroy(n.Name)
	if err := n.captures.StopAll(); err != nil {
		log.Error("unable to stop captures: %v", err)
	}

	// Stop VNC record/replay
	n.Recorder.Clear()
	n.Player.Clear()

	// Remove the tap mirrors before their taps go away: a mirror row stays in
	// Open vSwitch when its output tap is deleted.
	if err := mirrorDelete(n, Wildcard); err != nil {
		log.Error("unable to delete mirrors: %v", err)
	}

	// Kill all the VMs. Killing a VM that is already exiting also returns an
	// error, so fail only if a VM still has a process.
	if err := n.Kill(Wildcard); err != nil {
		if n.hasKillable() {
			return fmt.Errorf("unable to kill all VMs: %w", err)
		}
		log.Warn("killing VMs of namespace %v: %v", n.Name, err)
	}

	// a stopped counter returns only 0, so stop them once the namespace must go
	n.vmID.Stop()
	n.counter.Stop()

	// a VM that cannot be flushed does not block the destroy; flush logs it
	n.flush(Wildcard, n.ccServer, true)

	// Stop ron server
	n.ccServer.Destroy()

	// Delete any Taps associated with the namespace, then destroy them and
	// the VM taps in one pass of the reaper
	err := n.destroyTaps()
	reapTaps()
	writeState("taps", hostTapInfo)
	if err != nil {
		return err
	}

	// Free up any VLANs associated with the namespace
	n.deleteVLANs("")

	n.ccServer.Destroy()

	return nil
}

// tapNames returns the namespace's host taps and every other tap recorded for
// it, such as the tap of a VM that recovery skipped. Names can repeat.
func (n *Namespace) tapNames() []string {
	return append(n.listNames(n.Taps), bridges.NamespaceTaps(n.Name)...)
}

// destroyTaps marks the taps of the namespace as defunct.
func (n *Namespace) destroyTaps() error {
	// try every tap, so that one error does not keep the others
	var errs []error

	for _, t := range n.tapNames() {
		tap, err := bridges.FindTap(t)
		if err != nil || tap.Namespace != n.Name {
			// tap went away with its bridge, nothing left to delete. Another
			// namespace may have reused its name.
			continue
		}

		br, err := getBridge(tap.Bridge)
		if err == nil {
			err = br.DestroyTap(tap.Name)
		}
		if err != nil {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}

// Queue handles storing the current VM config to the namespace's queued VMs so
// that we can launch it in the future. It returns the new queue entry and a
// warning for each VM name that minimega 4.0.0 will reject, and logs each
// warning.
func (n *Namespace) Queue(arg string, vmType VMType, vmConfig VMConfig) (*QueuedVMs, []string, error) {
	// invalidate assignment
	n.swapAssignment(nil)

	names, warnings, err := expandLaunchNames(arg)
	if err != nil {
		return nil, nil, err
	}

	if len(names) > 1 && vmConfig.UUID != "" {
		return nil, nil, errors.New("cannot launch multiple VMs with a pre-configured UUID")
	}

	// look for name and UUID conflicts across the namespace. takenName maps
	// vmNameKey of each name to the names with that key.
	takenName := map[string][]string{}
	takenUUID := map[string]bool{}

	for _, vm := range globalVMs(n) {
		key := vmNameKey(vm.GetName())
		takenName[key] = append(takenName[key], vm.GetName())
		takenUUID[vm.GetUUID()] = true
	}

	for _, name := range names {
		warning, err := nameTaken(takenName, name, "exists")
		if err != nil {
			return nil, nil, err
		}
		warnings = appendWarning(warnings, warning)

		if name != "" {
			warning, err := checkVMName(name)
			if err != nil {
				return nil, nil, err
			}
			warnings = appendWarning(warnings, warning)
		}
	}

	if takenUUID[vmConfig.UUID] && vmConfig.UUID != "" {
		return nil, nil, fmt.Errorf("vm already exists with UUID `%s`", vmConfig.UUID)
	}

	// check the queued VM names only, so that an existing VM gives no second
	// warning
	takenName = map[string][]string{}

	for _, q := range n.queued() {
		for _, name := range q.Names {
			if name != "" {
				key := vmNameKey(name)
				takenName[key] = append(takenName[key], name)
			}
		}
		takenUUID[q.VMConfig.UUID] = true
	}

	for _, name := range names {
		warning, err := nameTaken(takenName, name, "queued")
		if err != nil {
			return nil, nil, err
		}
		warnings = appendWarning(warnings, warning)
	}

	if takenUUID[vmConfig.UUID] && vmConfig.UUID != "" {
		return nil, nil, fmt.Errorf("vm already queued with UUID `%s`", vmConfig.UUID)
	}

	if vmType == CONTAINER {
		for _, name := range names {
			// NewContainer uses the name when there is no hostname
			if err := checkContainerHostname(cmp.Or(vmConfig.Hostname, name)); err != nil {
				return nil, nil, err
			}
		}
	}

	q := &QueuedVMs{
		VMConfig: vmConfig,
		VMType:   vmType,
		Names:    names,
	}

	if vmType == CONTAINER {
		q.FilesystemTar = tarSource(vmConfig.FilesystemPath)
	}

	n.configLock.Lock()
	defer n.configLock.Unlock()

	// invalidate again: a dry run since then may have stored an assignment
	// without the new VMs
	n.assignment = nil
	n.queue = append(n.queue, q)

	for _, warning := range warnings {
		log.Warn("%v", warning)
	}

	return q, warnings, nil
}

// appendWarning appends warning to warnings unless warning is empty.
func appendWarning(warnings []string, warning string) []string {
	if warning == "" {
		return warnings
	}

	return append(warnings, warning)
}

// nameTaken returns an error when taken, from Queue, has a VM name that is
// equal to name. It returns a warning when taken has a VM name that differs
// from name only in letter case. state is "exists" or "queued".
func nameTaken(taken map[string][]string, name, state string) (string, error) {
	if name == "" {
		return "", nil
	}

	others := taken[vmNameKey(name)]
	if len(others) == 0 {
		return "", nil
	}

	if slices.Contains(others, name) {
		if state == "exists" {
			return "", fmt.Errorf("vm already exists with name `%s`", name)
		}

		return "", fmt.Errorf("vm already queued with name `%s`", name)
	}

	if state == "exists" {
		return caseConflictWarning(fmt.Sprintf("vm name `%s` conflicts with existing vm `%s`", name, others[0])), nil
	}

	return caseConflictWarning(fmt.Sprintf("vm name `%s` conflicts with queued vm `%s`", name, others[0])), nil
}

func (n *Namespace) queueing() bool {
	n.configLock.Lock()
	defer n.configLock.Unlock()

	return n.QueueVMs
}

func (n *Namespace) loadBy() string {
	n.configLock.Lock()
	defer n.configLock.Unlock()

	return n.HostSortBy
}

func (n *Namespace) hostSortFn() hostSortBy {
	return hostSortByFns[n.loadBy()]
}

// queued returns a copy of queue.
func (n *Namespace) queued() []*QueuedVMs {
	n.configLock.Lock()
	defer n.configLock.Unlock()

	return slices.Clone(n.queue)
}

// queuedLaunching returns a copy of queue. Until done, the copied VMs also count
// as launching VMs so that "clear vlans blacklist" finds their VLANs.
func (n *Namespace) queuedLaunching() (queue []*QueuedVMs, done func()) {
	n.configLock.Lock()
	defer n.configLock.Unlock()

	queue = slices.Clone(n.queue)
	n.addLaunching(queue)

	return queue, func() { n.endLaunch(queue) }
}

// copyVMConfig returns a copy of the VM configuration, or of the saved VM
// configuration name if name is not empty. Until done, the copy counts as
// launching VMs so that "clear vlans blacklist" finds its VLANs.
func (n *Namespace) copyVMConfig(name string) (config VMConfig, done func(), err error) {
	n.configLock.Lock()
	defer n.configLock.Unlock()

	config = n.vmConfig
	if name != "" {
		var ok bool
		if config, ok = n.savedVMConfig[name]; !ok {
			return VMConfig{}, nil, fmt.Errorf("config %v does not exist", name)
		}
	}

	config = config.Copy()

	pending := []*QueuedVMs{{VMConfig: config}}
	n.addLaunching(pending)

	return config, func() { n.endLaunch(pending) }, nil
}

// hostStats returns stats from hosts in the namespace.
func (n *Namespace) hostStats() []*HostStats {
	// run `host` across the namespace
	cmds := namespaceCommands(n, minicli.MustCompile("host"))

	res := []*HostStats{}

	for resps := range runCommands(cmds...) {
		for _, resp := range resps {
			if resp.Error != "" {
				log.Errorln(resp.Error)
				continue
			}

			if v, ok := resp.Data.(*HostStats); ok {
				res = append(res, v)
			} else {
				log.Error("unknown data field in `host` from %v", resp.Host)
			}
		}
	}

	return res
}

// unqueue removes q from queue unless a launch already took it. It waits for a
// launch that has a copy of queue, so the caller must not hold a lock.
func (n *Namespace) unqueue(q *QueuedVMs) {
	n.scheduleMu.Lock()
	defer n.scheduleMu.Unlock()

	n.configLock.Lock()
	defer n.configLock.Unlock()

	if i := slices.Index(n.queue, q); i >= 0 {
		n.queue = slices.Delete(slices.Clone(n.queue), i, i+1)
		// a dry run may have stored an assignment with q
		n.assignment = nil
	}
}

// Schedule runs the scheduler, launching VMs across the cluster. Blocks until
// all the `vm launch ...` commands are in-flight.
//
// If dryRun is true, the scheduler will determine VM placement but not
// actually launch any VMs so that the user can tinker with the schedule.
func (n *Namespace) Schedule(dryRun bool) error {
	if len(n.hostSet()) == 0 {
		return errors.New("namespace must contain at least one host to launch VMs")
	}

	n.scheduleMu.Lock()
	unlock := sync.OnceFunc(n.scheduleMu.Unlock)
	defer unlock()

	if dryRun {
		return n.dryRun()
	}

	// Keep the snapshot in launching because a flush can remove it from queue
	queue, done := n.queuedLaunching()
	defer done()

	if len(queue) == 0 {
		return errEmptyQueue
	}

	assignment := n.swapAssignment(nil)
	if assignment == nil {
		var err error
		if assignment, err = n.assign(queue); err != nil {
			return err
		}
	} else {
		// the hosts and their VMs may have changed since the dry run
		n.findTakenNames()
	}

	return n.schedule(assignment, queue, unlock)
}

// dryRun retries if queue or the hosts change in the meantime, because a launch
// removes all the VMs in queue. The caller must hold scheduleMu.
func (n *Namespace) dryRun() error {
	try := func() (stored bool, err error) {
		hosts := n.hostSet()
		queue, done := n.queuedLaunching()
		defer done()

		if len(queue) == 0 {
			return false, errEmptyQueue
		}

		assignment, err := n.assign(queue)
		if err != nil {
			return false, err
		}

		n.configLock.Lock()
		defer n.configLock.Unlock()

		if !slices.Equal(n.queue, queue) || !maps.Equal(n.hostSet(), hosts) {
			return false, nil
		}

		n.assignment = assignment
		return true, nil
	}

	for {
		if stored, err := try(); stored || err != nil {
			return err
		}
	}
}

func (n *Namespace) assign(queue []*QueuedVMs) (map[string][]*QueuedVMs, error) {
	// use copies: the scheduler and Reschedule change them while "ns queue"
	// reads the queue
	queued := make([]*QueuedVMs, len(queue))
	for i, q := range queue {
		q2 := *q
		q2.Names = slices.Clone(q.Names)
		queued[i] = &q2
	}

	hostStats := n.hostStats()
	hostSorter := n.hostSortFn()

	// resolve any "colocated" VMs for VMs that are already launched
	for _, vm := range n.findTakenNames() {
		for _, q := range queued {
			if q.Colocate == vm.GetName() {
				// a VM config cannot have both
				q.Schedule, q.Colocate = vm.GetHost(), ""
			}
		}
	}

	// Create the host -> VMs assignment
	return schedule(queued, hostStats, hostSorter)
}

// findTakenNames sets takenNames. The caller must hold scheduleMu so that no
// launch starts before it uses takenNames.
func (n *Namespace) findTakenNames() []VM {
	taken := map[string]bool{}

	// read first: globalVMs has the VMs of a launch that ends in the meantime
	n.configLock.Lock()
	for launch := range n.launchNames {
		maps.Copy(taken, launch.given)
	}
	n.configLock.Unlock()

	vms := globalVMs(n)
	for _, vm := range vms {
		taken[vmNameKey(vm.GetName())] = true
	}

	n.configLock.Lock()
	defer n.configLock.Unlock()

	n.takenNames = taken
	return vms
}

// startNames records the given names of the VMs in qs until endNames, so that
// no launch in flight generates one of them.
func (n *Namespace) startNames(qs []*QueuedVMs) *launchNames {
	names := &launchNames{given: map[string]bool{}, taken: map[string]bool{}}
	for _, q := range qs {
		for _, name := range q.Names {
			if name != "" {
				names.given[vmNameKey(name)] = true
			}
		}
	}

	n.configLock.Lock()
	defer n.configLock.Unlock()

	if n.launchNames == nil {
		n.launchNames = map[*launchNames]bool{}
	}
	n.launchNames[names] = true

	maps.Copy(names.taken, n.takenNames)
	for launch := range n.launchNames {
		maps.Copy(launch.taken, names.given)
	}

	return names
}

func (n *Namespace) endNames(names *launchNames) {
	n.configLock.Lock()
	defer n.configLock.Unlock()

	delete(n.launchNames, names)
}

// nextVMName generates a name for an unnamed VM, skipping names whose
// vmNameKey is in taken. configLock protects taken.
func (n *Namespace) nextVMName(taken map[string]bool) string {
	for last := -1; ; {
		id := n.vmID.Next()
		name := fmt.Sprintf("vm-%v", id)

		n.configLock.Lock()
		used := taken[name]
		n.configLock.Unlock()

		// a stopped counter returns only 0
		if !used || id == last {
			return name
		}
		last = id
	}
}

func (n *Namespace) swapAssignment(assignment map[string][]*QueuedVMs) map[string][]*QueuedVMs {
	n.configLock.Lock()
	defer n.configLock.Unlock()

	old := n.assignment
	n.assignment = assignment
	return old
}

// schedule launches the VMs in assignment, which Schedule made from queue, its
// copy of the queue. It calls dequeued once the VMs have left the queue.
func (n *Namespace) schedule(assignment map[string][]*QueuedVMs, queue []*QueuedVMs, dequeued func()) error {
	total := 0
	for _, q := range queue {
		total += len(q.Names)
	}

	// Remove the queuedVMs -- we're just about to launch them (hopefully!)
	var launching []*QueuedVMs
	for _, queue := range assignment {
		launching = append(launching, queue...)
	}

	n.startLaunch(launching, queue)
	defer n.endLaunch(launching)

	names := n.startNames(launching)
	defer n.endNames(names)
	dequeued()

	stats := &scheduleStat{
		total: total,
		hosts: len(n.hostSet()),
		start: time.Now(),
		state: SchedulerRunning,
	}

	n.statsMu.Lock()
	n.scheduleStats = append(n.scheduleStats, stats)
	n.statsMu.Unlock()

	// Result of vm launch commands
	respChan := make(chan minicli.Responses)

	var wg sync.WaitGroup

	for host, queue := range assignment {
		wg.Add(1)

		go func(host string, queue []*QueuedVMs) {
			defer wg.Done()

			for _, q := range queue {
				// set name here instead of on the remote host to ensure that we
				// get names that are unique across the namespace
				for i, name := range q.Names {
					if name == "" {
						q.Names[i] = n.nextVMName(names.taken)
					}
				}

				n.hostLaunch(host, q, respChan)
			}
		}(host, queue)
	}

	go func() {
		wg.Wait()
		close(respChan)
	}()

	// Collect all the responses and log them
	for resps := range respChan {
		for _, resp := range resps {
			if resp.Error != "" {
				n.statsMu.Lock()
				stats.failures += 1
				n.statsMu.Unlock()
				log.Error("launch error, host %v -- %v", resp.Host, resp.Error)
			} else {
				// Response should number of VMs launched
				i, _ := strconv.Atoi(resp.Response)
				n.statsMu.Lock()
				stats.launched += i
				n.statsMu.Unlock()

				log.Debug("launch response, host %v -- %v", resp.Host, resp.Response)
			}
		}
	}

	log.Info("scheduling complete")

	n.statsMu.Lock()
	stats.end = time.Now()
	stats.state = SchedulerCompleted
	n.statsMu.Unlock()

	return nil
}

// scheduleStatus returns a copy of scheduleStats. Destroy calls it with
// namespaceLock held, so it must not take configLock.
func (n *Namespace) scheduleStatus() []scheduleStat {
	n.statsMu.Lock()
	defer n.statsMu.Unlock()

	res := []scheduleStat{}
	for _, stats := range n.scheduleStats {
		res = append(res, *stats)
	}

	return res
}

func (n *Namespace) schedulerRuns() bool {
	return slices.ContainsFunc(n.scheduleStatus(), func(s scheduleStat) bool { return s.state != SchedulerCompleted })
}

// Reschedule
func (n *Namespace) Reschedule(target, dst string) error {
	// Reschedule changes the assignment
	n.configLock.Lock()
	defer n.configLock.Unlock()

	if n.assignment == nil {
		return errors.New("must run dry-run first")
	}

	if dst == Localhost {
		dst = hostname
	}

	if !n.hostSet()[dst] {
		return errors.New("new dst host is not in namespace")
	}

	vals, err := ranges.SplitList(target)
	if err != nil {
		return err
	}

	if len(vals) == 0 {
		return vmNotFound(target)
	}

	// find all the VMs before the first move
	names := map[string]bool{}
	for _, qs := range n.assignment {
		for _, q := range qs {
			for _, name := range q.Names {
				names[name] = true
			}
		}
	}
	for _, v := range vals {
		if !names[v] {
			return fmt.Errorf("reassign %v: vm not found", v)
		}
	}

Outer:
	for _, v := range vals {
		// find each VM
		for src, qs := range n.assignment {
			for i, q := range qs {
				for j, v2 := range q.Names {
					// no match
					if v != v2 {
						continue
					}

					if len(q.Names) == 1 {
						// only a single name, simply relocate whole QueuedVMs
						n.assignment[src] = append(n.assignment[src][:i], n.assignment[src][i+1:]...)
						n.assignment[dst] = append(n.assignment[dst], q)

						continue Outer
					}

					// more than one name, need to split QueuedVMs
					q2 := *q
					q2.Names = []string{v2}
					q.Names = append(q.Names[:j], q.Names[j+1:]...)

					n.assignment[dst] = append(n.assignment[dst], &q2)
					continue Outer
				}
			}
		}
	}

	return nil
}

// Launch wraps VMs.Launch, registering the launched VMs with ron. It blocks
// until all the VMs are launched.
func (n *Namespace) Launch(requestor string, q *QueuedVMs) []error {
	n.startLaunch([]*QueuedVMs{q}, nil)
	defer n.endLaunch([]*QueuedVMs{q})

	// collect all the errors
	errs := []error{}
	for err := range n.VMs.Launch(requestor, n.Name, q) {
		errs = append(errs, err)
	}

	return errs
}

// startLaunch adds qs to launching until endLaunch. Also removes the VMs in
// dequeue from queue in the same step so that the VMs are always in queue or
// launching. The VMs that other commands add to queue stay in queue.
func (n *Namespace) startLaunch(qs, dequeue []*QueuedVMs) {
	n.configLock.Lock()
	defer n.configLock.Unlock()

	if len(dequeue) > 0 {
		n.queue = slices.DeleteFunc(slices.Clone(n.queue), func(q *QueuedVMs) bool {
			return slices.Contains(dequeue, q)
		})
	}

	n.addLaunching(qs)
}

// addLaunching adds qs to launching. The caller must hold configLock.
func (n *Namespace) addLaunching(qs []*QueuedVMs) {
	if n.launching == nil {
		n.launching = map[*QueuedVMs]int{}
	}

	for _, q := range qs {
		n.launching[q]++
	}
}

// endLaunch removes qs from launching.
func (n *Namespace) endLaunch(qs []*QueuedVMs) {
	n.configLock.Lock()
	defer n.configLock.Unlock()

	for _, q := range qs {
		n.launching[q]--
		if n.launching[q] <= 0 {
			delete(n.launching, q)
		}
	}

	n.launchEnded.Broadcast()
}

// waitLaunch waits until no launch has q, an entry that left the queue. The
// caller must not hold a lock.
func (n *Namespace) waitLaunch(q *QueuedVMs) {
	n.configLock.Lock()
	defer n.configLock.Unlock()

	if n.launchEnded.L == nil {
		n.launchEnded.L = &n.configLock
	}
	for n.launching[q] > 0 {
		n.launchEnded.Wait()
	}
}

// NewCommand takes a command, adds the current filter and prefix, and then
// sends the command to ron.
func (ns *Namespace) NewCommand(c *ron.Command) int {
	c.Filter = ns.getCCFilter()
	c.Prefix = ns.getCCPrefix()

	// the server changes c from now on
	id := ns.ccServer.NewCommand(c)
	log.Debug("generated command %v", id)

	return id
}

// hostLaunch launches a queuedVM on the specified host and namespace.
func (n *Namespace) hostLaunch(host string, queued *QueuedVMs, respChan chan<- minicli.Responses) {
	log.Info("scheduling %v %v VMs on %v", len(queued.Names), queued.VMType, host)

	// Launching the VMs locally
	if host == hostname {
		resp := &minicli.Response{
			Host:     hostname,
			Response: strconv.Itoa(len(queued.Names)),
		}

		if err := makeErrSlice(n.Launch("", queued)); err != nil {
			resp.Error = err.Error()
		}

		respChan <- minicli.Responses{resp}

		return
	}

	forward(meshageLaunch(host, n.Name, queued), respChan)
}

// hostSet returns the hosts of the namespace. The caller must not change the
// map.
func (n *Namespace) hostSet() map[string]bool {
	n.hostsMu.Lock()
	defer n.hostsMu.Unlock()

	return n.Hosts
}

// setHosts replaces the hosts of the namespace. The caller must not change
// hosts afterward.
func (n *Namespace) setHosts(hosts map[string]bool) {
	n.hostsMu.Lock()
	defer n.hostsMu.Unlock()

	n.Hosts = hosts
}

// hostSlice converts the hosts map into a slice of hostnames
func (n *Namespace) hostSlice() []string {
	hosts := []string{}
	for host := range n.hostSet() {
		hosts = append(hosts, host)
	}

	return hosts
}

// processVMDisks parses a list of diskspecs using processVMDisk and updates the
// active vmConfig.
func (n *Namespace) processVMDisks(vals []string) error {
	// parse into disks and only replace the config once all specs are valid
	disks := DiskConfigs{}

	var ideCount int

	snapshot := n.activeVMConfig().Snapshot

	for _, spec := range vals {
		disk, err := ParseDiskConfig(spec, snapshot)
		if err != nil {
			return err
		}

		if disk.Interface == "ide" || (disk.Interface == "" && DefaultKVMDiskInterface == "ide") {
			ideCount += 1
		}

		// check for disk conflicts in a single VM
		for _, d2 := range disks {
			if disk.Path == d2.Path {
				return fmt.Errorf("disk conflict: %v", d2.Path)
			}
		}

		disks = append(disks, *disk)
	}

	n.configLock.Lock()
	n.vmConfig.Disks = disks
	n.configLock.Unlock()

	if ideCount > 3 {
		// Warn or return an error? Maybe some systems support more than four?
		log.Warn("too many IDE devices, one for cdrom and %v for disks", ideCount)
	}

	return nil
}

// processVMNets parses a list of netspecs using processVMNet and updates the
// active vmConfig. As in ReadFieldConfig, a MAC with no VLAN on the default bridge
// is a disconnected interface.
//
// LOCK: The caller should call vlanUseLock.Use and end the use after it stores
// the NetConfigs.
func (n *Namespace) parseVMNets(vals []string) ([]NetConfig, error) {
	// get valid NIC drivers for current qemu/machine
	nics, err := qemuNICsForConfig(n.activeVMConfig())

	// warn on not finding kvm because we may just be using containers,
	// otherwise throw a regular error
	if err != nil && strings.Contains(err.Error(), "executable file not found in $PATH") {
		log.Warnln(err)
	} else if err != nil {
		return nil, err
	}

	res := []NetConfig{}

	for _, spec := range vals {
		nic, err := ParseNetConfig(spec, nics)
		if err != nil {
			return nil, err
		}

		if nic.Alias == "" && nic.Bridge == DefaultBridge && nic.MAC != "" {
			nic.VLAN, nic.Bridge = DisconnectedVLAN, ""
			res = append(res, *nic)
			continue
		}

		vlan, err := lookupVLAN(n.Name, nic.Alias)
		if err != nil {
			return nil, err
		}

		nic.VLAN = vlan
		res = append(res, *nic)
	}

	return res, nil
}

// parseVMBonds parses a slice of bondspecs and returns a slice of BondConfigs.
func (n *Namespace) parseVMBonds(vals []string) ([]BondConfig, error) {
	// ensure result is not a nil slice (just empty)
	res := []BondConfig{}

	for _, spec := range vals {
		bond, err := ParseBondConfig(spec)
		if err != nil {
			return nil, err
		}

		bond.Raw = spec
		res = append(res, *bond)
	}

	return res, nil
}

// processVMNets parses a list of netspecs using parseVMNet and updates the
// active vmConfig.
func (n *Namespace) processVMNets(vals []string) error {
	done := vlanUseLock.Use()
	defer done()

	// only replace the config once all specs parse
	nics, err := n.parseVMNets(vals)
	if err != nil {
		return err
	}

	n.setVMNetworks(nics)
	return nil
}

// cloneVMNets sets the networks of the active vmConfig to a copy of a VM's. It
// looks up each VLAN again, because the VM can stop using its VLANs.
func (n *Namespace) cloneVMNets(nics NetConfigs) error {
	done := vlanUseLock.Use()
	defer done()

	res := NetConfigs{}

	for _, nic := range nics {
		nic = nic.config()

		if nic.VLAN != DisconnectedVLAN {
			vlan, err := lookupVLAN(n.Name, nic.Alias)
			if err != nil {
				return err
			}

			nic.VLAN = vlan
		}

		res = append(res, nic)
	}

	n.setVMNetworks(res)
	return nil
}

// setVMNetworks sets the NICs of the active vmConfig.
func (n *Namespace) setVMNetworks(nics NetConfigs) {
	n.configLock.Lock()
	defer n.configLock.Unlock()

	n.vmConfig.Networks = nics
}

// processVMBonds parses a list of bondspecs using parseVMBonds and updates the
// active vmConfig.
func (n *Namespace) processVMBonds(vals []string) error {
	// only replace the config once all specs parse
	bonds, err := n.parseVMBonds(vals)
	if err != nil {
		return err
	}

	n.configLock.Lock()
	defer n.configLock.Unlock()

	n.vmConfig.Bonds = BondConfigs(bonds)
	return nil
}

// checkSaveName rejects an "ns save" name that would put paths in the launch
// script that minimega cannot read back.
func checkSaveName(name string, vms []VM) error {
	var state, disk bool
	for _, vm := range vms {
		if kvm, ok := vm.(*KvmVM); ok {
			state = true
			disk = disk || len(kvm.Disks) > 0
		}
	}
	if !state {
		return nil
	}

	// a disk spec splits at a comma, the preprocessor expands variables, and an
	// older minimega drops double quotes and changes white space
	path := "/" + name + "/"
	ok := !strings.Contains(name, `"`) && os.ExpandEnv(path) == path && strings.Join(strings.Fields(path), " ") == path
	if disk && strings.Contains(name, ",") {
		ok = false
	}

	if !ok {
		return fmt.Errorf("invalid name %q: must not contain a double quote, a variable such as $x, a tab, repeated spaces, or a comma if a VM has a disk", name)
	}

	return nil
}

// Save creates a restorable namespace launch script and saves runtime state for
// VM types that support minimega save semantics. KVM VMs have state and disk
// files saved. Container and Android VMs are saved as configuration only.
// Android Emulator runtime state, AVD data changes, and guest-side network
// configuration are not captured. If dir is not an absolute path, it will be a
// subdirectory of iomBase. Save calls warn for each warning of "vm save".
func (n *Namespace) Save(dir string, warn func(string)) (err error) {
	if err := checkSaveName(dir, globalVMs(n)); err != nil {
		return err
	}

	var useIOM bool
	if !filepath.IsAbs(dir) {
		useIOM = true
		dir = filepath.Join(*f_iomBase, "saved", dir)
	}

	if _, err := os.Stat(dir); err == nil {
		return errors.New("saved VM with this name already exists")
	}

	// create the last directory with Mkdir so that two saves cannot share it
	dir = filepath.Clean(dir)
	if err := os.MkdirAll(filepath.Dir(dir), 0755); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0755); errors.Is(err, os.ErrExist) {
		return errors.New("saved VM with this name already exists")
	} else if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			if err := os.RemoveAll(dir); err != nil {
				log.Error("unable to remove the failed save %v: %v", dir, err)
			}
		}
	}()

	out, err := createLaunchFile(filepath.Join(dir, "launch.mm"))
	if err != nil {
		return err
	}
	defer out.Close()

	// f keeps the first write error until Flush
	f := bufio.NewWriter(out)

	fmt.Fprintf(f, "namespace %q\n\n", n.Name)
	queueing := n.queueing()
	fmt.Fprintf(f, "ns queueing %v\n\n", queueing)

	var respChan <-chan minicli.Responses

	// "vm stop" returns an error in a namespace with no hosts
	if len(n.hostSet()) > 0 {
		// pause all vms
		cmd := minicli.MustCompilef("vm stop all")
		cmd.Record = false
		cmd.SetNamespace(n.Name)

		respChan = runCommands(cmd)

		// read the response and look for any errors
		if err := consume(respChan); err != nil {
			return err
		}
	}

	for _, vm := range globalVMs(n) {
		// only save KVMs
		if kvm, ok := vm.(*KvmVM); ok {
			// save all vms
			vmDst := filepath.Join(dir, vm.GetName())
			stateDst := filepath.Join(dir, vm.GetName()) + ".state"
			diskDst := filepath.Join(dir, vm.GetName()) + ".hdd"
			cmd, err := minicli.Compile(fmt.Sprintf("vm save %v %v", quoteMinicli(vm.GetName()), quoteMinicli(vmDst)))
			if err != nil {
				return fmt.Errorf("unable to save to %q: %w", vmDst, err)
			}
			cmd.Record = false
			cmd.SetNamespace(n.Name)

			respChan = runCommands(cmd)

			// read the response and look for any errors
			if err := consumeText(respChan, warn); err != nil {
				return err
			}

			fmt.Fprintf(f, "clear vm config\n")

			// write the state and disk paths below, not the ones that the VM has
			config := kvm.KVMConfig
			config.MigratePath, config.Disks = "", nil
			if err := kvm.BaseConfig.WriteConfig(f); err != nil {
				return err
			}
			if err := config.WriteConfig(f); err != nil {
				return err
			}

			// This skips the disks if using kernel/initrd or CDROM as boot device
			diskConfigs := slices.Clone(kvm.Disks)
			if len(diskConfigs) > 0 {
				// This assumes that the first disk should be replaced with the
				// newly saved disk. All other disks will remain unchanged.
				if useIOM {
					rel, _ := filepath.Rel(*f_iomBase, diskDst)
					diskConfigs[0].Path = fmt.Sprintf("file:%v", rel)
				} else {
					diskConfigs[0].Path = diskDst
				}
			}

			if useIOM {
				rel, _ := filepath.Rel(*f_iomBase, stateDst)
				fmt.Fprintf(f, "vm config state %v\n", quoteArg("file:"+rel))
			} else {
				fmt.Fprintf(f, "vm config state %v\n", quoteArg(stateDst))
			}

			fmt.Fprintf(f, "vm config disks %s\n", quoteArgs(diskConfigs))

		} else if vm.GetType() == CONTAINER {
			log.Warn("Saving configuration only for container: %q\n", vm.GetName())
			fmt.Fprintf(f, "clear vm config\n")

			if err := vm.WriteConfig(f); err != nil {
				return err
			}
		} else if vm.GetType() == ANDROID {
			log.Warn("Saving configuration only for Android VM: %q\n", vm.GetName())

			fmt.Fprintf(f, "# Android VM %q is saved as configuration only.\n", vm.GetName())
			fmt.Fprintf(f, "# Android Emulator runtime state, AVD data changes, guest IP addresses,\n")
			fmt.Fprintf(f, "# guest policy routing, and guest firewall state are not captured.\n")

			fmt.Fprintf(f, "clear vm config\n")

			if err := vm.WriteConfig(f); err != nil {
				return err
			}
		} else {
			return fmt.Errorf("namespace save does not support VM type %v for VM %q", vm.GetType(), vm.GetName())
		}

		fmt.Fprintf(f, "vm launch %v %q\n\n", vm.GetType(), vm.GetName())
	}

	if queueing {
		// This is needed in case queueing is enabled within the namespace
		// for which VMs will be queued for launching until "vm launch"
		// is called with no additional arguments.
		fmt.Fprintf(f, "vm launch\n")
	}
	fmt.Fprintf(f, "vm start all\n")
	fmt.Fprintf(f, "# the save process saves the VMs in a paused state, so do a stop/start\n")
	fmt.Fprintf(f, "shell sleep 10\n")
	fmt.Fprintf(f, "vm stop all\n")
	fmt.Fprintf(f, "vm start all\n")

	if err := f.Flush(); err != nil {
		return err
	}

	return out.Close()
}

// Start VMs matching target and setup interactions with namespace such as connecting
// them to the correct ron.Server.
func (ns *Namespace) Start(target string) error {
	// For each VM, start it if it's in a startable state.
	return ns.VMs.Apply(target, func(vm VM, wild bool) (bool, error) {
		var relaunch bool

		switch vm.GetState() {
		case VM_BUILDING:
			// first launch, set affinity
			if ns.affinityOn() {
				if err := ns.addAffinity(vm); err != nil {
					return true, err
				}
			}
		case VM_PAUSED:
			// always start paused
		case VM_QUIT, VM_ERROR:
			// only start quit or error when not wild
			if wild {
				return false, nil
			}
			relaunch = true
		case VM_RUNNING:
			// shouldn't start an already running vm
			if !wild {
				return true, errors.New("vm is already running")
			}

			return false, nil
		}

		startErr := vm.Start()
		if startErr != nil && vm.GetState() != VM_PAUSED {
			return true, startErr
		}

		// recovery needs the config, and a failed launch writes none. A PAUSED
		// VM has a process even if the start failed.
		if err := writeVMConfig(vm); err != nil {
			// don't propagate this error
			log.Warn("unable to update vm config for %v: %v", vm.GetID(), err)
		}

		// the new process has no affinity yet. The VM runs even if this fails.
		var affinityErr error
		if relaunch && ns.affinityOn() {
			affinityErr = ns.pinVM(vm)
		}

		if startErr != nil {
			return true, errors.Join(startErr, affinityErr)
		}

		if err := vm.Connect(ns.ccServer); err != nil {
			log.Warn("unable to connect to cc for vm %v: %v", vm.GetID(), err)
		}

		return true, affinityErr
	})
}

// clearCCMount ends each mount that s selects, even one that is still starting.
func (ns *Namespace) clearCCMount(s string) error {
	ns.stopCCStarts(s)

	var errs []error

	for uuid, mnt := range ns.listCCMounts() {
		if !mnt.matches(uuid, s) || !ns.startCCUnmount(uuid, mnt) {
			continue
		}

		if err := ns.unmountCC(uuid, mnt); err != nil {
			errs = append(errs, err)
		}
		ns.endCCMount(uuid)
	}

	return errors.Join(errs...)
}

// stopCCStarts ends each "cc mount" in progress that s selects. The guest of
// such a mount may never answer.
func (ns *Namespace) stopCCStarts(s string) {
	for uuid, start := range ns.markCCStarts(s) {
		ns.endUFS(uuid)
		<-start.done // short, because the mount has no server now
		ns.endCCMount(uuid)
	}
}

// unmountCC ends mnt, the mount of the VM with the UUID, and removes its record
// unless the unmount fails.
func (ns *Namespace) unmountCC(uuid string, mnt ccMount) error {
	if mnt.Path != "" {
		err := unmount(mnt.Path, 0)
		if errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.ENOENT) {
			log.Warn("%s is not mounted: %v", mnt.Path, err)
		} else if err != nil {
			err = fmt.Errorf("unable to unmount %s: %w", mnt.Path, err)
			log.Errorln(err)
			return err
		}
	}

	ns.disconnectCC(uuid, mnt)
	ns.delCCMount(uuid)
	return nil
}

// disconnectCC ends the UFS session of mnt, the mount of the VM with the UUID.
func (ns *Namespace) disconnectCC(uuid string, mnt ccMount) {
	// a VM that is not here was mounted from a remote host
	if ns.VMs.FindVM(uuid) == nil {
		return
	}

	if err := ns.ccServer.DisconnectUFS(uuid); err != nil {
		log.Error("unable to disconnect UFS for %s mount: %v", mnt.Name, err)
	}
}

// detachCCMounts ends all mounts when the namespace goes away, even a mount in
// use: nothing serves its files after that.
func (ns *Namespace) detachCCMounts() {
	for uuid, mnt := range ns.listCCMounts() {
		if !ns.startCCUnmount(uuid, mnt) {
			continue
		}

		// First, so that the unmount cannot wait for the guest. For a VM on another
		// host, only cliClearNamespace does this, with endRemoteCCMounts.
		ns.disconnectCC(uuid, mnt)
		if mnt.Path != "" {
			detachCCMount(mnt.Path)
		}

		ns.delCCMount(uuid)
		ns.endCCMount(uuid)
	}
}

// detachCCMount removes the mount at path, even if it is in use.
func detachCCMount(path string) {
	flags := syscall.MNT_DETACH
	if !ccMounted(path) {
		// the path may be a different mount now: do not detach it while in use
		flags = 0
	}
	if err := unmount(path, flags); err != nil {
		log.Error("unable to unmount %s: %v", path, err)
	}
}

// ccMountEscape escapes a path as the kernel does in its list of mounts.
var ccMountEscape = strings.NewReplacer(" ", `\040`, "\t", `\011`, "\n", `\012`, `\`, `\134`)

// ccMounted reports if the kernel has a 9p mount at path.
func ccMounted(path string) bool {
	path, err := filepath.Abs(path)
	if err != nil {
		return false
	}
	// resolve only the parent: a lookup of the mount can wait for the guest
	dir, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return false
	}
	path = ccMountEscape.Replace(filepath.Join(dir, filepath.Base(path)))

	mounts, err := os.ReadFile(containerMounts)
	if err != nil {
		log.Errorln(err)
		return false
	}

	return slices.ContainsFunc(strings.Split(string(mounts), "\n"), func(l string) bool {
		f := strings.Fields(l)
		return len(f) > 2 && f[1] == path && f[2] == "9p"
	})
}

// GetNamespace returns the active namespace.
func GetNamespace() *Namespace {
	namespaceLock.Lock()
	defer namespaceLock.Unlock()

	if namespace == DefaultNamespace {
		ensureDefaultNamespace()
	}

	return namespaces[namespace]
}

// ensureDefaultNamespace recreates the default namespace if it was cleared so
// that it always exists. Caller must hold namespaceLock.
func ensureDefaultNamespace() {
	if _, ok := namespaces[DefaultNamespace]; !ok {
		namespaces[DefaultNamespace] = NewNamespace(DefaultNamespace)
	}
}

// resolveNamespace returns the namespace a command must run in: the one tagged
// on the command itself, if any, otherwise the process-wide active namespace.
func resolveNamespace(c *minicli.Command) *Namespace {
	if c != nil && c.Namespace != "" {
		return GetOrCreateNamespace(c.Namespace)
	}

	ns := GetNamespace()
	if ns == nil && c != nil && c.Source == SourceMeshage {
		// a peer can send a command before main sets the active namespace
		return GetOrCreateNamespace(DefaultNamespace)
	}

	return ns
}

// checkNamespaceName accepts a reserved name if the namespace already exists:
// recovery can bring back one that an older version created.
func checkNamespaceName(name string) error {
	if !validName.MatchString(name) {
		return validNameErr
	}

	if (isReserved(name) || name == "." || name == "..") && !slices.Contains(ListNamespaces(), name) {
		return fmt.Errorf("`%s` is a reserved word -- cannot use for namespace name", name)
	}

	return nil
}

// GetOrCreateNamespace returns the specified namespace, creating one if it
// doesn't already exist.
func GetOrCreateNamespace(name string) *Namespace {
	namespaceLock.Lock()
	defer namespaceLock.Unlock()

	if _, ok := namespaces[name]; !ok {
		namespaces[name] = NewNamespace(name)
	}

	return namespaces[name]
}

// SetNamespace sets the active namespace
func SetNamespace(name string) error {
	namespaceLock.Lock()
	defer namespaceLock.Unlock()

	if name == "" {
		return errors.New("namespace name cannot be the empty string")
	}

	log.Debug("setting active namespace: %v", name)

	if name == namespace {
		log.Info("already in namespace: %v", name)
		return nil
	}

	// "clear namespace" can remove the namespace before it becomes active
	if _, ok := namespaces[name]; !ok && name != DefaultNamespace {
		namespaces[name] = NewNamespace(name)
	}

	namespace = name
	return nil
}

// DestroyNamespace destroys the namespace, or all namespaces for Wildcard. A
// namespace that cannot be destroyed stays, and does not stop the others.
func DestroyNamespace(name string) error {
	destroyed, err := destroyNamespaces(name)
	if destroyed && name == Wildcard {
		// teardown and nuke must not wait for a launch, which can hang
		writeVLANFiles()
	} else if destroyed {
		// this waits for a launch in another namespace, so do not hold namespaceLock
		writeVLANState()
	}

	return err
}

// destroyNamespaces destroys the namespaces for DestroyNamespace. It returns true
// if it destroyed any, even when it also returns an error.
func destroyNamespaces(name string) (destroyed bool, err error) {
	namespaceLock.Lock()
	defer namespaceLock.Unlock()

	var errs []error

	for n, ns := range namespaces {
		if n != name && name != Wildcard {
			continue
		}

		if err := ns.Destroy(); err != nil {
			if name != Wildcard {
				return destroyed, err
			}

			errs = append(errs, fmt.Errorf("namespace %v: %w", n, err))
			continue
		}

		destroyed = true

		// If we're deleting the currently active namespace, we should get out of
		// that namespace
		if namespace == n {
			log.Info("active namespace destroyed, switching to default namespace")
			namespace = DefaultNamespace
		}

		delete(namespaces, n)
	}

	if !destroyed && name != Wildcard {
		return false, fmt.Errorf("unknown namespace: %v", name)
	}

	return destroyed, errors.Join(errs...)
}

// ListNamespaces lists all the namespaces.
func ListNamespaces() []string {
	namespaceLock.Lock()
	defer namespaceLock.Unlock()

	ensureDefaultNamespace()

	res := []string{}
	for n := range namespaces {
		res = append(res, n)
	}

	// make sure the order is always the same
	sort.Strings(res)

	return res
}

// allNamespaces returns all the namespaces.
func allNamespaces() []*Namespace {
	namespaceLock.Lock()
	defer namespaceLock.Unlock()

	res := []*Namespace{}
	for _, ns := range namespaces {
		res = append(res, ns)
	}

	return res
}

// InfoNamespaces returns information about all namespaces
func InfoNamespaces() []NamespaceInfo {
	namespaceLock.Lock()
	defer namespaceLock.Unlock()

	ensureDefaultNamespace()

	res := []NamespaceInfo{}
	for _, n := range slices.Sorted(maps.Keys(namespaces)) {
		info := NamespaceInfo{
			Name:   n,
			Active: namespace == n,
		}

		for prefix, r := range vlans.GetRanges() {
			if prefix == n || (prefix == "" && n == DefaultNamespace) {
				info.MinVLAN = r.Min
				info.MaxVLAN = r.Max
			}
		}

		res = append(res, info)
	}

	return res
}

// NewHostStats populates HostStats with fields spanning all namespaces.
func NewHostStats() *HostStats {
	h := HostStats{
		Name: hostname,
	}

	var err error

	// compute fields that don't require namespaceLock
	h.CPUs = runtime.NumCPU()
	h.Load, err = hostLoad()
	if err != nil {
		log.Error("unable to compute load: %v", err)
	}
	h.MemTotal, h.MemUsed, err = hostStatsMemory()
	if err != nil {
		log.Error("unable to compute memory stats: %v", err)
	}
	h.RxBps, h.TxBps = bridges.BandwidthStats()
	h.Uptime, err = hostUptime()
	if err != nil {
		log.Error("unable to compute uptime: %v", err)
	}
	h.QEMU = hostQemuVersion()

	namespaceLock.Lock()
	defer namespaceLock.Unlock()

	// default is unlimited unless we find out otherwise
	h.Limit = -1

	for _, ns := range namespaces {
		cpu, mem, net := ns.VMs.Commit()
		h.CPUCommit += cpu
		h.MemCommit += mem
		h.NetworkCommit += net
		h.VMs += ns.VMs.Count()
		h.AndroidVMs += ns.VMs.CountTypeState(ANDROID, VM_KILLABLE)

		// update if limit is unlimited or we're not unlimited and we're less
		// than the previous limit
		v := ns.VMs.Limit()
		if h.Limit == -1 || (v != -1 && v < h.Limit) {
			h.Limit = v
		}
	}

	if h.Limit != -1 {
		// we add one here because if we say `vm config coschedule 0` then what
		// we really want is there to only be one VM on the host
		h.Limit += 1
	}

	return &h
}
