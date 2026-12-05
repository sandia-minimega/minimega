package minilog

import (
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
)

// Per-component levels. A component is the package of the call site
// ("ron", "bridge") or, for package main, the file name ("kvm"). An
// explicit With("component", c) wins.

var (
	overrides  atomic.Pointer[map[string]Level] // nil when none
	overrideMu sync.Mutex
)

func loadOverrides() map[string]Level {
	if p := overrides.Load(); p != nil {
		return *p
	}
	return nil
}

// SetComponentLevel sets the level for one component, in every sink. The
// mesh sink keeps an INFO floor.
func SetComponentLevel(c string, l Level) {
	overrideMu.Lock()
	defer overrideMu.Unlock()

	next := map[string]Level{c: l}
	for k, v := range loadOverrides() {
		if k != c {
			next[k] = v
		}
	}
	overrides.Store(&next)
}

// ClearComponentLevel removes one override, or all of them when c is "".
func ClearComponentLevel(c string) {
	overrideMu.Lock()
	defer overrideMu.Unlock()

	next := map[string]Level{}
	for k, v := range loadOverrides() {
		if c != "" && k != c {
			next[k] = v
		}
	}
	if len(next) == 0 {
		overrides.Store(nil)
		return
	}
	overrides.Store(&next)
}

// ComponentLevels returns a copy of the overrides.
func ComponentLevels() map[string]Level {
	ret := map[string]Level{}
	for k, v := range loadOverrides() {
		ret[k] = v
	}
	return ret
}

// SeenComponents lists the components of the call sites that logged so far.
func SeenComponents() []string {
	set := map[string]struct{}{}
	pcCache.Range(func(_, v any) bool {
		if c := v.(*pcData).comp; c != "" {
			set[c] = struct{}{}
		}
		return true
	})
	var ret []string
	for c := range set {
		ret = append(ret, c)
	}
	sort.Strings(ret)
	return ret
}

// SetComponentLevels parses "ron=debug,bridge=warn" (the -logcomponent flag).
func SetComponentLevels(s string) error {
	for _, kv := range strings.Split(s, ",") {
		if kv = strings.TrimSpace(kv); kv == "" {
			continue
		}
		c, lvl, ok := strings.Cut(kv, "=")
		l, err := ParseLevel(lvl)
		if !ok || c == "" || err != nil {
			return fmt.Errorf("invalid component level %q, want name=level", kv)
		}
		SetComponentLevel(c, l)
	}
	return nil
}
