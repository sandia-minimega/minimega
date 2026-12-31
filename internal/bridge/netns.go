// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

//go:build linux

package bridge

import (
	"errors"
	"fmt"
	"os"
	"runtime"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
	"golang.org/x/sys/unix"
)

// netnsSelf is the network namespace of the calling thread.
const netnsSelf = "/proc/thread-self/ns/net"

// Tests replace these.
var (
	netnsUnshare = func() error { return unix.Unshare(unix.CLONE_NEWNET) }
	netnsSetns   = func(fd int) error { return unix.Setns(fd, unix.CLONE_NEWNET) }

	netnsAddVeth   = addNetnsVeth
	netnsSetupHost = setupNetnsHost
	netnsSetupTap  = setupNetnsTap
	netnsDelLink   = DeleteLink
)

// The caller must hold bridgeLock. Tests replace it.
var netnsAddTap = func(b *Bridge, tap, mac string, vlan int) error {
	return b.addTap(tap, mac, vlan, false)
}

// Netns is an unnamed network namespace (nothing in /run/netns) that minimega
// holds open as a file descriptor.
type Netns struct {
	f  *os.File
	fd int
}

// NewNetns creates a network namespace.
func NewNetns() (*Netns, error) {
	var ns *Netns

	err := onNetnsThread(func() (bool, error) {
		orig, err := os.Open(netnsSelf)
		if err != nil {
			return true, fmt.Errorf("create netns: %w", err)
		}
		defer orig.Close()

		if err := netnsUnshare(); err != nil {
			return true, fmt.Errorf("create netns: %w", err)
		}

		f, openErr := os.Open(netnsSelf)

		if err := netnsSetns(int(orig.Fd())); err != nil {
			if f != nil {
				f.Close()
			}
			return false, fmt.Errorf("create netns: restore thread netns: %w", err)
		}
		if openErr != nil {
			return true, fmt.Errorf("create netns: %w", openErr)
		}

		ns = &Netns{f: f, fd: int(f.Fd())}
		return true, nil
	})

	return ns, err
}

// Path returns a path to the namespace, e.g. for `jailer --netns`. It only
// works while minimega holds the namespace open.
func (ns *Netns) Path() string {
	if ns == nil || ns.f == nil {
		return ""
	}

	return fmt.Sprintf("/proc/%d/fd/%d", os.Getpid(), ns.fd)
}

// Close releases the namespace. The kernel removes it and its links once no
// process is left in it.
func (ns *Netns) Close() error {
	if ns == nil || ns.f == nil {
		return nil
	}

	err := ns.f.Close()
	ns.f = nil
	return err
}

// Do runs fn on an OS thread in the namespace. Goroutines that fn starts run
// outside of it.
func (ns *Netns) Do(fn func() error) error {
	if ns == nil || ns.f == nil {
		return fmt.Errorf("netns is closed")
	}

	return onNetnsThread(func() (bool, error) {
		orig, err := os.Open(netnsSelf)
		if err != nil {
			return true, fmt.Errorf("enter netns: %w", err)
		}
		defer orig.Close()

		if err := netnsSetns(ns.fd); err != nil {
			return true, fmt.Errorf("enter netns: %w", err)
		}

		ferr := fn()

		if err := netnsSetns(int(orig.Fd())); err != nil {
			return false, fmt.Errorf("leave netns: %w", err)
		}

		return true, ferr
	})
}

// onNetnsThread runs fn on a new locked OS thread. If fn returns false, the
// thread is stuck in another namespace, so it stays locked and Go discards it
// when the goroutine exits.
func onNetnsThread(fn func() (bool, error)) error {
	ch := make(chan error, 1)

	go func() {
		runtime.LockOSThread()
		restored, err := fn()
		if restored {
			runtime.UnlockOSThread()
		}
		ch <- err
	}()

	return <-ch
}

// DeleteLink deletes the named link in minimega's network namespace. Deleting
// one end of a veth pair deletes both.
func DeleteLink(name string) error {
	c, err := nlDial()
	if err != nil {
		return err
	}
	defer c.Close()

	return c.linkDel(name)
}

// CreateNetnsTap connects a tap in the network namespace ns to the bridge. It
// creates a veth pair with the host end on the bridge and the peer vm<index>
// in ns, then a tap fc<index> in ns owned by uid, and uses tc to redirect all
// traffic between vm<index> and fc<index>. mac is the guest MAC address, used
// to snoop the guest's IP addresses. It returns the name of the host end and
// its MTU.
//
// The netlink work runs without the bridge lock, and with OVSBatching so does
// the OVS port add.
func (b *Bridge) CreateNetnsTap(ns *Netns, mac string, vlan, index, uid int) (string, int, error) {
	tap, mtu, err := b.CreateNetnsLinks(ns, mac, vlan, index, uid)
	if err != nil {
		return "", 0, err
	}

	if err := b.AddNetnsTap(tap, mac, vlan); err != nil {
		return "", 0, err
	}

	return tap, mtu, nil
}

// CreateNetnsLinks is the netlink half of CreateNetnsTap. It returns the name
// of the host end and its MTU, for AddNetnsTap to add to the bridge.
func (b *Bridge) CreateNetnsLinks(ns *Netns, mac string, vlan, index, uid int) (string, int, error) {
	tap := <-b.tapChan
	peer := fmt.Sprintf("vm%d", index)

	log.Info("creating netns tap on bridge %v: %v %v %v %v", b.Name, tap, mac, vlan, index)

	if err := netnsAddVeth(tap, peer, ns); err != nil {
		return "", 0, err
	}

	mtu, err := netnsSetupHost(tap)
	if err == nil {
		err = netnsSetupTap(ns, index, uid, mtu)
	}
	if err != nil {
		deleteNetnsLink(tap)
		return "", 0, err
	}

	return tap, mtu, nil
}

// AddNetnsTap adds tap, the host end from CreateNetnsLinks, to the bridge. The
// veth pair is deleted on failure.
func (b *Bridge) AddNetnsTap(tap, mac string, vlan int) error {
	var err error
	if OVSBatching {
		err = b.addNetnsTapBatched(tap, mac, vlan)
	} else {
		bridgeLock.Lock()
		err = netnsAddTap(b, tap, mac, vlan)
		bridgeLock.Unlock()
	}

	if err != nil {
		deleteNetnsLink(tap)
	}

	return err
}

func deleteNetnsLink(tap string) {
	if err := netnsDelLink(tap); err != nil {
		log.Error("zombie tap -- %v %v", tap, err)
	}
}

// DestroyNetnsTap marks a tap from CreateNetnsTap as defunct, like DestroyTap.
// ReapTaps then removes it from the bridge and deletes its veth pair.
func (b *Bridge) DestroyNetnsTap(tap string) error {
	return b.DestroyTap(tap)
}

func addNetnsVeth(tap, peer string, ns *Netns) error {
	c, err := nlDial()
	if err != nil {
		return err
	}
	defer c.Close()

	return c.linkAddVethPeerNetns(tap, peer, ns)
}

func setupNetnsHost(tap string) (int, error) {
	c, err := nlDial()
	if err != nil {
		return 0, err
	}
	defer c.Close()

	if err := c.linkSet(tap, 0, true); err != nil {
		return 0, err
	}

	l, err := c.linkGet(tap)
	if err != nil {
		return 0, err
	}

	return l.MTU, nil
}

func setupNetnsTap(ns *Netns, index, uid, mtu int) error {
	veth := fmt.Sprintf("vm%d", index)
	tap := fmt.Sprintf("fc%d", index)

	return ns.Do(func() error {
		c, err := nlDial()
		if err != nil {
			return err
		}
		defer c.Close()

		// a leftover tap still has its qdisc, which makes the qdisc add fail
		if err := c.linkDel(tap); err != nil && !errors.Is(err, unix.ENODEV) {
			return err
		}

		if err := createTunTap(tap, uid); err != nil {
			return err
		}

		var idx [2]int32
		for i, name := range []string{veth, tap} {
			if err := c.linkSet(name, mtu, true); err != nil {
				return err
			}
			l, err := c.linkGet(name)
			if err != nil {
				return err
			}
			idx[i] = l.Index
		}

		for _, p := range [][2]int32{{idx[0], idx[1]}, {idx[1], idx[0]}} {
			if err := c.qdiscAddIngress(p[0]); err != nil {
				return err
			}
			if err := c.filterAddRedirect(p[0], p[1]); err != nil {
				return err
			}
		}

		return nil
	})
}

// addNetnsTapBatched only holds bridgeLock to reap taps and to update the tap
// table. If the bridge is destroyed during the add, it removes the port again.
func (b *Bridge) addNetnsTapBatched(tap, mac string, vlan int) error {
	log.Info("adding tap on bridge: %v %v %v %v %v", b.Name, tap, mac, vlan, false)

	bridgeLock.Lock()
	b.reapTaps()
	_, exists := b.taps[tap]
	bridgeLock.Unlock()

	if exists {
		return fmt.Errorf("tap already on bridge")
	}

	err := ovsAddPortBatched(b.Name, tap, vlan, false)
	if err == errAlreadyExists {
		log.Info("tap %v is already on bridge, adding again", tap)
		if err = ovsDelPort(b.Name, tap); err == nil {
			err = ovsAddPortBatched(b.Name, tap, vlan, false)
		}
	}
	if err != nil {
		return err
	}

	bridgeLock.Lock()
	destroyed := b.destroyed()
	if !destroyed {
		b.taps[tap] = &Tap{
			Name:   tap,
			Bridge: b.Name,
			VLAN:   vlan,
			MAC:    mac,
		}
	}
	bridgeLock.Unlock()

	if destroyed {
		return errors.Join(fmt.Errorf("bridge %v was destroyed", b.Name), ovsDelPort(b.Name, tap))
	}

	return nil
}
