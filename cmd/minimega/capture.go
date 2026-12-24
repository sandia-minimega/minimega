// Copyright (2014) Sandia Corporation.
// Under the terms of Contract DE-AC04-94AL85000 with Sandia Corporation,
// the U.S. Government retains certain rights in this software.

package main

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/bridge"
	"github.com/sandia-minimega/minimega/v2/internal/gonetflow"
	"github.com/sandia-minimega/minimega/v2/internal/pcapfile"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// captureHeader is the header of the capture listing. path stays last because
// some tools read it by position.
var captureHeader = []string{
	"bridge",
	"type",
	"interface",
	"mode",
	"compress",
	"id",
	"state",
	"format",
	"snaplen",
	"filter",
	"packets",
	"bytes",
	"kdrops",
	"size",
	"start",
	"error",
	"path",
}

type capture interface {
	Type() string
	Stop() error
	// Row returns the listing row of the capture with the given ID.
	Row(id int) []string
}

type netflowConfig struct {
	gonetflow.Mode // embed

	Compress bool
}

type pcapCapture struct {
	// Bridge that is doing the capture
	Bridge string

	// ID returned by bridge
	ID int

	// Path where PCAP is being written
	Path string
}

type pcapVMCapture struct {
	pcapCapture // embed

	VM        VM
	Interface int
}

type pcapBridgeCapture struct {
	pcapCapture // embed
}

type netflowCapture struct {
	netflowConfig // embed

	// Bridge that is doing the capture
	Bridge string

	// Path where netflow is being written (may be host:port)
	Path string

	// nf is the netflow object of the writer to Path
	nf *gonetflow.Netflow
}

type captures struct {
	// mu guards m and the two configs. Do not acquire another lock or stop a
	// capture while you hold it.
	mu sync.Mutex

	m map[int]capture

	counter *Counter // counter simply for keys in m, not used otherwise

	bridge.CaptureConfig // embed config for new pcap captures
	netflowConfig        // embed config for new netflow captures
}

// Active timeout for connections in seconds. Due to a limitation with Open
// vSwitch, this has to be shared across namespaces. netflowLock guards it.
var captureNFTimeout = 10

// netflowLock is held while a capture creates or destroys a netflow object. The
// destroy of a bridge also destroys its object, but does not hold netflowLock.
// netflowStarts counts the captures that start on an object, so that the stop
// of another capture does not destroy it.
var (
	netflowLock   sync.Mutex
	netflowStarts = map[*gonetflow.Netflow]int{}
)

// bridgeCaptures is the part of a bridge that a capture uses.
type bridgeCaptures interface {
	CaptureInfo(int) (bridge.CaptureInfo, bool)
	StopCapture(int) error
	GetNetflow() (*gonetflow.Netflow, error)
	DestroyNetflow() error
}

// lookupBridge for tests
var lookupBridge = func(name string) (bridgeCaptures, bool) {
	return bridges.Lookup(name)
}

func (c *pcapCapture) Type() string {
	return "pcap"
}

// Stop stops the capture. A missing bridge or capture means that the capture
// already ended, so Stop does not create the bridge again.
func (c *pcapCapture) Stop() error {
	br, ok := lookupBridge(c.Bridge)
	if !ok {
		return nil
	}

	err := br.StopCapture(c.ID)
	if errors.Is(err, bridge.ErrUnknownCapture) {
		log.Debug("capture %v on %v already ended", c.ID, c.Bridge)
		return nil
	}

	return err
}

// info returns the state of the capture from its bridge.
func (c *pcapCapture) info() bridge.CaptureInfo {
	if br, ok := lookupBridge(c.Bridge); ok {
		if info, ok := br.CaptureInfo(c.ID); ok {
			return info
		}
	}

	return bridge.CaptureInfo{
		Path:  c.Path,
		State: bridge.CaptureFailed,
		Error: fmt.Sprintf("bridge %v is gone", c.Bridge),
	}
}

func pcapRow(id int, br, iface string, info bridge.CaptureInfo) []string {
	var snaplen, start, packets, bytes, kdrops, size string

	if info.Config.SnapLen != 0 {
		snaplen = strconv.FormatUint(uint64(info.Config.SnapLen), 10)
	}
	if !info.Start.IsZero() {
		start = info.Start.UTC().Format(time.RFC3339)
		packets = strconv.FormatUint(info.Packets, 10)
		bytes = strconv.FormatUint(info.Bytes, 10)
		kdrops = strconv.FormatUint(info.KernelDrops, 10)
		size = strconv.FormatInt(info.Size, 10)
	}

	return []string{
		br,
		"pcap",
		iface,
		"", "",
		strconv.Itoa(id),
		string(info.State),
		info.Format,
		snaplen,
		info.Config.Filter,
		packets,
		bytes,
		kdrops,
		size,
		start,
		info.Error,
		info.Path,
	}
}

func (c *pcapVMCapture) Row(id int) []string {
	iface := fmt.Sprintf("%v:%v", c.VM.GetName(), c.Interface)

	return pcapRow(id, c.Bridge, iface, c.info())
}

func (c *pcapBridgeCapture) Row(id int) []string {
	return pcapRow(id, c.Bridge, "", c.info())
}

func (c *netflowCapture) Type() string {
	return "netflow"
}

// failure returns the first error of the writer, or nil. A capture with no writer
// ended with its bridge.
func (c *netflowCapture) failure() error {
	err := c.nf.WriterError(c.Path)
	if errors.Is(err, gonetflow.ErrNoWriter) {
		return fmt.Errorf("bridge %v is gone", c.Bridge)
	}
	return err
}

func (c *netflowCapture) Row(id int) []string {
	row := make([]string, len(captureHeader))

	row[0] = c.Bridge
	row[1] = c.Type()
	row[3] = c.Mode.String()
	row[4] = strconv.FormatBool(c.Compress)
	row[5] = strconv.Itoa(id)
	row[6] = string(bridge.CaptureRunning)
	if err := c.failure(); err != nil {
		row[6] = string(bridge.CaptureFailed)
		row[15] = err.Error()
	}
	row[len(row)-1] = c.Path

	return row
}

// Stop stops the capture. As for a pcap capture, a missing bridge, netflow
// object or writer means that the capture already ended.
func (c *netflowCapture) Stop() error {
	br, ok := lookupBridge(c.Bridge)
	if !ok {
		return nil
	}

	// get the netflow object associated with this bridge
	nf, err := br.GetNetflow()
	if errors.Is(err, bridge.ErrNoNetflow) {
		log.Debug("netflow capture %v on %v already ended", c.Path, c.Bridge)
		return nil
	} else if err != nil {
		return err
	}

	// the bridge is a new one, where the path can belong to a different capture
	if nf != c.nf {
		log.Debug("netflow capture %v on %v ended with its bridge", c.Path, c.Bridge)
		return nil
	}

	err = nf.RemoveWriter(c.Path)
	if errors.Is(err, gonetflow.ErrNoWriter) {
		log.Debug("netflow capture %v on %v already ended", c.Path, c.Bridge)
		err = nil
	}

	return errors.Join(err, releaseNetflow(br, nf))
}

// releaseNetflow destroys the netflow object nf of br when nothing uses it.
func releaseNetflow(br bridgeCaptures, nf *gonetflow.Netflow) error {
	netflowLock.Lock()
	defer netflowLock.Unlock()

	if nf.HasWriter() || netflowStarts[nf] > 0 {
		return nil
	}

	// another stop can have destroyed nf, and a new object can be in its place
	if cur, err := br.GetNetflow(); err != nil || cur != nf {
		return nil
	}

	if err := br.DestroyNetflow(); !errors.Is(err, bridge.ErrNoNetflow) {
		return err
	}
	return nil
}

// startNetflow adds a writer with add to the netflow object of the bridge b.
// When add fails, it destroys the object if nothing else uses it.
func startNetflow(b string, add func(*gonetflow.Netflow) error) error {
	netflowLock.Lock()
	br, nf, err := getOrCreateNetflow(b)
	if err == nil {
		netflowStarts[nf]++
	}
	netflowLock.Unlock()
	if err != nil {
		return err
	}

	// add can wait for a remote host, so it runs without the lock
	err = add(nf)

	netflowLock.Lock()
	netflowStarts[nf]--
	if netflowStarts[nf] == 0 {
		delete(netflowStarts, nf)
	}
	netflowLock.Unlock()

	if err != nil {
		return errors.Join(err, releaseNetflow(br, nf))
	}
	return nil
}

// Rows returns the listing rows of all captures, sorted by ID.
func (c *captures) Rows() [][]string {
	c.mu.Lock()
	m := maps.Clone(c.m)
	c.mu.Unlock()

	res := [][]string{}
	for _, id := range slices.Sorted(maps.Keys(m)) {
		res = append(res, m[id].Row(id))
	}

	return res
}

// CaptureVM starts a new capture for a specified interface on a VM, writing
// the packets to the specified file in PCAP format.
func (c *captures) CaptureVM(vm VM, iface int, fname string, config bridge.CaptureConfig) (int, error) {
	nic, err := vm.GetNetwork(iface)
	if err != nil {
		return 0, err
	}

	if nic.VLAN == DisconnectedVLAN || nic.Bridge == "" {
		return 0, fmt.Errorf("interface %v of %v is disconnected", iface, vm.GetName())
	}

	br, err := getExistingBridge(nic.Bridge)
	if err != nil {
		return 0, err
	}

	config.Description = fmt.Sprintf("%v interface %v, VLAN %v", vm.GetName(), iface, nic.VLAN)
	if nic.Alias != "" {
		config.Description = fmt.Sprintf("%v interface %v, VLAN %v (%v)", vm.GetName(), iface, nic.Alias, nic.VLAN)
	}
	config.Comment = fmt.Sprintf("minimega capture of VM %v in namespace %v", vm.GetName(), vm.GetNamespace())

	for _, ip := range []string{nic.IP4, nic.IP6} {
		if ip != "" {
			config.Names = append(config.Names, pcapfile.Name{Addr: ip, Names: []string{vm.GetName()}})
		}
	}

	id, err := br.CaptureTap(nic.Tap, fname, config)
	if err != nil {
		return 0, err
	}

	return c.addCapture(&pcapVMCapture{
		pcapCapture: pcapCapture{
			Bridge: nic.Bridge,
			Path:   fname,
			ID:     id,
		},
		VM:        vm,
		Interface: iface,
	}), nil
}

// CaptureBridge starts a new capture for all the traffic on the specified
// bridge, writing all packets to the specified filename in PCAP format.
func (c *captures) CaptureBridge(b, fname string, config bridge.CaptureConfig) (int, error) {
	br, err := getExistingBridge(b)
	if err != nil {
		return 0, err
	}

	id, err := br.Capture(fname, config)
	if err != nil {
		return 0, err
	}

	return c.addCapture(&pcapBridgeCapture{
		pcapCapture: pcapCapture{
			Bridge: br.Name,
			Path:   fname,
			ID:     id,
		},
	}), nil
}

// CaptureNetflowFile starts a new netflow recorder for all the traffic on the
// specified bridge, writing the netflow records to the specified filename. It
// makes the directory of the file, and refuses a file that another capture writes.
func (c *captures) CaptureNetflowFile(b, fname string) error {
	nc := &netflowCapture{netflowConfig: c.newNetflowConfig(), Bridge: b, Path: fname}

	err := startNetflow(b, func(nf *gonetflow.Netflow) error {
		nc.nf = nf

		release, err := bridge.ClaimCapturePath(fname)
		if err != nil {
			return err
		}

		err = os.MkdirAll(filepath.Dir(fname), 0755)
		if err == nil {
			err = nf.NewFileWriter(fname, nc.Mode, nc.Compress, release)
		}
		if err != nil {
			release()
		}
		return err
	})
	if err != nil {
		return err
	}

	c.addCapture(nc)

	return nil
}

// CaptureNetflowSocket starts a new netflow recorder for all the traffic on
// the specified bridge, writing the netflow record across the network to a
// remote host.
func (c *captures) CaptureNetflowSocket(bridge, transport, host string) error {
	nc := &netflowCapture{netflowConfig: c.newNetflowConfig(), Bridge: bridge, Path: fmt.Sprintf("%v:%v", transport, host)}
	nc.Compress = false // only a file is compressed

	err := startNetflow(bridge, func(nf *gonetflow.Netflow) error {
		nc.nf = nf
		return nf.NewSocketWriter(transport, host, nc.Mode)
	})
	if err != nil {
		return err
	}

	c.addCapture(nc)

	return nil
}

// addCapture generates an ID for the capture, adds it to the map and returns
// the ID.
func (c *captures) addCapture(v capture) int {
	id := c.counter.Next()

	c.mu.Lock()
	defer c.mu.Unlock()

	c.m[id] = v

	return id
}

// newPcapConfig returns the settings for a new pcap capture.
func (c *captures) newPcapConfig() bridge.CaptureConfig {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.CaptureConfig
}

// newNetflowConfig returns the settings for a new netflow capture.
func (c *captures) newNetflowConfig() netflowConfig {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.netflowConfig
}

// StopAll stops all captures.
func (c *captures) StopAll() error {
	return c.stop(func(_ capture) bool {
		return true
	})
}

// StopType stops all captures of one type, pcap or netflow.
func (c *captures) StopType(typ string) error {
	return c.stop(func(v capture) bool {
		return v.Type() == typ
	})
}

// StopID stops the pcap capture with the given ID.
func (c *captures) StopID(id int) error {
	c.mu.Lock()
	v, ok := c.m[id]
	c.mu.Unlock()
	if !ok {
		return fmt.Errorf("no capture with ID %v", id)
	}

	if v.Type() != "pcap" {
		return fmt.Errorf("capture %v is not a pcap capture", id)
	}

	return c.stop(func(v2 capture) bool {
		return v2 == v
	})
}

// StopVM stops captures for a VM, by name, ID, or UUID (or the wildcard). If iface
// is non-nil, only the capture for that interface index is stopped; otherwise
// all captures for the VM are stopped. vmExists reports whether a VM name is
// in the namespace, for the error when nothing matched.
func (c *captures) StopVM(s string, iface *int, vmExists func(string) bool) error {
	var found bool
	id, isID := parseVMID(s)

	err := c.stop(func(v capture) bool {
		switch v := v.(type) {
		case *pcapVMCapture:
			r := s == Wildcard || v.VM.GetName() == s || v.VM.GetUUID() == s || isID && v.VM.GetID() == id
			if iface != nil {
				r = r && v.Interface == *iface
			}
			found = r || found
			return r
		}

		return false
	})

	switch {
	case err != nil || found || s == Wildcard:
		return err
	case !vmExists(s):
		return vmNotFound(s)
	case iface != nil:
		return fmt.Errorf("no capture on interface %v of VM %v", *iface, s)
	default:
		return fmt.Errorf("no capture for VM %v", s)
	}
}

// StopBridge stops capture for bridge (wildcard supported).
func (c *captures) StopBridge(s, typ string) error {
	var found bool

	err := c.stop(func(v capture) bool {
		if v.Type() != typ {
			return false
		}

		var r bool

		switch v := v.(type) {
		case *pcapBridgeCapture:
			r = v.Bridge == s || s == Wildcard
		case *netflowCapture:
			r = v.Bridge == s || s == Wildcard
		}

		found = found || r
		return r
	})

	if err == nil && !found && s != Wildcard {
		return fmt.Errorf("no %v capture on bridge %v", typ, s)
	}

	return err
}

// stop stops all captures that fn returns true for. Captures are always
// removed from the map, even if stopping them failed, so that a single bad
// capture doesn't prevent the rest from being stopped or leave a permanently
// unstoppable entry behind. Any errors encountered are aggregated. fn runs
// with c.mu held.
func (c *captures) stop(fn func(capture) bool) error {
	var list []capture

	c.mu.Lock()
	for id, v := range c.m {
		if fn(v) {
			list = append(list, v)
			delete(c.m, id)
		}
	}
	c.mu.Unlock()

	var errs []error
	for _, v := range list {
		if err := v.Stop(); err != nil {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}

// getOrCreateNetflow returns an existing bridge and its netflow object, creating
// the object if needed. The bridge itself must already exist.
//
// Note that we cannot have a separate netflow object per namespace because OVS
// doesn't support more than one netflow object per bridge. Assumes that
// netflowLock is held.
func getOrCreateNetflow(b string) (bridgeCaptures, *gonetflow.Netflow, error) {
	br, err := getExistingBridge(b)
	if err != nil {
		return nil, nil, err
	}

	nf, err := br.GetNetflow()
	if errors.Is(err, bridge.ErrNoNetflow) {
		nf, err = br.NewNetflow(captureNFTimeout)
	}

	return br, nf, err
}

// netflowTimeout returns the timeout of netflow objects.
func netflowTimeout() int {
	netflowLock.Lock()
	defer netflowLock.Unlock()

	return captureNFTimeout
}

// setNetflowTimeout sets the timeout of all netflow objects, also of later
// ones.
func setNetflowTimeout(timeout int) error {
	netflowLock.Lock()
	defer netflowLock.Unlock()

	captureNFTimeout = timeout

	var errs []error
	for _, b := range bridges.Names() {
		br, ok := bridges.Lookup(b)
		if !ok {
			continue
		}

		err := br.SetNetflowTimeout(timeout)
		if err != nil && !errors.Is(err, bridge.ErrNoNetflow) {
			errs = append(errs, fmt.Errorf("bridge %v: %w", b, err))
		}
	}

	return errors.Join(errs...)
}
