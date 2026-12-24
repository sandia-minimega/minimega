// Copyright 2016-2021 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package bridge

import (
	"errors"
	"fmt"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// tapMirror is the source and the owner of a tap mirror.
type tapMirror struct {
	src       string // empty for a mirror of the whole bridge
	namespace string
}

// CreateMirror mirrors traffic. src is the tap to mirror, an empty src implies
// mirroring the entire bridge. dst is the tap to mirror to, which must already
// exist. namespace owns the mirror.
func (b *Bridge) CreateMirror(src, dst, namespace string) error {
	bridgeLock.Lock()
	defer bridgeLock.Unlock()

	if err := b.createMirror(src, dst, MirrorTags{Namespace: namespace, Kind: MirrorKindTap}); err != nil {
		return err
	}

	b.setTapMirror(dst, tapMirror{src: src, namespace: namespace})

	return nil
}

// setTapMirror records the tap mirror to dst. Assumes bridgeLock is held.
func (b *Bridge) setTapMirror(dst string, m tapMirror) {
	if b.tapMirrors == nil {
		b.tapMirrors = map[string]tapMirror{}
	}
	b.tapMirrors[dst] = m
}

// dropTapMirrors removes the tap mirrors from and to tap, whose port left the
// bridge: they get no frames any more. reapTaps tries a mirror again that Open
// vSwitch does not remove. Assumes bridgeLock is held.
func (b *Bridge) dropTapMirrors(tap string) {
	for dst, m := range b.tapMirrors {
		if b.mirrors[dst] && (m.src == tap || dst == tap) {
			log.Warn("the port of tap %v on bridge %v is gone, removing its mirror to %v", tap, b.Name, dst)
			b.dropMirror(dst)
		}
	}
}

func (b *Bridge) createMirror(src, dst string, tags MirrorTags) error {
	return b.createMirrorVLANs(src, dst, nil, tags, nil)
}

// createMirrorVLANs is createMirror, limited to vlans when it is not empty.
// port is as for ovsAddMirror.
func (b *Bridge) createMirrorVLANs(src, dst string, vlans []int, tags MirrorTags, port []string) error {
	log.Info("adding mirror on bridge: %v:%v to %v", b.Name, src, dst)
	if src == dst {
		return errors.New("cannot mirror tap to itself")
	}

	// check source tap exists, if it is set
	if _, ok := b.taps[src]; src != "" && !ok {
		return errors.New("source tap is not on bridge")
	}

	// check destination tap exists, unless port creates it
	if _, ok := b.taps[dst]; !ok && port == nil {
		return errors.New("destination tap is not on bridge")
	}

	// make sure we aren't mirroring to the same tap twice
	if b.mirrors[dst] {
		return errors.New("destination tap is already a mirror")
	}

	if err := checkMirrorBudget(b.Name); err != nil {
		return err
	}

	if err := ovsAddMirror(b.Name, src, dst, vlans, tags, port); err != nil {
		return err
	}

	b.mirrors[dst] = true

	return nil
}

// MirrorOwner returns the namespace that owns the mirror to tap, which is empty
// for the mirror of a capture. ok is false if no bridge has a mirror to tap. A
// mirror that reapTaps still has to remove does not count.
func (b Bridges) MirrorOwner(tap string) (namespace string, ok bool) {
	bridgeLock.Lock()
	defer bridgeLock.Unlock()

	for _, br := range b.bridges {
		if !br.destroyed() && br.mirrors[tap] && !br.leftMirrors[tap] {
			return br.tapMirrors[tap].namespace, true
		}
	}

	return "", false
}

func (b *Bridge) DestroyMirror(tap string) error {
	bridgeLock.Lock()
	defer bridgeLock.Unlock()

	return b.destroyMirror(tap)
}

func (b *Bridge) destroyMirror(tap string) error {
	log.Info("removing mirror on bridge %v: %v", b.Name, tap)

	if !b.mirrors[tap] {
		return fmt.Errorf("tap is not a mirror on bridge %v: %v", b.Name, tap)
	}

	if err := ovsDelMirror(b.Name, tap); err != nil {
		return err
	}

	b.forgetEdgeMirror(tap)
	delete(b.mirrors, tap)
	delete(b.tapMirrors, tap)
	delete(b.leftMirrors, tap)
	return nil
}
