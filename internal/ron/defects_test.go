// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package ron

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"go.uber.org/goleak"
)

func TestFilesSendKeepsEveryArgument(t *testing.T) {
	base := t.TempDir()

	s := newTestServer(t, base, "ns")
	defer s.Destroy()

	for _, name := range []string{"a", "b", "c1", "c2"} {
		if err := os.WriteFile(filepath.Join(base, name), []byte(name), 0644); err != nil {
			t.Fatal(err)
		}
	}

	cmd, err := s.NewFilesSendCommand([]string{"b", "a", "c*"})
	if err != nil {
		t.Fatalf("NewFilesSendCommand: %v", err)
	}

	want := []string{"b", "a", "c1", "c2"}
	if !reflect.DeepEqual(cmd.FilesSend, want) {
		t.Fatalf("FilesSend = %q, want %q", cmd.FilesSend, want)
	}

	// an argument with no match gives no command, also after one that matched
	if cmd, err := s.NewFilesSendCommand([]string{"a", "nomatch"}); err == nil || cmd != nil {
		t.Fatalf("NewFilesSendCommand with a missing file = %v, %v, want nil and an error", cmd, err)
	}
}

func TestUnknownPrefixErrorNamesPrefix(t *testing.T) {
	s := newTestServer(t, t.TempDir(), "ns")
	defer s.Destroy()

	want := "no such prefix: `nomatch`"

	if err := s.DeleteCommands("nomatch"); err == nil || err.Error() != want {
		t.Errorf("DeleteCommands error = %v, want %v", err, want)
	}

	if err := s.DeleteResponses("nomatch"); err == nil || err.Error() != want {
		t.Errorf("DeleteResponses error = %v, want %v", err, want)
	}
}

// Run with -race: the error for an unknown prefix must not read the server
// while the goroutine that NewCommand starts uses it.
func TestUnknownPrefixAfterNewCommand(t *testing.T) {
	s := newTestServer(t, t.TempDir(), "ns")
	defer s.Destroy()

	s.NewCommand(&Command{Prefix: "known"})

	if err := s.DeleteCommands("nomatch"); err == nil {
		t.Fatal("DeleteCommands with an unknown prefix returned no error")
	}
}

// goroutinesIn returns the number of goroutines that run the ron function fn,
// for example "(*Server).serve".
func goroutinesIn(fn string) int {
	buf := make([]byte, 1<<20)
	buf = buf[:runtime.Stack(buf, true)]

	return strings.Count(string(buf), "ron."+fn+"(")
}

func waitServeGoroutines(t *testing.T, want int) {
	t.Helper()

	got := -1
	defer func() {
		if t.Failed() {
			t.Logf("serve goroutines = %d, want %d", got, want)
		}
	}()
	polltest.Until(t, fmt.Sprintf("%d serve goroutines", want), func() bool {
		got = goroutinesIn("(*Server).serve")
		return got == want
	})
}

func TestListenUnixAfterCloseUnixKeepsListener(t *testing.T) {
	ignore := goleak.IgnoreCurrent()

	dir, err := os.MkdirTemp("", "ron")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)

	path := filepath.Join(dir, "cc")

	s := newTestServer(t, dir, "ns")
	defer func() {
		s.Destroy()
		goleak.VerifyNone(t, ignore)
	}()

	// the order of the old serve goroutine and the new listener changes from
	// run to run, so repeat the sequence
	for i := 0; i < 10; i++ {
		if err := s.ListenUnix(path, ""); err != nil {
			t.Fatalf("first ListenUnix: %v", err)
		}
		if err := s.CloseUnix(path); err != nil {
			t.Fatalf("first CloseUnix: %v", err)
		}
		if err := s.ListenUnix(path, ""); err != nil {
			t.Fatalf("second ListenUnix: %v", err)
		}

		s.listenersLock.Lock()
		ln := s.listeners[path]
		s.listenersLock.Unlock()
		if ln != nil {
			defer ln.Close()
		}

		// the serve goroutine of the first listener ends, the second one remains
		waitServeGoroutines(t, 1)

		s.listenersLock.Lock()
		_, ok := s.listeners[path]
		s.listenersLock.Unlock()
		if !ok {
			t.Fatalf("iteration %d: listener for %v is not in the server list", i, path)
		}

		if err := s.CloseUnix(path); err != nil {
			t.Fatalf("second CloseUnix: %v", err)
		}

		waitServeGoroutines(t, 0)

		s.listenersLock.Lock()
		n := len(s.listeners)
		s.listenersLock.Unlock()
		if n != 0 {
			t.Fatalf("listeners = %d, want 0", n)
		}
	}
}
