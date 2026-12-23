// Copyright 2016-2022 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package bridge

import (
	"fmt"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// nextBondName returns the next name that no bridge uses for a bond, a tap, or a
// trunk, such as a bond that RecoverBond added. It assumes that bridgeLock is
// held.
func (b *Bridge) nextBondName() string {
	for {
		name := <-b.bondChan

		var used bool
		for _, br := range b.bridges {
			_, bond := br.bonds[name]
			_, tap := br.taps[name]
			used = used || bond || tap || br.trunks[name]
		}

		if !used {
			return name
		}
	}
}

func (b *Bridge) AddBond(name, mode, lacp string, fallback bool, interfaces map[string]int, vlan int) (string, error) {
	bridgeLock.Lock()
	defer bridgeLock.Unlock()

	if name == "" {
		name = b.nextBondName()
	}

	log.Info("adding bond %v on bridge %v", name, b.Name)

	if _, ok := b.bonds[name]; ok {
		return name, fmt.Errorf("bond %v already exists on bridge %v", name, b.Name)
	}

	// validate before touching OVS so a bad config never strands the taps
	var opts []string
	// https://www.man7.org/linux/man-pages/man5/ovs-vswitchd.conf.db.5.html#Port_TABLE
	// https://access.redhat.com/documentation/en-us/red_hat_openstack_platform/13/html/advanced_overcloud_customization/overcloud-network-interface-bonding#open-vswitch-bonding-options
	switch mode {
	case "active-backup", "balance-slb", "balance-tcp":
		if mode == "balance-tcp" && lacp == "off" {
			return name, fmt.Errorf("LACP mode must be set to active or passive for balance-tcp bond mode")
		}

		opts = append(opts, fmt.Sprintf("lacp=%s", lacp))

		if lacp != "off" && fallback {
			opts = append(opts, "other_config:lacp-fallback-ab=true")
		}

		opts = append(opts, fmt.Sprintf("bond_mode=%s", mode))
	default:
		return name, fmt.Errorf("unsupported bond mode provided: %s", mode)
	}

	// Remove the taps and add the bond in one transaction, so that a failure
	// leaves the taps on the bridge.
	var args []string
	bond := []string{"--", "add-bond", b.Name, name}

	for iface := range interfaces {
		args = append(args, "--", "del-port", b.Name, iface)
		bond = append(bond, iface)
	}

	if len(interfaces) == 1 {
		// add-bond wants two interfaces or more, and a bond can lose all but one.
		// ovs-vsctl refuses a name such as a:b with no quotes.
		iface := bond[len(bond)-1]
		bond = []string{
			"--", "--id=@i", "create", "interface", fmt.Sprintf("name=%q", iface),
			"--", "--id=@p", "create", "port", fmt.Sprintf("name=%q", name), "interfaces=@i",
			"--", "add", "bridge", b.Name, "ports", "@p",
		}
	}

	args = append(args, bond...)
	args = append(args, "--", "set", "port", name, fmt.Sprintf("tag=%v", vlan))
	args = append(args, opts...)

	if _, err := ovsCmdWrapper(args); err != nil {
		return name, fmt.Errorf("add bond failed: %v", err)
	}

	// can't avoid looping over interfaces twice...
	// at least it won't ever be a big slice
	for iface := range interfaces {
		// a mirror does not follow its tap into the bond
		b.dropTapMirrors(iface)

		if tap, ok := b.taps[iface]; ok {
			tap.Bond = name
			b.taps[iface] = tap

			// the bond exists now, so an error of tc is only in the log
			if err := tap.applyQos(); err != nil {
				log.Error("%v", err)
			}
		} else {
			// not really ever expected to happen...
			log.Error("well this is awkward... tap %v isn't known on bridge %v", iface, b.Name)
		}
	}

	b.bonds[name] = interfaces
	b.forgetEdgePort(name)
	b.edgeHook()

	return name, nil
}

func (b *Bridge) RecoverBond(name string, interfaces map[string]int) error {
	bridgeLock.Lock()
	defer bridgeLock.Unlock()

	for iface := range interfaces {
		if _, ok := b.taps[iface]; !ok {
			return fmt.Errorf("well this is awkward... tap %v isn't known on bridge %v", iface, b.Name)
		}
	}

	for iface := range interfaces {
		b.taps[iface].Bond = name
	}

	b.bonds[name] = interfaces
	return nil
}

func (b *Bridge) DeleteBond(name string) error {
	bridgeLock.Lock()
	defer bridgeLock.Unlock()

	return b.deleteBond(name)
}

func (b *Bridge) deleteBond(name string) error {
	log.Info("deleting bond %v on bridge %v", name, b.Name)

	if _, ok := b.bonds[name]; !ok {
		return fmt.Errorf("bond %v does not exist on bridge %v", name, b.Name)
	}

	// Remove the bond and add its taps in one transaction, so that a failure
	// leaves the bond as it is.
	args := []string{"del-port", b.Name, name}
	for iface, vlan := range b.bonds[name] {
		args = append(args, "--", "add-port", b.Name, iface)
		if vlan != 0 {
			args = append(args, fmt.Sprintf("tag=%v", vlan))
		}
	}

	if _, err := ovsCmdWrapper(args); err != nil {
		return fmt.Errorf("failed to delete bond %v on bridge %v: %w", name, b.Name, err)
	}

	for iface := range b.bonds[name] {
		b.forgetEdgePort(iface)

		if tap, ok := b.taps[iface]; ok {
			tap.Bond = ""

			if err := tap.applyQos(); err != nil {
				log.Error("%v", err)
			}
		} else {
			// not really ever expected to happen...
			log.Error("well this is awkward... tap %v isn't known on bridge %v", iface, b.Name)
		}
	}

	delete(b.bonds, name)
	b.edgeHook()

	return nil
}
