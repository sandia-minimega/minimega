// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/sandia-minimega/minimega/v2/internal/ron"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

const (
	// fcCloneTag is the VM tag that reports a clone's identity: pending, ok,
	// or an error. It's also the prefix of the cc commands that set it.
	fcCloneTag = "clone_identity"

	// fcCloneDHCPMarker is what the identity script prints if udhcpc is
	// running in the guest.
	fcCloneDHCPMarker = "minimega-clone-dhcp"

	// fcCloneOutputMax is how many bytes of guest output a clone error keeps.
	fcCloneOutputMax = 512

	// fcCloneHostnameMax caps a clone's hostname at the size of a DNS label.
	fcCloneHostnameMax = 63

	// fcCloneNICFunc is a shell function that prints the name of the guest
	// NIC with MAC $1. It skips links with no device, such as bridges.
	fcCloneNICFunc = `mm_nic() {
	for mm_a in /sys/class/net/*/address; do
		mm_d=${mm_a%/address}
		if [ -e "$mm_d/device" ] && [ "$(cat "$mm_a")" = "$1" ]; then
			echo "${mm_d##*/}"
			return 0
		fi
	done
	echo "no NIC has MAC $1" >&2
	return 1
}
`
)

// Tests replace these.
var (
	// fcCloneTimeout is how long a clone waits for its cc client, and then for
	// each cc command to respond, not counting time the VM is paused.
	fcCloneTimeout = 120 * time.Second
	fcClonePoll    = 250 * time.Millisecond

	// LOCK: Assumes vm.lock is held.
	fcCloneConnect = func(vm *FirecrackerVM, i, vlan int, br string) error {
		return vm.networkConnect(i, vlan, br)
	}
)

// fcCloneCC is the part of the ron server that a clone's identity uses.
type fcCloneCC interface {
	HasClient(string) bool
	NewCommand(*ron.Command) int
	GetCommand(int) *ron.Command
	GetExitCode(int, string) (int, error)
	GetResponse(int, bool) (string, error)
	DeleteCommand(int) error
	DeleteResponse(int) error
}

var _ fcCloneCC = (*ron.Server)(nil)

// fcClone is the identity that a restored clone is waiting for.
type fcClone struct {
	from  []string // MAC of each NIC in the snapshot
	vlans []int    // VLAN that each NIC joins once the identity is set
}

func (c *fcClone) copy() *fcClone {
	return &fcClone{from: slices.Clone(c.from), vlans: slices.Clone(c.vlans)}
}

// holdClone sets each NIC to DisconnectedVLAN, so a clone's taps stay off the
// bridge until its identity is set. The NICs keep their VLAN aliases, which is
// what ns save writes.
//
// LOCK: Assumes vm.lock is held.
func (vm *FirecrackerVM) holdClone(from []string) {
	if vm.clone != nil {
		return
	}

	c := &fcClone{}
	for i := range vm.Networks {
		nic := &vm.Networks[i]

		mac := ""
		if i < len(from) {
			mac = strings.ToLower(from[i])
		}
		c.from = append(c.from, mac)

		if nic.Tap != "" {
			c.vlans = append(c.vlans, DisconnectedVLAN)
			continue
		}
		c.vlans = append(c.vlans, nic.VLAN)
		nic.VLAN = DisconnectedVLAN
	}

	vm.clone = c
}

func (vm *FirecrackerVM) heldVLANs() []int {
	vm.lock.Lock()
	defer vm.lock.Unlock()

	if vm.clone == nil {
		return nil
	}

	return slices.DeleteFunc(slices.Clone(vm.clone.vlans), func(vlan int) bool {
		return vlan == DisconnectedVLAN
	})
}

// LOCK: Assumes vm.lock is held.
func (vm *FirecrackerVM) startCloneIdentity() {
	c := vm.clone
	if c == nil {
		return
	}

	var macs []string
	for _, nic := range vm.Networks {
		macs = append(macs, strings.ToLower(nic.MAC))
	}

	vm.Tags[fcCloneTag] = "pending"
	log.Info("vm %v: waiting for cc client to set clone identity", vm.ID)

	go vm.cloneIdentity(vm.gen, vm.UUID, fcCloneScript(c.from, macs, vm.Name), macs)
}

// The cc calls run without vm.lock.
func (vm *FirecrackerVM) cloneIdentity(gen int, uuid, script string, macs []string) {
	alive := func() (bool, error) {
		_, paused, err := vm.cloneCC(gen)
		return paused, err
	}

	s, err := vm.waitCloneClient(gen, uuid)

	var out string
	if err == nil {
		out, err = fcCloneRun(s, uuid, script, alive)
	}

	if err := vm.finishClone(gen, err); err != nil {
		return
	}

	if !slices.Contains(strings.Split(out, "\n"), fcCloneDHCPMarker) {
		return
	}
	if _, err := fcCloneRun(s, uuid, fcCloneDHCPScript(macs), alive); err != nil {
		log.Warn("vm %v: unable to run udhcpc in the clone: %v", vm.ID, err)
	}
}

// cloneCC returns the VM's cc server and whether the VM is paused.
func (vm *FirecrackerVM) cloneCC(gen int) (fcCCServer, bool, error) {
	vm.lock.Lock()
	defer vm.lock.Unlock()

	if vm.gen != gen {
		return nil, false, errors.New("the VM was relaunched or flushed before its identity was set")
	}
	if vm.State == VM_QUIT || vm.State == VM_ERROR {
		return nil, false, fmt.Errorf("the VM is %v", vm.State)
	}

	return vm.cc, vm.State == VM_PAUSED, nil
}

// fcCloneClock times a clone wait, skipping the time that the VM is paused.
type fcCloneClock struct {
	left time.Duration
	last time.Time
}

func newFCCloneClock() *fcCloneClock {
	return &fcCloneClock{left: fcCloneTimeout, last: time.Now()}
}

func (c *fcCloneClock) expired(paused bool) bool {
	now := time.Now()
	if !paused {
		c.left -= now.Sub(c.last)
	}
	c.last = now

	return c.left <= 0
}

func (vm *FirecrackerVM) waitCloneClient(gen int, uuid string) (fcCloneCC, error) {
	clock := newFCCloneClock()

	for {
		cc, paused, err := vm.cloneCC(gen)
		if err != nil {
			return nil, err
		}

		if cc != nil {
			s, ok := cc.(fcCloneCC)
			if !ok {
				return nil, errors.New("the cc server cannot run commands")
			}
			if s.HasClient(uuid) {
				return s, nil
			}
		}

		if clock.expired(paused) {
			return nil, fmt.Errorf("no cc client connected in %v", fcCloneTimeout)
		}
		time.Sleep(fcClonePoll)
	}
}

// fcCloneRun runs script in the guest as one cc command and returns the
// output. alive reports whether the VM is paused, and its error ends the wait.
func fcCloneRun(s fcCloneCC, uuid, script string, alive func() (bool, error)) (string, error) {
	id := s.NewCommand(&ron.Command{
		Command: []string{"sh", "-c", script},
		Filter:  &ron.Filter{UUID: uuid},
		Prefix:  fcCloneTag,
	})
	defer func() {
		if err := s.DeleteCommand(id); err != nil {
			log.Debug("delete cc command %v: %v", id, err)
		}
		if err := s.DeleteResponse(id); err != nil {
			log.Debug("delete cc response %v: %v", id, err)
		}
	}()

	clock := newFCCloneClock()

	for {
		c := s.GetCommand(id)
		if c == nil {
			return "", fmt.Errorf("cc command %v was deleted", id)
		}

		// The exit code arrives after the check-in.
		if slices.Contains(c.CheckedIn, uuid) {
			if code, err := s.GetExitCode(id, uuid); err == nil {
				out, _ := s.GetResponse(id, true)
				out = strings.TrimSpace(out)
				if code == 0 {
					return out, nil
				}

				msg := fmt.Sprintf("cc command exited with status %d", code)
				if text := fcGuestText(out, fcCloneOutputMax); text != "" {
					msg += ": " + text
				}
				return out, errors.New(msg)
			}
		}

		paused, err := alive()
		if err != nil {
			return "", err
		}
		if clock.expired(paused) {
			return "", fmt.Errorf("no response to cc command %v in %v", id, fcCloneTimeout)
		}
		time.Sleep(fcClonePoll)
	}
}

// fcGuestText squeezes the first limit bytes of guest output s onto one line
// for an error message. Unprintable characters are replaced, since the guest
// could otherwise send control sequences to the operator's terminal.
func fcGuestText(s string, limit int) string {
	more := ""
	if len(s) > limit {
		s, more = s[:limit], "..."
	}

	return strings.Map(func(r rune) rune {
		if r == utf8.RuneError || !unicode.IsPrint(r) {
			return '?'
		}
		return r
	}, strings.Join(strings.Fields(s), " ")) + more
}

// finishClone records the result in the clone_identity tag. On failure the
// NICs stay disconnected if that guest is still running, and get their VLANs
// back if it is gone.
func (vm *FirecrackerVM) finishClone(gen int, err error) error {
	vm.lock.Lock()
	defer vm.lock.Unlock()

	c := vm.clone
	vm.clone = nil

	if err == nil && (c == nil || vm.gen != gen) {
		err = errors.New("the VM was relaunched or flushed before its identity was set")
	}

	if err == nil {
		err = vm.connectClone(c)
	}

	if err != nil {
		vm.Tags[fcCloneTag] = err.Error()
		log.Error("vm %v: unable to set clone identity: %v", vm.ID, err)

		if c != nil && vm.gen == gen && vm.State&(VM_QUIT|VM_ERROR) == 0 {
			vm.clone = c
		} else if c != nil {
			vm.releaseClone(c)
		}
		return err
	}

	vm.Tags[fcCloneTag] = "ok"
	log.Info("vm %v: clone identity is set", vm.ID)

	return nil
}

// LOCK: Assumes vm.lock is held.
func (vm *FirecrackerVM) connectClone(c *fcClone) error {
	var errs []string
	for i, vlan := range c.vlans {
		if vlan == DisconnectedVLAN || i >= len(vm.Networks) || vm.Networks[i].VLAN != DisconnectedVLAN {
			continue
		}
		if err := vm.connectCloneNIC(i, vlan); err != nil {
			errs = append(errs, fmt.Sprintf("connect NIC %d: %v", i, err))
		}
	}
	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "; "))
	}

	return nil
}

// connectCloneNIC restores the configured alias, which networkConnect clears
// for a VLAN that was set by number.
//
// LOCK: Assumes vm.lock is held.
func (vm *FirecrackerVM) connectCloneNIC(i, vlan int) error {
	nic := &vm.Networks[i]
	alias := nic.Alias

	if err := fcCloneConnect(vm, i, vlan, nic.Bridge); err != nil {
		return err
	}
	if alias != "" {
		nic.Alias = alias
	}

	return nil
}

// NetworkDisconnect disconnects NIC pos. On a clone that is still waiting for
// its identity, the NIC then stays disconnected once the identity is set.
func (vm *FirecrackerVM) NetworkDisconnect(pos int) error {
	vm.lock.Lock()
	defer vm.lock.Unlock()

	if err := vm.networkDisconnect(pos); err != nil {
		return err
	}

	if c := vm.clone; c != nil && pos < len(c.vlans) {
		c.vlans[pos] = DisconnectedVLAN
		vm.Networks[pos].Alias, vm.Networks[pos].Bridge = "", ""
	}

	return nil
}

// releaseClone gives the NICs back the VLANs that holdClone recorded. Only
// call it once the guest that was waiting for the identity is gone. A NIC
// with no tap only gets its VLAN in the config.
//
// LOCK: Assumes vm.lock is held.
func (vm *FirecrackerVM) releaseClone(c *fcClone) {
	for i, vlan := range c.vlans {
		if vlan == DisconnectedVLAN || i >= len(vm.Networks) || vm.Networks[i].VLAN != DisconnectedVLAN {
			continue
		}

		nic := &vm.Networks[i]
		if nic.Tap == "" || vm.netns == nil {
			nic.VLAN = vlan
			continue
		}
		if err := vm.connectCloneNIC(i, vlan); err != nil {
			log.Error("vm %v: connect NIC %d of the clone: %v", vm.ID, i, err)
		}
	}
}

// fcCloneScript returns the clone's identity script. It gives the guest NIC
// with MAC from[i] the MAC to[i], live if the driver allows that (which keeps
// the NIC's addresses and routes) or else with the NIC down. Setting the
// hostname is allowed to fail.
func fcCloneScript(from, to []string, name string) string {
	var b strings.Builder

	b.WriteString("set -e\n")
	b.WriteString(fcCloneNICFunc)
	for i := range to {
		fmt.Fprintf(&b, "d%d=$(mm_nic %v)\n", i, from[i])
	}
	for i, mac := range to {
		d := fmt.Sprintf(`"$d%d"`, i)
		fmt.Fprintf(&b, "ip link set dev %v address %v 2>/dev/null || { ip link set dev %v down && ip link set dev %v address %v && ip link set dev %v up; }\n", d, mac, d, d, mac, d)
	}
	fmt.Fprintf(&b, "hostname -- %v || true\n", fcShellQuote(fcCloneHostname(name)))
	fmt.Fprintf(&b, "if pidof udhcpc >/dev/null 2>&1; then echo %v; fi\n", fcCloneDHCPMarker)

	return b.String()
}

func fcCloneHostname(name string) string {
	if len(name) <= fcCloneHostnameMax {
		return name
	}

	name = name[:fcCloneHostnameMax]
	for len(name) > 0 && !utf8.ValidString(name) {
		name = name[:len(name)-1]
	}

	return name
}

// fcCloneDHCPScript returns a script that starts udhcpc on each NIC, so the
// clone gets a lease for its new MAC. After three tries udhcpc goes to the
// background and keeps trying: dnsmasq pings each new address for 3 seconds
// before it answers, so many clones at once wait longer than that.
func fcCloneDHCPScript(macs []string) string {
	var b strings.Builder

	b.WriteString("r=0\n")
	b.WriteString(fcCloneNICFunc)
	for _, mac := range macs {
		fmt.Fprintf(&b, "d=$(mm_nic %v) && udhcpc -i \"$d\" -b -q -t 3 -A 3 || r=1\n", mac)
	}
	b.WriteString("exit $r\n")

	return b.String()
}

func fcShellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
