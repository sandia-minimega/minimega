// Copyright 2016-2021 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package bridge

import (
	"fmt"
	"os"
	"path/filepath"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// CreateTapName will return the next created tap name from the name channel
func (b *Bridge) CreateTapName() string {
	bridgeLock.Lock()
	defer bridgeLock.Unlock()

	return b.nextTapName()
}

func (b *Bridge) nextTapName() string {
	return nextTapName(b.tapChan, b.bridges)
}

// nextTapName returns the next name that no device and no tap record of the
// bridges has. NewBridges checks a name when it makes it, and a device can take
// the name after that. The record of a recovered tap can stay when its device
// goes away. Assumes bridgeLock is held.
func nextTapName(names chan string, bridges map[string]*Bridge) string {
	for {
		name := <-names

		if _, err := os.Lstat(filepath.Join("/sys/class/net", name)); err != nil && !tapRecorded(bridges, name) {
			return name
		}
	}
}

// tapRecorded returns true when one of the bridges has a record of the tap.
// Assumes bridgeLock is held.
func tapRecorded(bridges map[string]*Bridge, tap string) bool {
	for _, br := range bridges {
		if _, ok := br.taps[tap]; ok {
			return true
		}
	}

	return false
}

// CreateTap creates a new tap and adds it to the bridge. mac is the MAC
// address to assign to the interface. vlan is the VLAN for the traffic.
// If a name is not provided, one will be automatically generated
func (b *Bridge) CreateTap(tap, mac string, vlan int) (string, error) {
	bridgeLock.Lock()
	defer bridgeLock.Unlock()

	log.Info("creating tap on bridge %v: %v %v", b.Name, mac, vlan)

	// reap taps before creating to avoid someone killing/restarting a vm
	// faster than the periodic tap reaper
	b.reapTaps()

	if tap == "" {
		tap = b.nextTapName()
	}

	var created bool

	err := createTap(tap)
	if err == nil {
		created = true
		delete(keptQos, tap)
		err = upInterface(tap, false)
	}
	if err == nil {
		err = b.addTap(tap, mac, vlan, false)
	}

	if err != nil {
		// clean up the tap we created
		if created {
			if err := destroyTap(tap); err != nil {
				// Welp, we're boned
				log.Error("zombie tap -- %v %v", tap, err)
			}
		}

		return "", err
	}

	return tap, nil
}

// CreateTap creates a new tap that is on no bridge, for an interface that is
// disconnected. `Bridge.AddTap` can put the tap on a bridge later.
func (b Bridges) CreateTap() (string, error) {
	bridgeLock.Lock()
	defer bridgeLock.Unlock()

	tap := nextTapName(b.tapChan, b.bridges)

	log.Info("creating tap on no bridge: %v", tap)

	if err := createTap(tap); err != nil {
		return "", err
	}

	if err := upInterface(tap, false); err != nil {
		if err := destroyTap(tap); err != nil {
			log.Error("zombie tap -- %v %v", tap, err)
		}

		return "", err
	}

	return tap, nil
}

// CreateHostTap creates and adds a host tap to a bridge. If a name is not
// provided, one will be automatically generated.
func (b *Bridge) CreateHostTap(tap string, lan int) (string, error) {
	bridgeLock.Lock()
	defer bridgeLock.Unlock()

	if tap == "" {
		tap = b.nextTapName()
	}

	if err := b.createHostTap(tap, lan); err != nil {
		return "", err
	}

	return tap, nil
}

func (b *Bridge) createHostTap(tap string, lan int) error {
	log.Info("creating host tap on bridge: %v %v", b.Name, tap)

	// reap taps before creating to avoid someone killing/restarting a vm
	// faster than the periodic tap reaper
	b.reapTaps()

	if _, ok := b.taps[tap]; ok {
		return fmt.Errorf("tap already on bridge")
	}

	if err := b.addTap(tap, "", lan, true); err != nil {
		return err
	}

	if err := upInterface(tap, true); err != nil {
		// Clean up the tap we just created
		if err := b.destroyTap(tap); err != nil {
			// Welp, we're boned
			log.Error("zombie tap -- %v %v", tap, err)
		}

		return err
	}

	return nil
}

func (b *Bridge) RecoverTap(tap, mac string, lan int, host bool) error {
	bridgeLock.Lock()
	defer bridgeLock.Unlock()

	b.taps[tap] = &Tap{
		Name:   tap,
		Bridge: b.Name,
		VLAN:   lan,
		MAC:    mac,
		Host:   host,

		qosUnknown: true,
	}

	return nil
}

// AddTap adds an existing tap to the bridge. Can be used in conjunction with
// `Bridge.RemoveTap` to relocate tap to a different bridge or VLAN.
func (b *Bridge) AddTap(tap, mac string, lan int, host bool) error {
	bridgeLock.Lock()
	defer bridgeLock.Unlock()

	return b.addTap(tap, mac, lan, host)
}

func (b *Bridge) addTap(tap, mac string, lan int, host bool) error {
	log.Info("adding tap on bridge: %v %v %v %v %v", b.Name, tap, mac, lan, host)

	// reap taps before adding to avoid someone killing/restarting a vm faster
	// than the periodic tap reaper
	b.reapTaps()

	if _, ok := b.taps[tap]; ok {
		return fmt.Errorf("tap already on bridge")
	}

	err := ovsAddPort(b.Name, tap, lan, host)
	if err == errAlreadyExists {
		if _, bond := b.bonds[tap]; bond || b.trunks[tap] || b.tunnels[tap] {
			return fmt.Errorf("%v is a trunk, tunnel, or bond port of bridge %v", tap, b.Name)
		}

		// an earlier minimega can have made this port: its host taps are internal,
		// and a reboot leaves the ports of its VM taps with no device
		if host {
			typ, err := ovsInterfaceType(tap)
			if err != nil {
				return fmt.Errorf("port %v already exists: %w", tap, err)
			}

			_, err = os.Lstat(filepath.Join("/sys/class/net", tap))
			if typ != "internal" && (typ != "" || err == nil) {
				return fmt.Errorf("port %v already exists and is not a host tap", tap)
			}
		}

		// Special case -- tap is already on bridge... try to remove it first
		// and then add it again.
		log.Info("tap %v is already on bridge, adding again", tap)
		if err = ovsDelPort(b.Name, tap); err == nil {
			err = ovsAddPort(b.Name, tap, lan, host)
		}
	}

	if err != nil {
		return err
	}

	b.forgetEdgePort(tap)

	b.taps[tap] = &Tap{
		Name:   tap,
		Bridge: b.Name,
		VLAN:   lan,
		MAC:    mac,
		Host:   host,
	}

	return nil
}

// SetTapQinQ updates the port table in OVS to set the VLAN mode for the given
// tap to dot1q-tunnel and the outer VLAN tag for the tunnel to the given VLAN
// ID.
func (b *Bridge) SetTapQinQ(tap string, outer int) error {
	bridgeLock.Lock()
	defer bridgeLock.Unlock()

	return ovsSetPortQinQ(tap, outer)
}

// DestroyTap removes a tap from the bridge and marks it as defunct. See
// `Bridge.ReapTaps` to clean up defunct taps. The tap mirrors from and to the
// tap go away. An error of a mirror from the tap is only in the log.
func (b *Bridge) DestroyTap(tap string) error {
	bridgeLock.Lock()
	defer bridgeLock.Unlock()

	mirrorErr := b.dropMirror(tap)
	b.dropTapMirrors(tap)

	// always destroy the tap, even if removing the mirror failed
	if err := b.destroyTap(tap); err != nil {
		return err
	}

	return mirrorErr
}

// destroyTap marks the tap as defunct. ReapTaps will actually remove the tap
// from the bridge, destroy the underlying device, and remove the tap from the
// list of taps on the bridge.
func (b *Bridge) destroyTap(t string) error {
	log.Info("destroying tap on bridge: %v %v", b.Name, t)

	tap, ok := b.taps[t]
	if !ok {
		return fmt.Errorf("unknown tap: %v", t)
	}

	tap.Defunct = true

	b.failTapCaptures(t)

	if tap.Host {
		// Tap is managed by OVS -- calling del-port will delete it for us.
		return nil
	}

	if tap.Bond != "" {
		bond, ok := b.bonds[tap.Bond]
		if ok {
			if len(bond) > 1 {
				// the bond keeps its other taps
				if err := ovsDelBondTap(tap.Bond, tap.Name); err != nil {
					log.Error("failed to remove tap %v from bond %v on bridge %v: %v", tap.Name, tap.Bond, b.Name, err)
				}
			}

			delete(bond, tap.Name)

			if len(bond) == 0 {
				if err := b.deleteBond(tap.Bond); err != nil {
					log.Error("failed to delete empty bond port %v on bridge %v: %v", tap.Bond, b.Name, err)
				}
			}
		}
	}

	tap.deleteLink = true

	return nil
}

// RemoveTap removes a tap from the bridge but doesn't remove the underlying
// device so that it may be added to another bridge. See `Bridge.AddTap`. The
// tap mirrors from and to the tap go away. See `Bridge.RestoreQos` for its QoS.
func (b *Bridge) RemoveTap(tap string) error {
	bridgeLock.Lock()
	defer bridgeLock.Unlock()

	log.Info("removing tap from bridge: %v %v", b.Name, tap)

	t, ok := b.taps[tap]
	if !ok {
		return fmt.Errorf("unknown tap: %v", tap)
	}

	if t.Defunct {
		// keep the tap, so that reapTaps can remove what DestroyTap marked
		return nil
	}

	if t.Bond == "" {
		if err := ovsDelPort(b.Name, tap); err != nil {
			return err
		}
	} else {
		bond, ok := b.bonds[t.Bond]
		if ok {
			if len(bond) > 1 {
				// the bond keeps its other taps
				if err := ovsDelBondTap(t.Bond, tap); err != nil {
					return err
				}
			}

			vlan := bond[t.Name]
			delete(bond, t.Name)

			if len(bond) == 0 {
				if err := b.deleteBond(t.Bond); err != nil {
					bond[t.Name] = vlan
					return err
				}
			}
		}
	}

	delete(b.taps, tap)
	b.dropTapMirrors(tap)

	// a tap with no QoS keeps the entry of an earlier RemoveTap
	if t.qos != nil {
		keptQos[tap] = t.qos
	}

	return nil
}

// addOpenflow adds an openflow rule to the bridge using `ovs-ofctl`.
func (b *Bridge) addOpenflow(filter string) error {
	out, err := processWrapper("ovs-ofctl", "add-flow", b.Name, filter)
	if err != nil {
		return fmt.Errorf("add openflow failed: %v: %v", err, out)
	}

	return nil
}
