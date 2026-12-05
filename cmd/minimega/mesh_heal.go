package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/meshheal"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
	"github.com/sandia-minimega/minimega/v2/pkg/ranges"
)

var f_healfile = flag.String("healfile", "/etc/minimega/heal.json", "file that keeps the hosts that mesh heal watches")

// healInterval is the time between heal ticks.
const healInterval = 10 * time.Second

var healCLIHandlers = []minicli.Handler{
	{ // mesh heal
		HelpShort: "restart failed minimega peers from this node",
		HelpLong: `
Heal watches the hosts that this node deployed or that you named with "expect".
When such a host leaves the mesh, heal first dials it. If that does not bring
it back, heal starts minimega on it again over ssh, with -recover=true, and
dials it again. Heal never starts a second minimega on a host where one runs.
Heal is off until you run "mesh heal on".

	mesh heal on [user] [sudo]   start healing, ssh as user, optionally with sudo
	mesh heal off                stop healing
	mesh heal status             show the state of each host (JSON in the data)
	mesh heal retry <host>       try again on a host that is failed
	mesh heal pause <host>       leave a host alone, for example for maintenance
	mesh heal resume <host>      watch a paused host again
	mesh heal expect <hosts>     add hosts to watch, for example kn[1-3]
	mesh heal expect clear       forget all hosts

Heal needs ssh key login with no prompt, and sudo without a password if sudo
is used. "mesh heal on" asks the mesh if another node runs heal and refuses if
one does. After a host comes back, heal counts its VMs, warns when the count is
lower than before (state rejoined-empty), and puts the host back into its
namespaces. The hosts are kept in the file of the -healfile flag (default
/etc/minimega/heal.json). Heal commands run on this node only.`,
		Patterns: []string{
			"mesh heal <on,>",
			"mesh heal <on,> <user> [sudo,]",
			"mesh heal <off,>",
			"mesh heal <status,>",
			"mesh heal <retry,> <host>",
			"mesh heal <pause,> <host>",
			"mesh heal <resume,> <host>",
			"mesh heal <expect,> <hosts>",
		},
		Call: wrapSimpleCLI(cliMeshHeal),
	},
}

// healer is the heal service of this node. All of its fields except the
// funcs, which tests set before use, are guarded by mu.
type healer struct {
	list *meshheal.List
	m    *meshheal.Machine
	wg   sync.WaitGroup // action goroutines

	// Hooks. Tests replace them.
	now       func() time.Time
	meshNames func() []string
	dial      func(host string) error
	relaunch  func(ctx context.Context, h meshheal.Host, user string, sudo bool) (meshheal.ResultKind, error)
	path      func() string
	timeout   time.Duration
	// send runs a mesh query and returns the response text of each host.
	send func(query string, hosts []string, d time.Duration) (map[string]string, error)
	// nsOf lists the namespaces that have a mesh node as a host.
	nsOf func(mesh string) []string
	// nsAdd puts a mesh node into namespaces and returns warnings.
	nsAdd func(mesh string, names []string) []string

	ticks    atomic.Int64
	inflight atomic.Bool // a VM count query runs

	mu      sync.Mutex
	loaded  bool
	user    string
	sudo    bool
	stop    chan struct{} // nil when off
	done    chan struct{}
	cancels map[string]*running // running action of each host
	halted  bool                // off ran and start did not run since
}

func newHealer() *healer {
	cfg := meshheal.DefaultConfig()
	m := meshheal.New(cfg)
	m.Logf = func(format string, args ...any) { log.Info(format, args...) }
	m.Debugf = func(format string, args ...any) { log.Debug(format, args...) }

	return &healer{
		list:    &meshheal.List{},
		m:       m,
		cancels: map[string]*running{},
		now:     time.Now,
		meshNames: func() []string {
			var names []string
			for k := range meshageNode.Mesh() {
				names = append(names, k)
			}
			return names
		},
		dial:     func(host string) error { return meshageNode.Dial(host) },
		relaunch: healRelaunch,
		path:     func() string { return *f_healfile },
		send:     healMeshQuery,
		nsOf:     healNamespacesOf,
		nsAdd:    healNamespacesAdd,
		timeout:  cfg.PendingTimeout,
	}
}

// theHealer is the heal service of the process.
var theHealer = newHealer()

// load reads the host file once. A missing file gives no hosts, and heal
// stays off: it only runs after "mesh heal on". A file that cannot be read is
// an error, and the next call reads it again. Nothing may change or save the
// list until then, so the file that the operator edited is never overwritten.
func (h *healer) load() error {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.loaded {
		return nil
	}
	if err := h.list.Load(h.path()); err != nil {
		return fmt.Errorf("cannot read the heal file %v: %v (fix or remove it)", h.path(), err)
	}
	h.loaded = true
	return nil
}

// save writes the host file.
func (h *healer) save() error {
	if err := h.list.Save(h.path()); err != nil {
		log.Warn("heal: cannot write %v: %v", h.path(), err)
		return fmt.Errorf("cannot write the heal file: %v", err)
	}
	return nil
}

// recordDeploy notes hosts that deploy launch started. It writes the file
// only when heal is on or the file exists, so a node that never used heal
// writes nothing.
func (h *healer) recordDeploy(hosts, flags []string) {
	if err := h.load(); err != nil {
		log.Warn("heal: %v", err)
		return
	}
	if rej := h.list.RecordDeploy(hosts, flags); len(rej) > 0 {
		log.Warn("heal: ignored bad host names %v", rej)
	}
	if _, err := os.Stat(h.path()); h.isOn() || err == nil {
		h.save()
	}
}

// mapNames sets the mesh name of new hosts and saves the file when one
// changed.
func (h *healer) mapNames(names []string) {
	before := meshNamesOf(h.list.Snapshot())
	h.list.MapMesh(names)
	if meshNamesOf(h.list.Snapshot()) != before {
		h.save()
	}
}

func meshNamesOf(hosts []meshheal.Host) string {
	var s []string
	for _, x := range hosts {
		s = append(s, x.MeshName)
	}
	return strings.Join(s, ",")
}

// tick runs one heal step: it feeds the mesh view to the state machine and
// starts the actions that come back.
func (h *healer) tick() {
	names := h.meshNames()
	h.mapNames(names)

	present := make(map[string]int, len(names))
	for _, n := range names {
		present[n] = -1 // VM count unknown
	}

	h.mu.Lock()
	user, sudo := h.user, h.sudo
	h.mu.Unlock()

	acts := h.m.Tick(h.now(), h.list.Snapshot(), present)
	h.refresh(present)

	for _, a := range acts {
		h.wg.Add(1)
		go func() {
			defer h.wg.Done()
			h.exec(a, user, sudo)
		}()
	}
}

// running is the cancel func of one action. The pointer tells two actions of
// the same host apart.
type running struct{ cancel context.CancelFunc }

// begin starts the bookkeeping of one action. It reports false when the host
// must be left alone now: off ran, the host is not in the list or it is
// paused. Pause, clear and off end the context, so a running action stops at
// its next ssh command. The caller must call the returned func.
func (h *healer) begin(sshName string) (host meshheal.Host, ctx context.Context, end func(), ok bool) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.halted {
		return host, nil, nil, false
	}
	for _, x := range h.list.Snapshot() {
		if x.SSHName != sshName || x.Paused {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), h.timeout)
		me := &running{cancel}
		h.cancels[sshName] = me
		return x, ctx, func() {
			cancel()
			h.mu.Lock()
			if h.cancels[sshName] == me {
				delete(h.cancels, sshName)
			}
			h.mu.Unlock()
		}, true
	}
	return host, nil, nil, false
}

// cancel ends the running action of a host, or of all hosts when host is "".
func (h *healer) cancel(host string) {
	h.mu.Lock()
	defer h.mu.Unlock()

	for name, r := range h.cancels {
		if host == "" || host == name {
			r.cancel()
		}
	}
}

// dialHost dials the mesh name of a host, and the ssh name when that fails:
// the ssh name can be an alias that mesh dial cannot use.
func (h *healer) dialHost(a meshheal.Action) error {
	err := h.dial(a.MeshName)
	if err != nil && a.MeshName != a.Host {
		err = h.dial(a.Host)
	}
	return err
}

// exec runs one action and reports the result. It never blocks the loop.
func (h *healer) exec(a meshheal.Action, user string, sudo bool) {
	r := meshheal.Result{Seq: a.Seq}

	host, ctx, end, ok := h.begin(a.Host)
	if !ok {
		// Pause, clear or off came after the action was planned.
		log.Info("heal: %s skipped, heal is off or the host is paused or gone", a.Host)
		return
	}
	defer end()

	switch a.Kind {
	case meshheal.ActionDial:
		err := h.dialHost(a)
		r.Kind = meshheal.DialOK
		if err != nil {
			r.Kind, r.Err = meshheal.DialErr, err.Error()
			log.Info("heal: dial %s err", a.Host)
		} else {
			log.Info("heal: dial %s ok", a.Host)
		}

	case meshheal.ActionRelaunch:
		kind, err := h.relaunch(ctx, host, user, sudo)
		r.Kind = kind
		if err != nil {
			r.Err = err.Error()
		}
	}

	h.m.Result(h.now(), a.Host, r)
}

// start turns heal on.
func (h *healer) start(user string, sudo bool) error {
	if err := h.load(); err != nil {
		return err
	}

	if h.isOn() {
		return errors.New("heal is already on")
	}
	if user != "" && !meshheal.ValidName(user) {
		return fmt.Errorf("bad user name %q", user)
	}
	// The query takes time, so it runs before the lock.
	if other := h.otherHealer(); other != "" {
		return fmt.Errorf("heal already runs on %v", other)
	}

	h.mu.Lock()
	if h.stop != nil {
		h.mu.Unlock()
		return errors.New("heal is already on")
	}
	h.user, h.sudo = user, sudo
	stop, done := make(chan struct{}), make(chan struct{})
	h.stop, h.done = stop, done
	h.halted = false
	h.mu.Unlock()

	// The file now exists, so deploy launch keeps it up to date.
	h.save()
	h.tick()
	go func() {
		defer close(done)
		t := time.NewTicker(healInterval)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				h.tick()
			}
		}
	}()
	return nil
}

// off turns heal off, waits for the loop to end and ends running actions.
func (h *healer) off() error {
	h.mu.Lock()
	stop, done := h.stop, h.done
	h.stop, h.done = nil, nil
	h.halted = true
	h.mu.Unlock()

	if stop == nil {
		return errors.New("heal is already off")
	}
	close(stop)
	<-done
	h.cancel("")
	// A new start must not act on old timers, failed states or attempts.
	h.m.Reset()
	return nil
}

// rows returns the status rows. When heal is off, every host shows "off".
func (h *healer) rows() ([]meshheal.Row, error) {
	if err := h.load(); err != nil {
		return nil, err
	}

	h.mu.Lock()
	on := h.stop != nil
	h.mu.Unlock()

	if on {
		return h.m.Status(), nil
	}
	var rows []meshheal.Row
	for _, x := range h.list.Snapshot() {
		rows = append(rows, meshheal.Row{Host: x.SSHName, State: "off", Source: x.Source})
	}
	return rows, nil
}

// retry lets a failed host act again.
func (h *healer) retry(host string) error {
	if err := h.load(); err != nil {
		return err
	}
	if !h.m.Retry(h.now(), host) {
		return fmt.Errorf("%v is not failed", host)
	}
	return nil
}

// expect adds hosts to the list.
func (h *healer) expect(hosts []string) error {
	if err := h.load(); err != nil {
		return err
	}
	rej := h.list.Expect(hosts)
	if err := h.save(); err != nil {
		return err
	}
	if len(rej) > 0 {
		return fmt.Errorf("bad host names: %v", rej)
	}
	return nil
}

// clear empties the list.
func (h *healer) clear() error {
	if err := h.load(); err != nil {
		return err
	}
	h.list.Clear()
	h.cancel("")
	return h.save()
}

// healRecordDeploy is the hook of deploy launch.
func healRecordDeploy(hosts, flags []string) {
	theHealer.recordDeploy(hosts, flags)
}

func cliMeshHeal(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	// heal acts on the head node only
	if c.Source == SourceMeshage {
		return fmt.Errorf("cannot run `%s` via meshage", c.Original)
	}
	h := theHealer

	switch {
	case c.BoolArgs["on"]:
		return h.start(c.StringArgs["user"], c.BoolArgs["sudo"])
	case c.BoolArgs["off"]:
		return h.off()
	case c.BoolArgs["status"]:
		rows, err := h.rows()
		if err != nil {
			return err
		}
		resp.Header = []string{"host", "state", "missing-since", "attempts", "last-attempt", "last-error", "source"}
		for _, r := range rows {
			resp.Tabular = append(resp.Tabular, []string{
				r.Host, string(r.State), healTime(r.MissingSince), strconv.Itoa(r.Attempts),
				healTime(r.LastAttempt), r.LastError, r.Source,
			})
		}
		resp.Data = rows
		return nil
	case c.BoolArgs["pause"], c.BoolArgs["resume"]:
		return h.pause(c.StringArgs["host"], c.BoolArgs["pause"])
	case c.BoolArgs["retry"]:
		return h.retry(c.StringArgs["host"])
	case c.BoolArgs["expect"]:
		// "clear" is the one name that cannot be expected
		if c.StringArgs["hosts"] == "clear" {
			return h.clear()
		}
		hosts, err := ranges.SplitList(c.StringArgs["hosts"])
		if err != nil {
			return err
		}
		return h.expect(hosts)
	}
	return errors.New("unknown heal command")
}

// healTime formats a time for the status table. A zero time is empty.
func healTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Format(time.RFC3339)
}
