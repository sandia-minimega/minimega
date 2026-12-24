// Copyright (2012) Sandia Corporation.
// Under the terms of Contract DE-AC04-94AL85000 with Sandia Corporation,
// the U.S. Government retains certain rights in this software.

package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/bridge"
	"github.com/sandia-minimega/minimega/v2/internal/vlans"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

const (
	DisconnectedVLAN = -1

	// UnknownVLAN is the VLAN of a connected interface in a saved configuration
	// whose alias has no entry. Open vSwitch refuses it as a tag.
	UnknownVLAN = -2
)

const (
	DefaultBridge = "mega_bridge"
	TapFmt        = "mega_tap%v"
	BondFmt       = "mega_bond%v"
	TapReapRate   = time.Second
)

type Tap struct {
	lan  int
	host bool
}

var bridges = bridge.NewBridges(DefaultBridge, TapFmt, BondFmt)

// reapTaps removes the defunct taps on all bridges now. It logs an error because
// the work that marked the taps is already done and the periodic reaper retries.
func reapTaps() {
	if err := runReaper(); err != nil {
		log.Error("reaping taps: %v", err)
	}
}

// runReaper calls bridges.ReapTaps. The reaper can finish the destroy of a bridge
// that failed before, and then runReaper takes the bridge out of the bridges file.
func runReaper() error {
	before := bridges.Names()
	err := bridges.ReapTaps()
	after := bridges.Names()

	if slices.ContainsFunc(before, func(name string) bool { return !slices.Contains(after, name) }) {
		writeState("bridges", bridgeInfo)
	}

	return err
}

// tapReaperStart periodically calls runReaper
func tapReaperStart() {
	go func() {
		for {
			time.Sleep(TapReapRate)
			log.Debugln("periodic reapTaps")
			if err := runReaper(); err != nil {
				log.Errorln(err)
			}
		}
	}()
}

// addName adds name to set, which is Taps or Mirrors.
func (n *Namespace) addName(set map[string]bool, name string) {
	n.tapMu.Lock()
	defer n.tapMu.Unlock()

	set[name] = true
}

// delName removes name from set, which is Taps or Mirrors.
func (n *Namespace) delName(set map[string]bool, name string) {
	n.tapMu.Lock()
	defer n.tapMu.Unlock()

	delete(set, name)
}

// hasName returns true if set, which is Taps or Mirrors, has name.
func (n *Namespace) hasName(set map[string]bool, name string) bool {
	n.tapMu.Lock()
	defer n.tapMu.Unlock()

	return set[name]
}

// listNames returns the sorted names of set, which is Taps or Mirrors.
func (n *Namespace) listNames(set map[string]bool) []string {
	n.tapMu.Lock()
	defer n.tapMu.Unlock()

	return slices.Sorted(maps.Keys(set))
}

// liveTap returns true if a bridge has the tap of the namespace. If not, it
// forgets the host tap name, for example of a tap that went away with its bridge.
// Another namespace can have a new tap with that name.
func (n *Namespace) liveTap(name string) bool {
	if tap, err := bridges.FindTap(name); err != nil || tap.Namespace != n.Name {
		n.delName(n.Taps, name)
		return false
	}

	return true
}

// liveMirror returns true if the namespace has the mirror to tap. It forgets the
// name of a mirror that is gone. Another namespace can have a new mirror to a tap
// with that name.
func (n *Namespace) liveMirror(tap string) bool {
	if !n.hasName(n.Mirrors, tap) {
		return false
	}

	if owner, ok := bridges.MirrorOwner(tap); !ok || owner != n.Name {
		n.delName(n.Mirrors, tap)
		return false
	}

	return true
}

// destroy all bridges
func bridgesDestroy() error {
	if err := bridges.Destroy(); err != nil {
		return err
	}

	// the host taps went away with their bridges. Do not write the file: nuke
	// removes the base directory before this.
	if err := os.Remove(filepath.Join(*f_base, "taps")); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("could not remove taps file: %v", err)
	}

	// Clean up bridges file
	bridgeFile := filepath.Join(*f_base, "bridges")
	if err := os.Remove(bridgeFile); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("could not remove bridge file: %v", err)
	}

	return nil
}

// getBridge is a wrapper for `bridges.Get` that gets the bridge and then
// updates the bridges state file on disk.
func getBridge(b string) (*bridge.Bridge, error) {
	br, err := bridges.Get(b)

	// before an error, Get can finish the destroy of an old bridge
	writeState("bridges", bridgeInfo)

	if err != nil {
		return nil, err
	}

	return br, nil
}

// getExistingBridge is like getBridge but returns an error rather than
// creating a bridge that does not exist.
func getExistingBridge(b string) (*bridge.Bridge, error) {
	br, err := bridges.GetExisting(b)

	// see getBridge
	writeState("bridges", bridgeInfo)

	if err != nil {
		return nil, err
	}

	return br, nil
}

// findBridge is getExistingBridge with the error of "bridge destroy" for a bridge
// that does not exist. phenix reads this error.
func findBridge(b string) (*bridge.Bridge, error) {
	br, err := getExistingBridge(b)
	if errors.Is(err, bridge.ErrNotExist) {
		if b == "" {
			b = DefaultBridge
		}
		return nil, fmt.Errorf("bridge not found: %v", b)
	}

	return br, err
}

// bridgeInfo returns formatted information about all the bridges.
func bridgeInfo() string {
	info := bridges.Info()
	if len(info) == 0 {
		return ""
	}

	var o bytes.Buffer
	w := new(tabwriter.Writer)
	w.Init(&o, 5, 0, 1, ' ', 0)
	fmt.Fprintf(w, "Bridge\tExisted before minimega\tActive VLANS\n")
	for _, i := range info {
		fmt.Fprintf(w, "%v\t%v\t%v\n", i.Name, i.PreExist, i.VLANs)
	}

	w.Flush()
	return o.String()
}

// hostTapCreate creates a host tap based on the supplied arguments.
func hostTapCreate(ns, b, tap string, v int) (string, error) {
	if b == "" {
		b = DefaultBridge
	}

	if isReserved(b) {
		return "", fmt.Errorf("`%s` is a reserved word -- cannot use for bridge name", b)
	}

	if isReserved(tap) {
		return "", fmt.Errorf("`%s` is a reserved word -- cannot use for tap name", tap)
	}

	br, err := getBridge(b)
	if err != nil {
		return "", err
	}

	tap, err = br.CreateHostTap(tap, v)
	if err == nil {
		br.SetTapOwner(tap, ns, "")
		writeState("taps", hostTapInfo)
	}

	return tap, err
}

// hostTapList populates resp with information about all the host taps.
func hostTapList(ns *Namespace, resp *minicli.Response) {
	resp.Header = []string{"bridge", "tap", "vlan"}
	resp.Tabular = [][]string{}

	// find all the host taps first
	for _, tap := range bridges.HostTaps() {
		if !ns.hasName(ns.Taps, tap.Name) || tap.Namespace != ns.Name {
			continue
		}

		row := []string{
			tap.Bridge, tap.Name, printVLAN(ns.Name, tap.VLAN),
		}

		resp.Tabular = append(resp.Tabular, row)
	}
}

// hostTapDelete deletes a host tap by name or all host taps if Wildcard is
// specified.
func hostTapDelete(ns *Namespace, s string) error {
	// helper to find and delete a tap t
	delTap := func(t string) error {
		// the tap is also gone when only its mirror gave an error
		defer ns.liveTap(t)

		tap, err := bridges.FindTap(t)
		if err != nil {
			return err
		} else if !tap.Host {
			return errors.New("not a host tap")
		} else if !ns.hasName(ns.Taps, tap.Name) || tap.Namespace != ns.Name {
			return errors.New("not a host tap in active namespace")
		}

		br, err := getBridge(tap.Bridge)
		if err != nil {
			return err
		}

		return br.DestroyTap(tap.Name)
	}

	var err error

	if s == Wildcard {
		// try every tap, so that one error does not keep the others
		var errs []error
		for _, tap := range ns.listNames(ns.Taps) {
			if !ns.liveTap(tap) {
				continue
			}
			if err := delTap(tap); err != nil {
				errs = append(errs, fmt.Errorf("%v: %w", tap, err))
			}
		}

		err = errors.Join(errs...)
	} else {
		err = delTap(s)
	}

	writeState("taps", hostTapInfo)

	// remove the deleted taps before the command returns
	reapTaps()

	return err
}

func recoverHostTaps() error {
	f, err := os.Open(filepath.Join(*f_base, "taps"))
	if err == nil {
		defer f.Close()

		var (
			scanner = bufio.NewScanner(f)
			skip    = true

			fromPort, bad bool
		)

		for scanner.Scan() {
			if skip {
				// skip first line in file (header data)
				skip = false
				continue
			}

			port, err := recoverHostTap(scanner.Text())
			if err != nil {
				log.Error("skipping row %q of the taps file: %v", scanner.Text(), err)
				bad = true
			}
			fromPort = fromPort || port
		}

		if err := scanner.Err(); err != nil {
			return fmt.Errorf("unable to process taps file: %w", err)
		}

		// a new alias can get the name of an alias that is gone. The write would lose
		// a bad row, which a later recovery can still read.
		if fromPort && !bad {
			writeState("taps", hostTapInfo)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("unable to open taps file: %w", err)
	}

	return nil
}

// recoverHostTap adds the host tap of one row of the taps file to its bridge. It
// returns true when the row has an alias that is gone, and the VLAN is from the port
// of the tap: an older minimega left the alias in the file after "clear vlans".
func recoverHostTap(line string) (bool, error) {
	r, err := parseHostTap(line)
	if err != nil {
		return false, err
	}

	// find the VLAN first, so that a bad row makes no bridge
	vlan, err := vlans.GetVLAN("", r.alias)
	if err == vlans.ErrUnallocated && !strings.Contains(r.alias, vlans.AliasSep) {
		// the number of a VLAN with no alias; an alias can look like a number
		vlan, err = vlans.ParseVLAN("", r.alias)
	}
	fromPort := errors.Is(err, vlans.ErrUnallocated)
	if fromPort {
		ports, perr := bridge.PortVLANs()
		if perr == nil {
			vlan, perr = portVLAN(ports, r.tap)
		}
		if perr != nil {
			err = fmt.Errorf("%w: %w", err, perr)
		} else {
			err = nil
		}
	}
	if err != nil {
		return false, fmt.Errorf("unable to get VLAN ID for alias %s on host tap %s: %w", r.alias, r.tap, err)
	}

	br, err := bridges.Get(r.bridge)
	if err != nil {
		return false, fmt.Errorf("unable to get bridge %s for host tap %s: %w", r.bridge, r.tap, err)
	}

	if fromPort {
		log.Warn("alias %q of host tap %v has no VLAN, using VLAN %v of its port", r.alias, r.tap, vlan)
	}
	br.RecoverTap(r.tap, "", vlan, true)
	if r.namespace == "" {
		return fromPort, nil
	}

	br.SetTapOwner(r.tap, r.namespace, "")

	// no command accepts such a name, so make no namespace for it
	if !validName.MatchString(r.namespace) {
		log.Error("no namespace has host tap %v: bad namespace name %q", r.tap, r.namespace)
		return fromPort, nil
	}

	ns := GetOrCreateNamespace(r.namespace)
	ns.addName(ns.Taps, r.tap)

	return fromPort, nil
}

// cleanKeep returns the mirror kinds that the clean-up at start keeps. With
// -recover, it keeps the tap mirrors, which recoverMirrors takes back.
func cleanKeep(recovering bool) []string {
	if recovering {
		return []string{bridge.MirrorKindTap}
	}

	return nil
}

// recoverMirrors takes back the tap mirrors of the recovered taps and adds
// them to the mirrors of their namespaces. Run it after the taps are
// recovered.
func recoverMirrors() {
	infos, err := bridges.RecoverMirrors()
	if err != nil {
		log.Warn("unable to recover tap mirrors: %v", err)
	}

	adoptMirrors(infos, GetOrCreateNamespace)
}

// adoptMirrors adds the recovered mirrors to the mirrors of the namespaces
// that get returns.
func adoptMirrors(infos []bridge.MirrorInfo, get func(string) *Namespace) {
	for _, m := range infos {
		if m.Namespace != "" {
			ns := get(m.Namespace)
			ns.addName(ns.Mirrors, m.Output)
		}
	}
}

// hostTapRecord is one line of the host taps recovery file.
type hostTapRecord struct {
	bridge, tap, alias, namespace string
}

// parseHostTap parses one line of the host taps recovery file. A line without
// the namespace column takes the namespace from the VLAN alias.
func parseHostTap(line string) (hostTapRecord, error) {
	fields := splitArgs(line)

	switch len(fields) {
	case 3:
		a := vlans.ParseAlias("", fields[2])
		return hostTapRecord{fields[0], fields[1], fields[2], a.Namespace}, nil
	case 4:
		return hostTapRecord{fields[0], fields[1], fields[2], fields[3]}, nil
	}

	return hostTapRecord{}, fmt.Errorf("expected three or four columns in taps file: got %d", len(fields))
}

// hostTapInfo returns formatted information about all the host taps.
func hostTapInfo() string {
	return formatHostTaps(bridges.HostTaps())
}

// formatHostTaps returns the host taps recovery file contents for taps.
func formatHostTaps(taps []bridge.Tap) string {
	if len(taps) == 0 {
		return ""
	}

	var o bytes.Buffer

	// no tabwriter: it writes a form feed of an alias as the end of the line
	fmt.Fprintf(&o, "Bridge Tap VLAN Namespace\n")

	for _, t := range taps {
		alias := strings.TrimSuffix(vlans.PrintVLAN("", t.VLAN), fmt.Sprintf(" (%d)", t.VLAN))
		fmt.Fprintf(&o, "%v %v %v %v\n", t.Bridge, t.Name, quoteArg(alias), t.Namespace)
	}

	return o.String()
}

func mirrorDelete(ns *Namespace, name string) error {
	delMirror := func(m string) error {
		defer ns.liveMirror(m)

		owner, ok := bridges.MirrorOwner(m)
		if !ns.hasName(ns.Mirrors, m) || (ok && owner != ns.Name) {
			return errors.New("not a valid mirror")
		}

		tap, err := bridges.FindTap(m)
		if err != nil {
			return err
		}

		br, err := getBridge(tap.Bridge)
		if err != nil {
			return err
		}

		return br.DestroyMirror(m)
	}

	if name == Wildcard || name == "" {
		// try every mirror, so that one error does not keep the others
		var errs []error
		for _, mirror := range ns.listNames(ns.Mirrors) {
			if !ns.liveMirror(mirror) {
				continue
			}
			if err := delMirror(mirror); err != nil {
				errs = append(errs, fmt.Errorf("%v: %w", mirror, err))
			}
		}

		return errors.Join(errs...)
	}

	return delMirror(name)
}

// mirrorDeleteVM looks up the name of the interface(s) for the VM and then
// calls mirrorDelete on them.
func mirrorDeleteVM(ns *Namespace, svm, si string) error {
	vm := ns.FindVM(svm)
	if vm == nil {
		return vmNotFound(svm)
	}

	// delete all mirrors for all interfaces
	if si == Wildcard {
		// try every mirror, so that one error does not keep the others
		var errs []error
		for _, nic := range vm.GetNetworks() {
			if ns.liveMirror(nic.Tap) {
				errs = append(errs, mirrorDelete(ns, nic.Tap))
			}
		}

		return errors.Join(errs...)
	}

	i, err := strconv.Atoi(si)
	if err != nil {
		return fmt.Errorf("invalid interface number: `%v`", si)
	}

	nic, err := vm.GetNetwork(i)
	if err != nil {
		return err
	}

	return mirrorDelete(ns, nic.Tap)
}
