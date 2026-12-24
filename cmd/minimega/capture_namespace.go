// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"
	"fmt"
	"maps"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"

	"github.com/sandia-minimega/minimega/v2/internal/bridge"
	"github.com/sandia-minimega/minimega/v2/internal/meshage"
	"github.com/sandia-minimega/minimega/v2/internal/nscapture"
	"github.com/sandia-minimega/minimega/v2/internal/pcapfile"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

const (
	nsCaptureTick       = 50 * time.Millisecond
	nsCaptureAckPeriod  = 100 * time.Millisecond
	nsCaptureStatsCheck = 10 * time.Second
	nsCaptureMaxSnapLen = 65535 // a member batch keeps room for one record of this size
	nsCaptureInboxSize  = 1024
)

// Tests make these shorter.
var (
	nsCaptureStopWait    = 15 * time.Second // the head waits this long for the final batches
	nsCaptureStopGrace   = 5 * time.Second  // after that, for the end of the file
	nsCaptureDestroyWait = 5 * time.Second  // the wait for the member captures of a namespace
	nsCaptureReconcile   = 2 * time.Second
)

// nsRunCommands runs the mesh commands of a start. nsPeers returns the other
// nodes of the mesh. Tests replace them.
var (
	nsRunCommands = runCommands
	nsPeers       = func() []string {
		if meshageNode == nil {
			return nil
		}
		return meshageNode.BroadcastRecipients()
	}
)

// nsCaptureHeader is the header of the capture pcap namespace listing.
var nsCaptureHeader = []string{
	"id", "member", "bridge", "state", "ports", "packets", "bytes", "kdrops", "pdrops", "qdrops", "lost", "late",
	"lag", "skew", "size", "path", "vlans", "filter", "start", "error",
}

var (
	// nsCaptureInbox holds batches for the head, nsCaptureControls holds acks
	// and stops for members. The mesh mux never blocks on them.
	nsCaptureInbox    = make(chan *nscapture.Batch, 1024)
	nsCaptureControls = make(chan nscapture.Control, 1024)

	nsCaptureDropped atomic.Uint64
	nsCaptureDropLog atomic.Int64

	nsHeads   = &headRegistry{m: map[string]map[int]*headCapture{}, next: map[string]int{}}
	nsMembers = &memberRegistry{m: map[memberKey]*memberCapture{}}

	// nsUnknownAcks counts the Unknown acks that nsCaptureDispatcher sends.
	// Tests wait for them.
	nsUnknownAcks sync.WaitGroup
)

func init() {
	go nsCaptureDispatcher()
	go nsCaptureControlLoop()
}

// nsCaptureDeliver queues a mesh message for the capture code without
// blocking. It reports whether m was a capture message.
func nsCaptureDeliver(m *meshage.Message) bool {
	switch body := m.Body.(type) {
	case nscapture.Batch:
		select {
		case nsCaptureInbox <- &body:
		default:
			nsCaptureDrop("batch")
		}
	case nscapture.Control:
		select {
		case nsCaptureControls <- body:
		default:
			nsCaptureDrop("control")
		}
	default:
		return false
	}

	return true
}

// nsCaptureDrop counts a dropped message and logs at most once per 5 s.
func nsCaptureDrop(what string) {
	n := nsCaptureDropped.Add(1)

	now := time.Now().UnixNano()
	if last := nsCaptureDropLog.Load(); now-last > int64(5*time.Second) && nsCaptureDropLog.CompareAndSwap(last, now) {
		log.Warn("namespace capture: dropped a %v message, %v in total", what, n)
	}
}

// nsSender sends capture messages over the mesh, or in process to this host.
type nsSender struct{}

// nsCaptureSender sends the host-level final batches. Tests replace it.
var nsCaptureSender nscapture.Sender = nsSender{}

// nsHeadSender sends the acks and stops of the head captures. Tests replace it.
var nsHeadSender nscapture.Sender = nsSender{}

func (nsSender) Send(host string, body interface{}) error {
	if host == hostname {
		switch v := body.(type) {
		case nscapture.Batch:
			nsCaptureInbox <- &v
		case nscapture.Control:
			nsCaptureControls <- v
		}
		return nil
	}

	if meshageNode == nil {
		return errors.New("meshage is not running")
	}

	recipients, err := meshageNode.Set([]string{host}, body)
	if err != nil {
		return err
	}
	if len(recipients) == 0 {
		return fmt.Errorf("no route to %v", host)
	}

	return nil
}

// nsCaptureOptions are the options of a namespace capture.
type nsCaptureOptions struct {
	vlans     []string // as given
	vlanIDs   []int
	bridges   []string
	vms       []string
	filter    string
	snaplen   uint32
	format    string
	attribute string
	names     bool
	window    time.Duration
	maxSize   int64
	head      string
	id        int
	token     uint64
	gen       uint64 // start of the member; 0 for the first start
}

var nsCaptureInternal = map[string]bool{"head": true, "id": true, "token": true, "gen": true}

// nsFilterOK reports whether f is printable ASCII without a quote or a
// backslash, so that it passes the mesh as one quoted item.
func nsFilterOK(f string) bool {
	for _, r := range f {
		if r < 0x20 || r > 0x7e || r == '"' || r == '\\' {
			return false
		}
	}

	return true
}

func parseNSCaptureOptions(ns *Namespace, opts []string, internal bool) (nsCaptureOptions, error) {
	base := ns.captures.newPcapConfig()
	o := nsCaptureOptions{
		filter:    base.Filter,
		snaplen:   base.SnapLen,
		format:    base.Format,
		attribute: nscapture.AttributePort,
		names:     true,
		window:    nscapture.DefaultWindow,
	}
	if o.snaplen == 0 {
		o.snaplen = bridge.DefaultSnapLen
	}

	seen := map[string]bool{}

	for _, opt := range opts {
		k, v, ok := strings.Cut(opt, "=")
		if !ok || k == "" {
			return o, fmt.Errorf("invalid option %q: use key=value", opt)
		}
		if seen[k] {
			return o, fmt.Errorf("option %v is given more than once", k)
		}
		seen[k] = true

		if nsCaptureInternal[k] && !internal {
			return o, fmt.Errorf("internal option: %v", k)
		}

		if v == "" && k != "filter" {
			return o, fmt.Errorf("option %v needs a value", k)
		}

		var err error

		switch k {
		case "ports":
			if v != bridge.PortsEdge {
				return o, errors.New("only ports=edge is supported")
			}
		case "vlans":
			for _, s := range strings.Split(v, ",") {
				if s != "" {
					o.vlans = append(o.vlans, s)
				}
			}
			o.vlanIDs, err = parseCaptureVLANs(ns.Name, v)
		case "bridges":
			o.bridges, err = splitCaptureNames(k, v)
		case "vms":
			o.vms, err = splitCaptureNames(k, v)
		case "filter":
			if !nsFilterOK(v) {
				return o, errors.New("filter must be printable ASCII without \" or \\")
			}
			o.filter = v
		case "snaplen":
			var n uint64
			n, err = strconv.ParseUint(v, 10, 32)
			if err != nil || n < bridge.MinSnapLen || n > nsCaptureMaxSnapLen {
				return o, fmt.Errorf("snaplen must be from %v to %v", bridge.MinSnapLen, nsCaptureMaxSnapLen)
			}
			o.snaplen = uint32(n)
		case "format":
			err = bridge.ValidateFormat(v)
			o.format = v
		case "attribute":
			if v != nscapture.AttributePort && v != nscapture.AttributeStream {
				return o, errors.New("attribute must be port or stream")
			}
			o.attribute = v
		case "names":
			o.names, err = strconv.ParseBool(v)
		case "window":
			o.window, err = time.ParseDuration(v)
			if err == nil && (o.window < nscapture.MinWindow || o.window > nscapture.MaxWindow) {
				err = fmt.Errorf("window must be from %v to %v", nscapture.MinWindow, nscapture.MaxWindow)
			}
		case "maxsize":
			o.maxSize, err = bridge.ParseSize(v)
		case "head":
			o.head = v
		case "id":
			o.id, err = strconv.Atoi(v)
		case "token":
			o.token, err = strconv.ParseUint(v, 10, 64)
		case "gen":
			o.gen, err = strconv.ParseUint(v, 10, 64)
		default:
			return o, fmt.Errorf("unknown option: %v", k)
		}

		if err != nil {
			return o, fmt.Errorf("invalid option %v: %v", k, err)
		}
	}

	if o.snaplen > nsCaptureMaxSnapLen {
		return o, fmt.Errorf("namespace snaplen %v is more than %v, the maximum for namespace captures; give snaplen=<size>", o.snaplen, nsCaptureMaxSnapLen)
	}

	if o.format != pcapfile.FormatPcapng && (seen["attribute"] || seen["names"]) {
		return o, errors.New("attribute= and names= need format=pcapng")
	}

	if err := bridge.ValidateFilter(o.filter, o.snaplen); err != nil {
		return o, err
	}

	if internal && (o.head == "" || !seen["id"] || !seen["token"]) {
		return o, errors.New("missing internal option head=, id= or token=")
	}

	return o, nil
}

// memberArgs returns the options for the members.
func (o nsCaptureOptions) memberArgs() []string {
	args := []string{
		"snaplen=" + strconv.FormatUint(uint64(o.snaplen), 10),
		"head=" + o.head,
		"id=" + strconv.Itoa(o.id),
		"token=" + strconv.FormatUint(o.token, 10),
	}

	// send the format and the filter even when empty, so that the defaults of
	// a member namespace do not replace them
	format := o.format
	if format == "" {
		format = pcapfile.FormatPcap
	}
	args = append(args, "format="+format, "filter="+o.filter)

	if o.format == pcapfile.FormatPcapng {
		args = append(args, "attribute="+o.attribute)
	}

	if len(o.vlanIDs) > 0 {
		var vs []string
		for _, v := range o.vlanIDs {
			vs = append(vs, strconv.Itoa(v))
		}
		args = append(args, "vlans="+strings.Join(vs, ","))
	}
	if len(o.bridges) > 0 {
		args = append(args, "bridges="+strings.Join(o.bridges, ","))
	}
	if len(o.vms) > 0 {
		args = append(args, "vms="+strings.Join(o.vms, ","))
	}
	if o.gen > 0 {
		args = append(args, "gen="+strconv.FormatUint(o.gen, 10))
	}

	return args
}

// argEscaper writes only the escapes that minicli reads. strconv.Quote also
// writes escapes such as \u00a0, which do not compile.
var argEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\r", `\r`, "\n", `\n`, "\t", `\t`)

// forceQuoteArg quotes an argument for a command string.
func forceQuoteArg(s string) string {
	return `"` + argEscaper.Replace(s) + `"`
}

// quoteArg quotes an argument for a command string when it needs quotes.
func quoteArg(s string) string {
	if s == "" || strings.ContainsAny(s, "\"'\\#") || strings.ContainsFunc(s, unicode.IsSpace) {
		return forceQuoteArg(s)
	}

	return s
}

// quoteArgs returns the arguments with a space between them, each quoted when it
// needs quotes.
func quoteArgs[T fmt.Stringer](args []T) string {
	res := make([]string, len(args))
	for i, a := range args {
		res[i] = quoteArg(a.String())
	}

	return strings.Join(res, " ")
}

// ---------------------------------------------------------------- head

type headRegistry struct {
	mu   sync.Mutex
	m    map[string]map[int]*headCapture
	next map[string]int
}

type headCapture struct {
	ns    string
	id    int
	token uint64
	opts  nsCaptureOptions
	path  string
	start time.Time

	file    *os.File
	release func()
	merger  *nscapture.Merger

	inbox   chan *nscapture.Batch
	hostOps chan hostOp
	stop    chan struct{}
	done    chan struct{}
	late    chan struct{} // closed when the capture did not stop in time

	stopOnce sync.Once
	lateOnce sync.Once
	sends    sync.WaitGroup // the goroutines of spawn

	mu      sync.Mutex
	hosts   []string
	silent  []string          // sorted hosts that gave no response to their last start
	gens    map[string]uint64 // start of the member of each host
	lastGen uint64
	state   string
	err     string
	streams []nscapture.StreamStatus
	sum     nscapture.StreamStatus
	size    int64
	acks    map[string]nscapture.Control
}

// hostOp tells the merger of a capture that ns add-hosts added a host, or
// that ns del-hosts removed it.
type hostOp struct {
	host string
	add  bool
	gen  uint64
}

// hostOp gives op to the merger and waits until the merger has it. It does not
// wait for a capture that did not stop in time: its file can block the merger.
func (c *headCapture) hostOp(op hostOp) {
	select {
	case c.hostOps <- op:
	case <-c.done:
	case <-c.late:
	}
}

func (r *headRegistry) add(c *headCapture) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.m[c.ns] == nil {
		r.m[c.ns] = map[int]*headCapture{}
	}
	r.m[c.ns][c.id] = c
}

func (r *headRegistry) nextID(ns string) int {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.next[ns]++
	return r.next[ns]
}

func (r *headRegistry) get(ns string, id int) *headCapture {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.m[ns][id]
}

func (r *headRegistry) remove(ns string, id int) {
	r.mu.Lock()
	defer r.mu.Unlock()

	delete(r.m[ns], id)
}

// list returns the captures of ns, sorted by ID.
func (r *headRegistry) list(ns string) []*headCapture {
	r.mu.Lock()
	defer r.mu.Unlock()

	var res []*headCapture
	for _, c := range r.m[ns] {
		res = append(res, c)
	}
	sort.Slice(res, func(i, j int) bool { return res[i].id < res[j].id })

	return res
}

// nsCaptureDispatcher gives each batch to its capture, or answers that the
// head does not know the capture. A capture that ended is not known, also when it
// is still in nsHeads: the stop to its member can be lost.
func nsCaptureDispatcher() {
	for b := range nsCaptureInbox {
		c := nsHeads.get(b.Namespace, b.ID)
		if c == nil || c.ended() || b.Head != hostname || b.Token != c.token {
			host, ctrl := b.Host, nscapture.Control{
				Op: nscapture.OpAck, Namespace: b.Namespace, Head: b.Head, ID: b.ID, Token: b.Token, Gen: b.Gen,
				Bridge: b.Bridge, Unknown: true,
			}
			nsUnknownAcks.Add(1)
			go func() {
				defer nsUnknownAcks.Done()
				nsSender{}.Send(host, ctrl)
			}()
			continue
		}

		b.SentAt = time.Now().UnixNano() // reuse as the receive time

		select {
		case c.inbox <- b:
		default:
			nsCaptureDrop("batch")
		}
	}
}

func (c *headCapture) setState(state, err string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	switch c.state {
	case nscapture.StateStopped, nscapture.StateFailed, nscapture.StateFull:
		return
	}

	// a delete can stop a capture that still starts
	if state == nscapture.StateRunning && c.state == nscapture.StateStopping {
		return
	}

	c.state = state
	if err != "" && c.err == "" {
		c.err = err
	}
}

// failFile marks the capture failed with an error of the file. It also
// replaces the state full, because the file is not complete.
func (c *headCapture) failFile(err error) {
	log.Error("namespace capture %v of %v: %v", c.id, c.ns, err)

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.state != nscapture.StateFailed {
		c.state, c.err = nscapture.StateFailed, err.Error()
	}
}

// failure returns the error of a failed capture, or nil.
func (c *headCapture) failure() error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.state != nscapture.StateFailed {
		return nil
	}
	return errors.New(c.err)
}

func (c *headCapture) getHosts() []string {
	c.mu.Lock()
	defer c.mu.Unlock()

	return append([]string(nil), c.hosts...)
}

// run merges the batches until the capture stops, then closes the file.
func (c *headCapture) run() {
	defer close(c.done)

	tick := time.NewTicker(nsCaptureTick)
	defer tick.Stop()

	ackTick := time.NewTicker(nsCaptureAckPeriod)
	defer ackTick.Stop()

	var stopping bool
	var stopDeadline time.Time

	// stop is nil after the first receive: a closed channel is always ready
	stop := c.stop

	for {
		select {
		case b := <-c.inbox:
			seq, ok := c.merger.Add(b)
			if ok && b.Bridge != "" {
				c.mu.Lock()
				c.acks[b.Host+"/"+b.Bridge] = c.ack(b, seq)
				c.mu.Unlock()
			} else if !ok && c.merger.Stale(b) {
				// the stop to this member can be lost; the Unknown ack also stops it
				ctrl := nscapture.Control{
					Op: nscapture.OpAck, Namespace: c.ns, Head: hostname, ID: c.id, Token: c.token, Gen: b.Gen,
					Bridge: b.Bridge, Unknown: true,
				}
				c.spawn(func() { nsHeadSender.Send(b.Host, ctrl) })
			}
		case op := <-c.hostOps:
			if op.add {
				c.merger.AddHost(op.host, op.gen)
			} else {
				c.merger.ForgetHost(op.host)
			}
			c.mu.Lock()
			for key := range c.acks {
				if strings.HasPrefix(key, op.host+"/") {
					delete(c.acks, key)
				}
			}
			c.mu.Unlock()
		case <-tick.C:
			c.merger.Tick()
		case <-ackTick.C:
			c.sendAcks()
		case <-stop:
			stop = nil
			if !stopping {
				stopping = true
				stopDeadline = time.Now().Add(nsCaptureStopWait)
				c.sendStop()
			}
		}

		if !stopping && (c.merger.Full() || c.merger.Err() != nil) {
			if c.merger.Full() {
				c.setState(nscapture.StateFull, fmt.Sprintf("file reached maxsize %v", c.opts.maxSize))
			} else {
				c.setState(nscapture.StateFailed, c.merger.Err().Error())
			}
			stopping = true
			stopDeadline = time.Now().Add(nsCaptureStopWait)
			c.sendStop()
		}

		c.snapshot()

		if stopping && (c.merger.Done(c.getHosts()) || time.Now().After(stopDeadline)) {
			break
		}
	}

	// take the batches that arrived with the last ones
	for {
		select {
		case b := <-c.inbox:
			c.merger.Add(b)
			continue
		default:
		}
		break
	}

	err := c.merger.Finish(c.getHosts())
	// a file that is not a regular file, such as /dev/null, has no sync
	if err2 := c.file.Sync(); err == nil && !errors.Is(err2, syscall.EINVAL) {
		err = err2
	}
	if err2 := c.file.Close(); err == nil {
		err = err2
	}
	c.release()

	if err != nil {
		c.failFile(err)
	}
	c.setState(nscapture.StateStopped, "")
	c.snapshot()

	log.Info("namespace capture %v of %v ended", c.id, c.ns)
}

// ack returns the ack for batch b, when the merger has every batch of the
// stream up to seq.
func (c *headCapture) ack(b *nscapture.Batch, seq uint64) nscapture.Control {
	// the skew estimate needs the receive time of batch seq
	recv := b.SentAt
	if seq != b.Seq {
		recv = 0
	}

	return nscapture.Control{
		Op: nscapture.OpAck, Namespace: c.ns, Head: hostname, ID: c.id, Token: c.token, Gen: b.Gen,
		Bridge: b.Bridge, Seq: seq, HeadRecv: recv,
	}
}

// sendAcks sends the latest ack of each stream, in a goroutine so that a slow
// mesh never blocks the merger.
func (c *headCapture) sendAcks() {
	window := nscapture.DefaultAckLimit
	if len(c.inbox) > nsCaptureInboxSize/2 || c.merger.HeapBytes() > nscapture.MemoryCap*3/4 {
		window = nscapture.SlowAckLimit
	}

	c.mu.Lock()
	acks := c.acks
	c.acks = map[string]nscapture.Control{}
	c.mu.Unlock()

	if len(acks) == 0 {
		return
	}

	c.spawn(func() {
		for key, a := range acks {
			a.Window = window
			a.HeadSend = time.Now().UnixNano()
			host, _, _ := strings.Cut(key, "/")
			if err := nsHeadSender.Send(host, a); err != nil {
				log.Debug("namespace capture %v: ack to %v: %v", c.id, host, err)
			}
		}
	})
}

// sendStop sends OpStop to every host that accepted the start, and to the silent
// hosts, whose member can start late.
func (c *headCapture) sendStop() {
	c.mu.Lock()
	gens := map[string]uint64{}
	for _, host := range slices.Concat(c.hosts, c.silent) {
		gens[host] = c.gens[host]
	}
	c.mu.Unlock()

	for host, gen := range gens {
		c.sendStopTo(host, gen)
	}
}

// sendStopTo sends OpStop to the member of host with the start gen. It does
// not wait.
func (c *headCapture) sendStopTo(host string, gen uint64) {
	ctrl := nscapture.Control{Op: nscapture.OpStop, Namespace: c.ns, Head: hostname, ID: c.id, Token: c.token, Gen: gen}
	c.spawn(func() {
		if err := nsHeadSender.Send(host, ctrl); err != nil {
			log.Warn("namespace capture %v: stop to %v: %v", c.id, host, err)
		}
	})
}

// spawn runs a send f in a goroutine that waitSends waits for. The capture
// does not wait for it: a send is fire-and-forget.
func (c *headCapture) spawn(f func()) {
	c.sends.Add(1)
	go func() {
		defer c.sends.Done()
		f()
	}()
}

// waitSends waits for the sends of spawn. Tests call it after the capture
// ended and left nsHeads, so that no send starts while it waits.
func (c *headCapture) waitSends() {
	c.sends.Wait()
}

func (c *headCapture) snapshot() {
	streams, sum := c.merger.Status()
	size := c.merger.Size()

	c.mu.Lock()
	defer c.mu.Unlock()

	c.streams, c.sum, c.size = streams, sum, size

	if c.state == nscapture.StateRunning {
		for _, s := range streams {
			if s.State == nscapture.StateStalled {
				c.state = nscapture.StateStalled
			}
		}
	} else if c.state == nscapture.StateStalled {
		stalled := false
		for _, s := range streams {
			stalled = stalled || s.State == nscapture.StateStalled
		}
		if !stalled {
			c.state = nscapture.StateRunning
		}
	}
}

// requestStop tells the capture to stop and waits at most wait.
func (c *headCapture) requestStop(wait time.Duration) {
	c.signalStop()
	c.waitStop(time.Now().Add(wait))
}

// signalStop tells the capture to stop. It does not wait.
func (c *headCapture) signalStop() {
	c.setState(nscapture.StateStopping, "")
	c.stopOnce.Do(func() {
		// a write to a FIFO that nobody reads has no end; a regular file has no deadline.
		// The write ends before a delete stops waiting, so the delete has its error.
		c.file.SetWriteDeadline(time.Now().Add(nsCaptureStopWait + nsCaptureStopGrace/2))
		close(c.stop)
	})
}

// stopAsked reports whether signalStop was called.
func (c *headCapture) stopAsked() bool {
	select {
	case <-c.stop:
		return true
	default:
		return false
	}
}

// ended reports whether the capture ended.
func (c *headCapture) ended() bool {
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}

// waitStop waits until the capture stops, at most until deadline. It reports
// whether the capture stopped.
func (c *headCapture) waitStop(deadline time.Time) bool {
	select {
	case <-c.done:
		return true
	case <-time.After(time.Until(deadline)):
	}

	// when both were ready, select took one of them at random
	if c.ended() {
		return true
	}

	c.lateOnce.Do(func() { close(c.late) })
	log.Warn("namespace capture %v of %v did not stop in time", c.id, c.ns)
	return false
}

func durString(d time.Duration, round time.Duration) string {
	return d.Round(round).String()
}

// rows returns the listing rows of the capture: the summary, then the streams.
func (c *headCapture) rows() [][]string {
	c.mu.Lock()
	defer c.mu.Unlock()

	u := func(v uint64) string { return strconv.FormatUint(v, 10) }
	id := strconv.Itoa(c.id)

	res := [][]string{{
		id, "", "", c.state, strconv.Itoa(c.sum.Ports), u(c.sum.Packets), u(c.sum.Bytes), u(c.sum.KDrops),
		u(c.sum.PDrops), u(c.sum.QDrops), u(c.sum.Lost), u(c.sum.Late), durString(c.sum.Lag, time.Millisecond), "",
		strconv.FormatInt(c.size, 10), c.path, strings.Join(c.opts.vlans, ","), c.opts.filter,
		c.start.UTC().Format(time.RFC3339), c.err,
	}}

	streams := slices.Clone(c.streams)
	for _, host := range c.silent {
		streams = append(streams, nscapture.StreamStatus{Host: host, State: nscapture.StateFailed, Error: "no response"})
	}
	slices.SortStableFunc(streams, func(a, b nscapture.StreamStatus) int { return strings.Compare(a.Host, b.Host) })

	for _, s := range streams {
		res = append(res, []string{
			id, s.Host, s.Bridge, s.State, strconv.Itoa(s.Ports), u(s.Packets), u(s.Bytes), u(s.KDrops),
			u(s.PDrops), u(s.QDrops), u(s.Lost), u(s.Late), durString(s.Lag, time.Millisecond),
			durString(s.Skew, time.Microsecond), "", "", "", "", "", s.Error,
		})
	}

	return res
}

// nsNoResponse has the errors of mesh send for a host that did not answer.
var nsNoResponse = []string{"timed out", "left the mesh before it answered"}

// nsCaptureAsk runs command(to), a mesh send to peers. to has all the peers, in the
// form of mesh send. It returns the error of each peer that answered, which is empty
// for a success. The log has the reason for each other peer that has a route.
func nsCaptureAsk(to string, peers []string, command func(to string) *minicli.Command) map[string]string {
	answers := map[string]string{}

	ask := func(to string) bool {
		ok := true
		for resps := range nsRunCommands(command(to)) {
			for _, resp := range resps {
				if resp.Host == hostname {
					log.Warn("namespace capture: mesh send to %v: %v", to, strings.TrimSpace(resp.Error))
					ok = false
				} else if slices.Contains(nsNoResponse, resp.Error) {
					log.Warn("namespace capture: no response from %v: %v", resp.Host, resp.Error)
				} else {
					answers[resp.Host] = resp.Error
				}
			}
		}
		return ok
	}

	if ask(to) || len(peers) < 2 {
		return answers
	}

	// one host that cannot be reached hides the answers of all, so ask each host alone
	for _, p := range peers {
		ask(strconv.Quote(p))
		if strings.Contains(answers[p], nsAlreadyRuns) {
			answers[p] = "" // the first mesh send started its member
		}
	}

	return answers
}

// nsCaptureVersionGate refuses a start when a mesh node does not know the
// namespace capture: an old node closes its mesh connection on the new
// message types. It ignores a node that does not answer.
func nsCaptureVersionGate() error {
	peers := nsPeers()
	if len(peers) == 0 {
		return nil
	}

	answers := nsCaptureAsk(Wildcard, peers, func(to string) *minicli.Command {
		cmd := minicli.MustCompilef("mesh send %v capture pcap namespace", to)
		cmd.SetRecord(false)
		return cmd
	})

	var bad []string
	for host, err := range answers {
		if err != "" {
			bad = append(bad, host)
		}
	}

	if len(bad) > 0 {
		sort.Strings(bad)
		return fmt.Errorf("mesh nodes %v do not support namespace captures; every node, relays included, must support them", strings.Join(bad, ", "))
	}

	return nil
}

// cliNSCaptureStart starts a namespace capture on the head.
func cliNSCaptureStart(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	fname := c.StringArgs["filename"]
	if err := checkCaptureFilename(fname); err != nil {
		return err
	}

	o, err := parseNSCaptureOptions(ns, c.ListArgs["option"], false)
	if err != nil {
		return err
	}

	if err := nsCaptureVersionGate(); err != nil {
		return err
	}

	o.head = hostname
	o.id = nsHeads.nextID(ns.Name)
	o.token = rand.Uint64()

	hc, err := newHeadCapture(ns.Name, ns.hostSlice(), o, capturePath(fname), c.Original)
	if err != nil {
		return err
	}

	_, silent, errs := nsCaptureFanOut(ns, hc, hc.getHosts(), 0)
	// the capture goes on without the silent hosts, and its stop does not wait for them
	hc.removeHosts(silent, true)
	if len(errs) > 0 {
		err := nsCaptureStartError(errs, silent)
		hc.setState(nscapture.StateFailed, err.Error())
		hc.requestStop(nsCaptureStopWait + nsCaptureStopGrace)
		return err
	}

	if len(silent) > 0 {
		log.Warn("namespace capture %v of %v does not run on these hosts, which gave no response: %v", hc.id, ns.Name, strings.Join(silent, ", "))
	}

	hc.setState(nscapture.StateRunning, "")

	resp.Response = strconv.Itoa(hc.id)
	return nil
}

// newHeadCapture creates the file of a namespace capture, registers the
// capture and starts its merger.
func newHeadCapture(ns string, hosts []string, o nsCaptureOptions, path, original string) (*headCapture, error) {
	release, err := bridge.ClaimCapturePath(path)
	if err != nil {
		return nil, err
	}

	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		release()
		return nil, err
	}

	f, err := os.Create(path)
	if err != nil {
		release()
		return nil, err
	}

	comment := fmt.Sprintf("minimega namespace capture %v of %v; vlans %v; filter %q; command: %v",
		o.id, ns, strings.Join(o.vlans, ","), o.filter, original)

	w, err := bridge.NewCaptureWriter(f, o.format, o.snaplen, comment)
	if err == nil {
		err = w.Flush()
	}
	if err != nil {
		f.Close()
		release()
		return nil, err
	}

	hc := &headCapture{
		ns:      ns,
		id:      o.id,
		token:   o.token,
		opts:    o,
		path:    path,
		start:   time.Now(),
		file:    f,
		release: release,
		inbox:   make(chan *nscapture.Batch, nsCaptureInboxSize),
		hostOps: make(chan hostOp),
		stop:    make(chan struct{}),
		done:    make(chan struct{}),
		late:    make(chan struct{}),
		hosts:   append([]string(nil), hosts...),
		gens:    map[string]uint64{},
		state:   nscapture.StateStarting,
		acks:    map[string]nscapture.Control{},
	}
	sort.Strings(hc.hosts)

	hc.merger = nscapture.NewMerger(nscapture.MergerConfig{
		Namespace: ns,
		ID:        o.id,
		Window:    o.window,
		SnapLen:   o.snaplen,
		MaxSize:   o.maxSize,
		Attribute: o.attribute,
		Names:     o.names,
		Token:     o.token,
		Filter:    o.filter,
	}, w, nil)

	nsHeads.add(hc)
	go hc.run()

	return hc, nil
}

// nsCaptureFanOut starts the members of hc on hosts, with the start gen. It
// returns the hosts that did not start: failed gave an error, and silent gave no
// response. errs has the errors of failed. The caller rolls back with OpStop.
func nsCaptureFanOut(ns *Namespace, hc *headCapture, hosts []string, gen uint64) (failed, silent, errs []string) {
	o := hc.opts
	o.gen = gen

	args := []string{"capture", "pcap", "namespace", quoteArg(hc.path)}
	for _, a := range o.memberArgs() {
		args = append(args, quoteArg(a))
	}
	original := strings.Join(args, " ")

	command := func(text string) *minicli.Command {
		cmd := minicli.MustCompile(text)
		cmd.SetSource(ns.Name)
		cmd.SetNamespace(ns.Name)
		cmd.SetRecord(false)
		return cmd
	}

	answers := map[string]string{} // the error of each host that gave a response
	var peers, quoted []string

	for _, host := range hosts {
		if host != hostname {
			peers = append(peers, host)
			quoted = append(quoted, strconv.Quote(host))
			continue
		}
		for resps := range nsRunCommands(command(original)) {
			for _, resp := range resps {
				answers[host] = resp.Error
			}
		}
	}
	if len(peers) > 0 {
		maps.Copy(answers, nsCaptureAsk(strings.Join(quoted, ","), peers, func(to string) *minicli.Command {
			return command(fmt.Sprintf("mesh send %v namespace %q %v", to, ns.Name, original))
		}))
	}

	for _, host := range hosts {
		if err, ok := answers[host]; !ok {
			silent = append(silent, host)
		} else if err != "" {
			failed = append(failed, host)
			errs = append(errs, fmt.Sprintf("%v: %v", host, err))
		}
	}

	return failed, silent, errs
}

// nsCaptureStartError joins the errors of a fan-out and of the hosts that gave no
// response. It returns nil when there are none.
func nsCaptureStartError(errs, silent []string) error {
	for _, host := range silent {
		errs = append(errs, fmt.Sprintf("%v: no response", host))
	}
	if len(errs) == 0 {
		return nil
	}

	sort.Strings(errs)
	return errors.New(strings.Join(errs, "; "))
}

// nsCaptureAddHosts starts the running captures of ns on hosts that ns
// add-hosts added. The error has each capture that did not start on them.
func nsCaptureAddHosts(ns *Namespace, hosts []string) error {
	var errs []error

	for _, hc := range nsHeads.list(ns.Name) {
		add, gen := hc.addHosts(hosts)
		if len(add) == 0 {
			continue
		}

		failed, silent, hostErrs := nsCaptureFanOut(ns, hc, add, gen)
		if err := nsCaptureStartError(hostErrs, silent); err != nil {
			// a later add-hosts tries them again
			hc.delHosts(failed)
			hc.removeHosts(silent, true)
			log.Error("namespace capture %v: start on new hosts: %v", hc.id, err)
			errs = append(errs, fmt.Errorf("namespace capture %v: start on new hosts: %w", hc.id, err))
		}
	}

	return errors.Join(errs...)
}

// addHosts adds the hosts that a running capture does not have, with a new
// start gen, so that the head drops the batches of a member that ns del-hosts
// stopped on the same host. It returns the added hosts and gen.
func (c *headCapture) addHosts(hosts []string) ([]string, uint64) {
	c.mu.Lock()
	if c.state != nscapture.StateRunning && c.state != nscapture.StateStalled {
		c.mu.Unlock()
		return nil, 0
	}

	var add []string
	for _, h := range hosts {
		if !slices.Contains(c.hosts, h) && !slices.Contains(add, h) {
			add = append(add, h)
		}
	}
	if len(add) == 0 {
		c.mu.Unlock()
		return nil, 0
	}

	c.lastGen++
	gen := c.lastGen
	c.hosts = append(c.hosts, add...)
	c.silent = slices.DeleteFunc(c.silent, func(h string) bool { return slices.Contains(add, h) })
	for _, h := range add {
		c.gens[h] = gen
	}
	c.mu.Unlock()

	for _, h := range add {
		c.hostOp(hostOp{host: h, add: true, gen: gen})
	}

	return add, gen
}

// nsCaptureDelHosts removes hosts that ns del-hosts removed from the captures
// of ns: it stops their member captures, and the head does not wait for them
// or show their streams.
func nsCaptureDelHosts(ns string, hosts []string) {
	for _, hc := range nsHeads.list(ns) {
		hc.delHosts(hosts)
	}
}

// delHosts removes hosts from the capture and stops their members.
func (c *headCapture) delHosts(hosts []string) {
	c.removeHosts(hosts, false)
}

// removeHosts is delHosts. When the hosts are silent, the list shows them as
// failed until a later start on them or ns del-hosts.
func (c *headCapture) removeHosts(hosts []string, silent bool) {
	c.mu.Lock()
	var del []string
	gens := map[string]uint64{}
	remove := func(h string) bool {
		if !slices.Contains(hosts, h) {
			return false
		}
		del = append(del, h)
		gens[h] = c.gens[h]
		return true
	}
	c.hosts = slices.DeleteFunc(c.hosts, remove)
	c.silent = slices.DeleteFunc(c.silent, remove)
	if silent {
		c.silent = append(c.silent, del...)
		slices.Sort(c.silent)
	}
	c.mu.Unlock()

	for _, h := range del {
		c.hostOp(hostOp{host: h})
		c.sendStopTo(h, gens[h])
	}
}

// nsCaptureMatch returns the captures of ns that target selects: an ID, a file
// name or all.
func nsCaptureMatch(ns, target string) []*headCapture {
	var res []*headCapture

	for _, hc := range nsHeads.list(ns) {
		switch {
		case target == Wildcard,
			target == strconv.Itoa(hc.id),
			target == hc.path,
			capturePath(target) == hc.path:
			res = append(res, hc)
		}
	}

	return res
}

// nsCaptureStopHead stops the captures of ns that target selects. See
// nsCaptureStopList.
func nsCaptureStopHead(ns, target string, wait time.Duration) ([][]string, error) {
	return nsCaptureStopList(nsCaptureMatch(ns, target), wait)
}

// nsCaptureStopList stops the captures of list and returns their final rows. It
// stops all the captures, then waits at most wait. The error has each capture that
// failed while it stopped or did not stop in time. These captures stay in nsHeads,
// so that a list shows them, and the next stop after their end removes them. Only
// the rows have the error of a capture that failed before.
func nsCaptureStopList(list []*headCapture, wait time.Duration) ([][]string, error) {
	var rows [][]string
	var errs []error

	before := make([]error, len(list))
	for i, hc := range list {
		before[i] = hc.failure()
		hc.signalStop()
	}

	deadline := time.Now().Add(wait)
	for i, hc := range list {
		if !hc.waitStop(deadline) {
			errs = append(errs, fmt.Errorf("namespace capture %v did not stop in time", hc.id))
		} else if err := hc.failure(); err != nil && before[i] == nil {
			errs = append(errs, fmt.Errorf("namespace capture %v failed while it stopped: %w", hc.id, err))
		} else {
			nsHeads.remove(hc.ns, hc.id)
		}
		rows = append(rows, hc.rows()...)
	}

	return rows, errors.Join(errs...)
}

// nsCaptureDestroy stops the head and member captures of a namespace that is
// destroyed. It sends only OpStop. It waits for the head captures as long as a
// delete does, and at most 5 s for the member captures. The captures log their
// errors.
func nsCaptureDestroy(ns string) {
	list := nsHeads.list(ns)
	nsCaptureStopHead(ns, Wildcard, nsCaptureStopWait+nsCaptureStopGrace)
	// no later delete can remove the captures that nsCaptureStopHead keeps
	for _, hc := range list {
		nsHeads.remove(ns, hc.id)
	}

	nsMembers.stopNamespace(ns)
}

func cliNSCapture(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	switch {
	case c.BoolArgs["delete"]:
		var err error
		resp.Header = nsCaptureHeader
		resp.Tabular, err = nsCaptureStopHead(ns.Name, c.StringArgs["id"], nsCaptureStopWait+nsCaptureStopGrace)
		if len(resp.Tabular) == 0 && c.StringArgs["id"] != Wildcard {
			return fmt.Errorf("no namespace capture %v", c.StringArgs["id"])
		}
		return err
	case c.StringArgs["filename"] != "":
		if c.Source != "" {
			return cliNSCaptureMember(ns, c, resp)
		}
		return cliNSCaptureStart(ns, c, resp)
	}

	resp.Header = nsCaptureHeader
	resp.Tabular = [][]string{}
	for _, hc := range nsHeads.list(ns.Name) {
		resp.Tabular = append(resp.Tabular, hc.rows()...)
	}

	return nil
}

// ---------------------------------------------------------------- member

// memberKey identifies a member capture. The token keeps apart two captures
// with the same ID, for example after the head restarts.
type memberKey struct {
	ns, head string
	id       int
	token    uint64
}

// edgeBridge is the part of a bridge that a member capture uses.
type edgeBridge interface {
	EdgeTaps(bridge.EdgeSelector) []bridge.Tap
	StartEdgeStream(bridge.EdgeSelector, bridge.CaptureConfig, pcapfile.Writer, bridge.MirrorTags) (int, error)
	CaptureInfo(int) (bridge.CaptureInfo, bool)
	MirrorApplied(int) (bool, error)
	StopCapture(int) error
}

// nsBridgeNames and nsLookupBridge give the bridges to member captures. Tests
// replace them.
var (
	nsBridgeNames  = func() []string { return bridges.Names() }
	nsLookupBridge = func(name string) (edgeBridge, bool) {
		br, ok := bridges.Lookup(name)
		return br, ok
	}
)

type memberRegistry struct {
	mu sync.Mutex
	m  map[memberKey]*memberCapture
}

type memberStream struct {
	bridge  string
	capID   int
	stream  *nscapture.Stream
	ports   []nscapture.PortInfo
	indexes *portIndexes
	started time.Time
	checked bool
	failed  bool // the start failed; the stream does not start again
}

type memberCapture struct {
	key  memberKey
	opts nsCaptureOptions
	ns   *Namespace // nil in tests

	// mu serializes reconcile and shutdown, which wait for Open vSwitch. smu
	// guards streams, so that acks do not wait for Open vSwitch.
	mu       sync.Mutex
	stopped  bool
	headSeen time.Time

	smu     sync.Mutex
	streams map[string]*memberStream

	stop     chan struct{}
	done     chan struct{}
	stopOnce sync.Once
	running  sync.WaitGroup // loop, shutdown, and the stops of failed mirrors
}

func (r *memberRegistry) get(k memberKey) *memberCapture {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.m[k]
}

func (r *memberRegistry) stopNamespace(ns string) {
	r.mu.Lock()
	var list []*memberCapture
	for k, m := range r.m {
		if k.ns == ns {
			list = append(list, m)
		}
	}
	r.mu.Unlock()

	for _, m := range list {
		m.requestStop("")
	}
	timeout := time.After(nsCaptureDestroyWait)
	for _, m := range list {
		select {
		case <-m.done:
		case <-timeout:
			log.Warn("a member of a namespace capture of %v did not stop in time", ns)
			return
		}
	}
}

// nsAlreadyRuns is the part of the error of a second start of a member. The head
// looks for it.
const nsAlreadyRuns = "already runs on"

// cliNSCaptureMember starts the member part of a namespace capture.
func cliNSCaptureMember(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	o, err := parseNSCaptureOptions(ns, c.ListArgs["option"], true)
	if err != nil {
		return err
	}

	k := memberKey{ns: ns.Name, head: o.head, id: o.id, token: o.token}

	// after ns del-hosts and add-hosts, the member of the older start can
	// still run
	if old := nsMembers.get(k); old != nil && old.opts.gen < o.gen {
		old.requestStop("")
		select {
		case <-old.done:
		case <-time.After(nsCaptureStopWait):
		}
	}

	nsMembers.mu.Lock()
	if _, ok := nsMembers.m[k]; ok {
		nsMembers.mu.Unlock()
		return fmt.Errorf("capture %v of %v %v %v", o.id, o.head, nsAlreadyRuns, hostname)
	}

	m := &memberCapture{
		key:      k,
		opts:     o,
		ns:       ns,
		streams:  map[string]*memberStream{},
		headSeen: time.Now(),
		stop:     make(chan struct{}),
		done:     make(chan struct{}),
	}
	nsMembers.m[k] = m
	nsMembers.mu.Unlock()

	if err := m.reconcile(); err != nil {
		m.requestStop(err.Error())
		<-m.done
		return err
	}

	m.running.Add(1)
	go func() {
		defer m.running.Done()
		m.loop()
	}()

	m.smu.Lock()
	resp.Response = strconv.Itoa(len(m.streams))
	m.smu.Unlock()

	return nil
}

func (m *memberCapture) selector() bridge.EdgeSelector {
	return bridge.EdgeSelector{Namespace: m.key.ns, VLANs: m.opts.vlanIDs, VMs: m.opts.vms}
}

func (m *memberCapture) wantBridge(name string) bool {
	if len(m.opts.bridges) == 0 {
		return true
	}
	for _, b := range m.opts.bridges {
		if b == name {
			return true
		}
	}
	return false
}

// portIndexes gives each edge port of a stream an index that the stream does
// not give to another port, so that the head never pairs the records or the
// pcapng interface of one port with another port.
type portIndexes struct {
	ids  map[string]uint32
	last uint32
}

// index returns the index of t. A tap with a new name, MAC or VLAN is a new
// port.
func (p *portIndexes) index(t bridge.Tap) uint32 {
	key := fmt.Sprintf("%v/%v/%v", t.Name, t.MAC, t.VLAN)

	if id, ok := p.ids[key]; ok {
		return id
	}

	if p.ids == nil {
		p.ids = map[string]uint32{}
	}

	p.last++
	p.ids[key] = p.last

	return p.last
}

// portTable returns the port table of taps. vmIface returns the interface of
// a VM that uses a tap, or -1.
func portTable(taps []bridge.Tap, indexes *portIndexes, vmIface func(vm, tap string) int) []nscapture.PortInfo {
	var res []nscapture.PortInfo

	for _, t := range taps {
		iface := -1
		if t.Owner != "" {
			iface = vmIface(t.Owner, t.Name)
		}

		var addrs []string
		for _, a := range []string{t.IP4, t.IP6} {
			if a != "" {
				addrs = append(addrs, a)
			}
		}

		res = append(res, nscapture.PortInfo{
			Index: indexes.index(t), Port: t.Name, MAC: t.MAC, VLAN: t.VLAN, VM: t.Owner, VMIface: iface, Addrs: addrs,
		})
	}

	return res
}

// vmIface returns the interface of the VM vm of the namespace that uses tap,
// or -1.
func (m *memberCapture) vmIface(vm, tap string) int {
	if m.ns == nil {
		return -1
	}

	if v := m.ns.FindVM(vm); v != nil {
		for i, nic := range v.GetNetworks() {
			if nic.Tap == tap {
				return i
			}
		}
	}

	return -1
}

func samePorts(a, b []nscapture.PortInfo) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Port != b[i].Port || a[i].MAC != b[i].MAC || a[i].VLAN != b[i].VLAN ||
			strings.Join(a[i].Addrs, ",") != strings.Join(b[i].Addrs, ",") {
			return false
		}
	}
	return true
}

// reconcile starts streams on bridges that have edge ports and no stream, and
// updates the port tables and counters.
func (m *memberCapture) reconcile() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.stopped {
		return nil
	}

	sel := m.selector()
	var errs []string

	format := nscapture.FormatClassic
	if m.opts.format == pcapfile.FormatPcapng && m.opts.attribute == nscapture.AttributePort {
		format = nscapture.FormatNg
	}

	for _, name := range nsBridgeNames() {
		if !m.wantBridge(name) {
			continue
		}

		br, ok := nsLookupBridge(name)
		if !ok {
			continue
		}

		m.smu.Lock()
		s, ok := m.streams[name]
		m.smu.Unlock()

		if ok && s.failed {
			continue
		} else if ok {
			if ports := portTable(br.EdgeTaps(sel), s.indexes, m.vmIface); !samePorts(ports, s.ports) {
				s.ports = ports
				s.stream.SetPorts(ports)
			}
			if info, ok := br.CaptureInfo(s.capID); ok {
				s.stream.SetDrops(info.KernelDrops, 0, 0)
			}
			if !s.checked && time.Since(s.started) >= nsCaptureStatsCheck {
				s.checked = true
				if applied, err := br.MirrorApplied(s.capID); err == nil && !applied {
					s.stream.Fail("Open vSwitch did not apply the mirror")
					m.running.Add(1)
					go func() {
						defer m.running.Done()
						m.stopStreamCapture(br, s)
					}()
				}
			}
			continue
		}

		taps := br.EdgeTaps(sel)
		if len(taps) == 0 {
			continue
		}

		stream := nscapture.NewStream(nscapture.StreamConfig{
			Namespace: m.key.ns, Head: m.key.head, Host: hostname, Bridge: name,
			ID: m.key.id, Token: m.opts.token, Gen: m.opts.gen, Format: format,
		}, nsSender{}, nil)
		stream.OnUnknown = func() { m.requestStop("head does not know the capture") }

		indexes := &portIndexes{}
		ports := portTable(taps, indexes, m.vmIface)
		stream.SetPorts(ports)

		tags := bridge.MirrorTags{
			Namespace: m.key.ns,
			Kind:      bridge.MirrorKindNamespace,
			Capture:   fmt.Sprintf("%v/%v/%v", m.key.ns, m.key.head, m.key.id),
		}
		config := bridge.CaptureConfig{Filter: m.opts.filter, SnapLen: m.opts.snaplen, Namespace: m.key.ns}

		id, err := br.StartEdgeStream(sel, config, stream, tags)
		if errors.Is(err, bridge.ErrNoEdgePorts) {
			// the stream sent nothing, so a new stream can start later
			stream.Discard()
			continue
		} else if err != nil {
			// keep the stream: a new stream would send its sequence numbers again
			stream.Fail(err.Error())
			stream.Close()
			m.smu.Lock()
			m.streams[name] = &memberStream{bridge: name, stream: stream, failed: true}
			m.smu.Unlock()
			errs = append(errs, fmt.Sprintf("bridge %v: %v", name, err))
			continue
		}

		m.smu.Lock()
		m.streams[name] = &memberStream{bridge: name, capID: id, stream: stream, ports: ports, indexes: indexes, started: time.Now()}
		m.smu.Unlock()
	}

	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "; "))
	}

	return nil
}

// headPresent reports whether the head is on the mesh.
func (m *memberCapture) headPresent() bool {
	if m.key.head == hostname || meshageNode == nil {
		return true
	}

	_, ok := meshageNode.Mesh()[m.key.head]
	return ok
}

func (m *memberCapture) loop() {
	t := time.NewTicker(nsCaptureReconcile)
	defer t.Stop()

	for {
		select {
		case <-m.stop:
			return
		case <-t.C:
		}

		if m.headPresent() {
			m.headSeen = time.Now()
		} else if time.Since(m.headSeen) >= nscapture.OrphanTimeout {
			log.Warn("namespace capture %v of %v: head %v gone for %v, stopping as orphaned",
				m.key.id, m.key.ns, m.key.head, nscapture.OrphanTimeout)
			m.requestStop(nscapture.StateOrphaned)
			return
		}

		if err := m.reconcile(); err != nil {
			log.Warn("namespace capture %v of %v: %v", m.key.id, m.key.ns, err)
		}
	}
}

// requestStop stops all streams, removes the member and sends the host-level
// final batch. It does not wait. done is closed when the member is removed,
// before the final batch is sent.
func (m *memberCapture) requestStop(reason string) {
	m.stopOnce.Do(func() {
		close(m.stop)
		m.running.Add(1)
		go func() {
			defer m.running.Done()
			m.shutdown(reason)
		}()
	})
}

// wait waits for the loop and the shutdown of m, also for the send of the
// final batch. Tests call it after requestStop.
func (m *memberCapture) wait() {
	m.running.Wait()
}

func (m *memberCapture) shutdown(reason string) {
	sender := nsCaptureSender

	m.mu.Lock()
	m.stopped = true
	m.mu.Unlock()

	m.smu.Lock()
	streams := m.streams
	m.smu.Unlock()

	var wg sync.WaitGroup
	var finalsLock sync.Mutex
	finals := map[string]uint64{}

	for _, s := range streams {
		wg.Add(1)
		go func(s *memberStream) {
			defer wg.Done()

			if br, ok := nsLookupBridge(s.bridge); ok && !s.failed {
				m.stopStreamCapture(br, s)
			}
			// the engine closes the stream; close it here when the engine ended
			if err := s.stream.Close(); err != nil {
				log.Warn("namespace capture %v of %v: %v", m.key.id, m.key.ns, err)
			}

			finalsLock.Lock()
			finals[s.bridge] = s.stream.FinalSeq()
			finalsLock.Unlock()
		}(s)
	}
	wg.Wait()

	// the head waits for the final batch of each stream, and marks a stream
	// failed when its last batches do not arrive
	final := nscapture.Batch{
		Namespace: m.key.ns, Head: m.key.head, ID: m.key.id, Token: m.opts.token, Gen: m.opts.gen, Host: hostname,
		Final: true, Err: reasonErr(reason), Finals: finals,
	}

	nsMembers.mu.Lock()
	if nsMembers.m[m.key] == m {
		delete(nsMembers.m, m.key)
	}
	nsMembers.mu.Unlock()

	close(m.done)

	if err := nsSendRetry(sender, m.key.head, final, nsCaptureStopWait); err != nil {
		log.Warn("namespace capture %v: final batch to %v: %v", m.key.id, m.key.head, err)
	}
}

// stopStreamCapture stops the capture of s on br and logs its error. A capture
// that is not known already ended: at an earlier stop, or with its bridge.
func (m *memberCapture) stopStreamCapture(br edgeBridge, s *memberStream) {
	if err := br.StopCapture(s.capID); err != nil && !errors.Is(err, bridge.ErrUnknownCapture) {
		log.Warn("namespace capture %v of %v: bridge %v: %v", m.key.id, m.key.ns, s.bridge, err)
	}
}

// nsSendRetry sends body to host with sender. It tries again until the send
// succeeds or limit passes.
func nsSendRetry(sender nscapture.Sender, host string, body interface{}, limit time.Duration) error {
	deadline := time.Now().Add(limit)
	backoff := 100 * time.Millisecond

	for {
		err := sender.Send(host, body)
		if err == nil || time.Now().Add(backoff).After(deadline) {
			return err
		}

		time.Sleep(backoff)
		backoff = min(2*backoff, 2*time.Second)
	}
}

func reasonErr(reason string) string {
	if reason == nscapture.StateOrphaned {
		return "orphaned: head gone"
	}
	return reason
}

// nsCaptureControlLoop gives acks and stops to the member streams.
func nsCaptureControlLoop() {
	for c := range nsCaptureControls {
		m := nsMembers.get(memberKey{ns: c.Namespace, head: c.Head, id: c.ID, token: c.Token})
		if m == nil {
			continue
		}

		// a message for an older start of the member, after ns del-hosts and
		// add-hosts
		if c.Gen != m.opts.gen {
			continue
		}

		switch c.Op {
		case nscapture.OpStop:
			m.requestStop("")
		case nscapture.OpAck:
			m.smu.Lock()
			s := m.streams[c.Bridge]
			m.smu.Unlock()

			if s != nil {
				s.stream.Ack(c)
			} else if c.Unknown {
				m.requestStop("head does not know the capture")
			}
		}
	}
}

// nsCaptureStopMembers stops the member captures of ns, for clear capture.
func nsCaptureStopMembers(ns string) {
	nsMembers.stopNamespace(ns)
}
