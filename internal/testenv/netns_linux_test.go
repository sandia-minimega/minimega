// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package testenv

import (
	"net"
	"os"
	"runtime"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/vishvananda/netns"
)

// fallbackLinks names the links that the kernel tunnel modules, when loaded,
// add to each new network namespace.
var fallbackLinks = map[string]bool{
	"tunl0": true, "gre0": true, "gretap0": true, "erspan0": true, "ip_vti0": true,
	"ip6_vti0": true, "sit0": true, "ip6tnl0": true, "ip6gre0": true,
}

// NetNS moves the test goroutine into a new namespace that holds only a
// loopback link and the fallback links of the tunnel modules.
func TestNetNS(t *testing.T) {
	RequirePrivileged(t)

	host, err := netns.Get()
	if err != nil {
		t.Fatalf("get the namespace of the host: %v", err)
	}
	defer host.Close()

	NetNS(t)

	cur, err := netns.Get()
	if err != nil {
		t.Fatalf("get the namespace of the test: %v", err)
	}
	defer cur.Close()

	if cur.Equal(host) {
		t.Fatal("NetNS() left the test in the namespace of the host")
	}

	ifaces, err := net.Interfaces()
	if err != nil {
		t.Fatalf("list the interfaces: %v", err)
	}

	var names []string
	for _, iface := range ifaces {
		if !fallbackLinks[iface.Name] {
			names = append(names, iface.Name)
		}
	}

	if diff := cmp.Diff([]string{"lo"}, names); diff != "" {
		t.Errorf("interfaces in the new namespace mismatch (-want +got):\n%s", diff)
	}
}

// stopRecorder is a recorder that stops its goroutine at the first skip or
// failure, as a real test does.
type stopRecorder struct {
	recorder
}

func (r *stopRecorder) Skipf(format string, args ...any) {
	r.recorder.Skipf(format, args...)
	runtime.Goexit()
}

func (r *stopRecorder) Fatalf(format string, args ...any) {
	r.recorder.Fatalf(format, args...)
	runtime.Goexit()
}

// NetNS skips the test, before it changes the namespace, without
// MM_TEST_PRIVILEGED.
func TestNetNSUnprivileged(t *testing.T) {
	t.Setenv(PrivilegedEnv, "")

	r := &stopRecorder{recorder: recorder{TB: t, ended: ""}}
	done := make(chan struct{})

	go func() {
		defer close(done)

		NetNS(r)
	}()

	<-done

	if diff := cmp.Diff("skip: set MM_TEST_PRIVILEGED=1 to run tests that need root", r.ended); diff != "" {
		t.Errorf("NetNS() without %s mismatch (-want +got):\n%s", PrivilegedEnv, diff)
	}
}

// NetNS closes its handle of the namespace when the test ends.
func TestNetNSClosesHandle(t *testing.T) {
	RequirePrivileged(t)

	before := openFDs(t)

	t.Run("NetNS", func(t *testing.T) {
		NetNS(t)

		if got := openFDs(t); got <= before {
			t.Errorf("open descriptors in NetNS() = %d, want more than %d", got, before)
		}
	})

	if got := openFDs(t); got != before {
		t.Errorf("open descriptors after the cleanup of NetNS() = %d, want %d", got, before)
	}
}

func openFDs(tb testing.TB) int {
	tb.Helper()

	fds, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		tb.Fatalf("list the open descriptors: %v", err)
	}

	return len(fds)
}
