// Copyright 2016-2021 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package bridge

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"

	"github.com/gopacket/gopacket/pcap"
)

// ErrNotExist is wrapped by GetExisting when the bridge does not exist.
var ErrNotExist = errors.New("does not exist")

// Bridges manages a collection of `Bridge` structs.
type Bridges struct {
	Default string // Default bridge name when one isn't specified

	// NoSnoop disables learning tap IPs from ARP and NDP on new bridges
	NoSnoop bool

	tapChan  chan string
	bondChan chan string

	bridges map[string]*Bridge

	captureIDs map[string]*int
}

// openflow filters to redirect arp and icmp6 traffic to the local tap
var snoopFilters = []string{
	"dl_type=0x0806,actions=local,normal",
	"dl_type=0x86dd,nw_proto=58,icmp_type=135,actions=local,normal",
}

// snoopBPF filters for ARP and Neighbor Solicitation (NDP)
const snoopBPF = "(arp or (icmp6 and ip6[40] == 135))"

// NewBridges creates a new Bridges using d as the default bridge name, tf as
// the format string for the tap names (e.g. "mega_tap%v"), and bf as the format
// string for the bond names (e.g. "mega_bond%v").
func NewBridges(d, tf, bf string) *Bridges {
	var (
		tapChan  = make(chan string)
		bondChan = make(chan string)
	)

	// Start a goroutine to generate tap names for us
	go func() {
		defer close(tapChan)

		for tapCount := 0; ; tapCount++ {
			tapName := fmt.Sprintf(tf, tapCount)
			fpath := filepath.Join("/sys/class/net", tapName)

			if _, err := os.Stat(fpath); os.IsNotExist(err) {
				tapChan <- tapName
			} else if err != nil {
				log.Fatal("unable to stat file -- %v %v", fpath, err)
			}

		}
	}()

	// Start a goroutine to generate bond names for us
	go func() {
		defer close(bondChan)

		for bondCount := 0; ; bondCount++ {
			bondChan <- fmt.Sprintf(bf, bondCount)
		}
	}()

	b := &Bridges{
		Default:    d,
		tapChan:    tapChan,
		bondChan:   bondChan,
		bridges:    map[string]*Bridge{},
		captureIDs: map[string]*int{},
	}

	// Start a goroutine to collect bandwidth stats every 5 seconds
	go func() {
		for {
			time.Sleep(5 * time.Second)

			b.updateBandwidthStats()
		}
	}()

	return b
}

// newBridge creates a new bridge with ovs, assumes that bridgeLock is held.
func (b Bridges) newBridge(name string) error {
	log.Info("creating new bridge: %v", name)

	captureID := b.captureIDs[name]
	if captureID == nil {
		captureID = new(int)
		b.captureIDs[name] = captureID
	}

	br := &Bridge{
		Name:         name,
		bridges:      b.bridges,
		reaper:       systemReaper{},
		taps:         make(map[string]*Tap),
		trunks:       make(map[string]bool),
		tunnels:      make(map[string]bool),
		mirrors:      make(map[string]bool),
		bonds:        make(map[string]map[string]int),
		captures:     make(map[int]*capture),
		edgeCaptures: make(map[string]*edgeCapture),
		captureID:    captureID,
		tapChan:      b.tapChan,
		bondChan:     b.bondChan,
		config:       make(map[string]string),
	}

	// Create the bridge
	created, err := ovsAddBridge(br.Name)
	if err != nil {
		return err
	}

	br.preExist = !created

	// Bring the interface up, start MAC <-> IP learner
	if err = upInterface(br.Name, false); err != nil {
		goto cleanup
	}

	for _, filter := range snoopFilters {
		if err = br.addOpenflow(filter); err != nil {
			goto cleanup
		}
	}

	if !b.NoSnoop {
		if br.handle, err = pcap.OpenLive(br.Name, 1600, true, time.Second); err != nil {
			goto cleanup
		}

		if err = br.handle.SetBPFFilter(snoopBPF); err != nil {
			goto cleanup
		}

		go br.snooper()
	}

	// No errors... bridge ready for use
	b.bridges[br.Name] = br
	return nil

cleanup:
	if err != nil {
		log.Errorln(err)
	}

	if br.handle != nil {
		br.handle.Close()
	}

	// Try to delete the bridge, if we created it
	if created {
		if err := ovsDelBridge(br.Name); err != nil {
			// Welp, we're boned
			log.Error("zombie bridge -- %v %v", br.Name, err)
		}
	}

	return err
}

// Names returns a list of all the managed bridge names.
func (b Bridges) Names() []string {
	bridgeLock.Lock()
	defer bridgeLock.Unlock()

	res := []string{}
	for k := range b.bridges {
		res = append(res, k)
	}

	return res
}

// Lookup returns a bridge by name without creating it if it does not already
// exist. This is intended for read-only lookups where side effects are not
// acceptable.
func (b Bridges) Lookup(name string) (*Bridge, bool) {
	bridgeLock.Lock()
	defer bridgeLock.Unlock()

	if name == "" {
		name = b.Default
	}

	br, ok := b.bridges[name]
	return br, ok
}

// Get a bridge by name. If one doesn't exist, it will be created. Get does not
// return a bridge that a failed destroy left. It finishes that destroy and
// creates a new bridge, or it returns an error when the cleanup fails again.
func (b Bridges) Get(name string) (*Bridge, error) {
	bridgeLock.Lock()
	defer bridgeLock.Unlock()

	if name == "" {
		name = b.Default
	}

	// Test if the bridge already exists
	if v, ok := b.bridges[name]; ok {
		if !v.destroyed() {
			return v, nil
		}

		// a failed destroy left the bridge: finish it before we create a new one
		if err := v.finishDestroy(); err != nil {
			return nil, fmt.Errorf("bridge %v is not destroyed yet: %w", name, err)
		}

		delete(b.bridges, name)
	}

	// Doesn't exist, create it
	if err := b.newBridge(name); err != nil {
		return nil, err
	}

	return b.bridges[name], nil
}

// GetExisting is like Get but refuses to create a bridge: the bridge must
// already be managed or already exist in Open vSwitch (in which case it is
// adopted, like Get does). Otherwise it returns an error naming the bridge.
func (b Bridges) GetExisting(name string) (*Bridge, error) {
	if name == "" {
		name = b.Default
	}

	// a bridge that a failed destroy left is not managed any more
	if br, ok := b.Lookup(name); !ok || br.destroyed() {
		if exists, err := ovsBridgeExists(name); err != nil {
			return nil, err
		} else if !exists {
			return nil, fmt.Errorf("bridge %q %w", name, ErrNotExist)
		}
	}

	return b.Get(name)
}

// HostTaps returns a list of taps that are marked as host taps, excluding
// those created by captures.
func (b Bridges) HostTaps() []Tap {
	bridgeLock.Lock()
	defer bridgeLock.Unlock()

	res := []Tap{}

	for _, br := range b.bridges {
		for _, tap := range br.taps {
			if tap.Host && !tap.capture && !tap.Defunct {
				res = append(res, *tap)
			}
		}
	}

	return res
}

// Info collects `BridgeInfo` for all managed bridges.
func (b Bridges) Info() []BridgeInfo {
	bridgeLock.Lock()
	defer bridgeLock.Unlock()

	res := []BridgeInfo{}

	for _, br := range b.bridges {
		info := BridgeInfo{
			Name:     br.Name,
			PreExist: br.preExist,
			Bonds:    make(map[string][]string),
			Config:   make(map[string]string),
		}

		// Populate trunks
		for k := range br.trunks {
			info.Trunks = append(info.Trunks, k)
		}
		sort.Strings(info.Trunks)

		// Populate tunnels
		for k := range br.tunnels {
			info.Tunnels = append(info.Tunnels, k)
		}
		sort.Strings(info.Tunnels)

		// Populate mirrors
		for k := range br.mirrors {
			info.Mirrors = append(info.Mirrors, k)
		}
		sort.Strings(info.Mirrors)

		// Populate VLANs, skipping the unknown (negative) VLAN of a recovered tap
		vlans := map[int]bool{}
		for _, tap := range br.taps {
			if !tap.capture && !tap.Defunct && tap.VLAN >= 0 {
				vlans[tap.VLAN] = true
			}
		}

		for k, _ := range vlans {
			info.VLANs = append(info.VLANs, k)
		}
		sort.Ints(info.VLANs)

		// Populate bonds
		for k, v := range br.bonds {
			var ifaces []string

			for i := range v {
				ifaces = append(ifaces, i)
			}
			sort.Strings(ifaces)

			info.Bonds[k] = ifaces
		}

		// Populate config
		for k, v := range br.config {
			info.Config[k] = v
		}

		res = append(res, info)
	}

	return res
}

// Destroy calls `Bridge.Destroy` on each bridge, returning the first error.
func (b Bridges) Destroy() error {
	bridgeLock.Lock()
	defer bridgeLock.Unlock()

	for k, br := range b.bridges {
		if err := br.destroy(); err != nil {
			return err
		}

		delete(b.bridges, k)
	}

	return nil
}

// DestroyBridge destroys a bridge by name, removing all of the taps, etc.
// associated with it, even if it returns a netflow file error.
func (b Bridges) DestroyBridge(name string) error {
	bridgeLock.Lock()
	defer bridgeLock.Unlock()

	br, ok := b.bridges[name]
	if !ok {
		return fmt.Errorf("bridge not found: %v", name)
	}

	err := br.destroy()
	if err == nil {
		delete(b.bridges, name)
	}

	return errors.Join(err, br.netflowErr)
}

// ReapTaps calls `Bridge.ReapTaps` on each bridge, returning the joined errors.
// It also finishes bridges that a failed destroy left and forgets them when
// nothing is left to clean up.
func (b Bridges) ReapTaps() error {
	bridgeLock.Lock()
	defer bridgeLock.Unlock()

	var errs []error

	for name, br := range b.bridges {
		if br.destroyed() {
			if err := br.finishDestroy(); err != nil {
				errs = append(errs, err)
			} else {
				delete(b.bridges, name)
			}

			continue
		}

		if err := br.reapTaps(); err != nil {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}

// NamespaceTaps returns the names of the non-defunct taps that the namespace
// owns.
func (b Bridges) NamespaceTaps(namespace string) []string {
	bridgeLock.Lock()
	defer bridgeLock.Unlock()

	var res []string

	for _, br := range b.bridges {
		for _, tap := range br.taps {
			if tap.Namespace == namespace && !tap.Defunct {
				res = append(res, tap.Name)
			}
		}
	}

	return res
}

// FindTap finds a non-defunct Tap with the specified name. This is
// non-deterministic if there are multiple taps with the same name.
func (b Bridges) FindTap(t string) (Tap, error) {
	bridgeLock.Lock()
	defer bridgeLock.Unlock()

	log.Debug("searching for tap %v", t)

	for _, br := range b.bridges {
		for _, tap := range br.taps {
			if tap.Name == t && !tap.Defunct {
				log.Debug("found tap %v on bridge %v", t, br.Name)
				return *tap, nil
			}
		}
	}

	return Tap{}, errors.New("unknown tap")
}

// FindMirror finds the bridge that has a mirror to the tap with the specified
// name. A mirror that Open vSwitch failed to remove stays on its bridge.
func (b Bridges) FindMirror(name string) (*Bridge, bool) {
	bridgeLock.Lock()
	defer bridgeLock.Unlock()

	for _, br := range b.bridges {
		if !br.destroyed() && br.mirrors[name] {
			return br, true
		}
	}

	return nil, false
}
