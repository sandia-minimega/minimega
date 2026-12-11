// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package testenv

import (
	"errors"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/vishvananda/netns"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
)

// The runtime parks the main thread and does not end it, so a test that calls
// NetNS on it would leave it in the new namespace. This lock keeps the main
// thread for TestMain.
func init() {
	runtime.LockOSThread()
}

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

// NetNS keeps its thread to itself: when the test ends, no thread that other
// goroutines can use is in the new namespace.
func TestNetNSEndsThread(t *testing.T) {
	RequirePrivileged(t)

	t.Run("NetNS", func(t *testing.T) {
		NetNS(t)

		if len(strayThreads(t)) == 0 {
			t.Fatal("no thread is in the new namespace")
		}
	})

	polltest.Until(t, "no thread is in a new namespace", func() bool {
		return len(strayThreads(t)) == 0
	})
}

// strayThreads lists the threads whose network namespace is not the one of the
// main thread.
func strayThreads(tb testing.TB) []string {
	tb.Helper()

	main, err := os.Readlink("/proc/self/ns/net")
	if err != nil {
		tb.Fatalf("read the namespace of the main thread: %v", err)
	}

	links, err := filepath.Glob("/proc/self/task/*/ns/net")
	if err != nil {
		tb.Fatalf("list the threads: %v", err)
	}

	var stray []string
	for _, link := range links {
		ns, err := os.Readlink(link)
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
			continue // the thread ended
		} else if err != nil {
			tb.Fatalf("read the namespace of a thread: %v", err)
		}

		if ns != main {
			stray = append(stray, link)
		}
	}

	return stray
}

func openFDs(tb testing.TB) int {
	tb.Helper()

	fds, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		tb.Fatalf("list the open descriptors: %v", err)
	}

	return len(fds)
}
