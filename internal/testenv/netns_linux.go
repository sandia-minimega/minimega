// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package testenv

import (
	"runtime"
	"testing"

	"github.com/vishvananda/netns"
)

// NetNS moves the calling goroutine into a new network namespace for the rest
// of the test, after the RequirePrivileged gate. Netlink calls, sockets, and
// commands that this goroutine starts see only the new namespace, which holds
// a loopback link that is down. Goroutines that the test starts, its subtests,
// and /sys/class/net still see the namespace of the process. NetNS locks the
// goroutine to its thread and never unlocks it, so the runtime ends the thread
// when the test ends.
func NetNS(tb testing.TB) {
	tb.Helper()

	RequirePrivileged(tb)

	runtime.LockOSThread()

	ns, err := netns.New()
	if err != nil {
		tb.Fatalf("create a network namespace: %v", err)

		return
	}

	tb.Cleanup(func() { ns.Close() })
}
