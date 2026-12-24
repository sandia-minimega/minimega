// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"path/filepath"
	"sync"
	"testing"

	"github.com/sandia-minimega/minimega/v2/internal/ron"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
)

// newRond starts a ron server for the commands, as main does. It returns the
// socket for the clients.
func newRond(t testing.TB) string {
	t.Helper()

	oldPath, oldRond := *f_path, rond
	*f_path = t.TempDir()
	t.Cleanup(func() {
		*f_path, rond = oldPath, oldRond
		filter.Store(nil)
	})

	s, err := ron.NewServer(*f_path, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	s.UseVMs = false
	t.Cleanup(s.Destroy)

	socket := filepath.Join(t.TempDir(), "cc")
	if err := s.ListenUnix(socket, ""); err != nil {
		t.Fatal(err)
	}
	rond = s

	return socket
}

// runCLI runs a rond command and returns its only response.
func runCLI(t testing.TB, line string) *minicli.Response {
	t.Helper()

	resps, err := minicli.ProcessString(line, false)
	if err != nil {
		t.Fatalf("%v: %v", line, err)
	}
	var res *minicli.Response
	for resp := range resps {
		if res != nil || len(resp) != 1 {
			t.Fatalf("%v: more than one response", line)
		}
		res = resp[0]
	}
	if res == nil {
		t.Fatalf("%v: no response", line)
	}

	return res
}

// The filter had no lock for the clients of the command socket.
func TestFilterRace(t *testing.T) {
	newRond(t)

	var wg sync.WaitGroup
	for _, line := range []string{"filter os=linux", "clear filter", "exec true", "bg-once true", "recv a", "kill 1", "killall a", "filter"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 20 {
				if resp := runCLI(t, line); resp.Error != "" {
					t.Errorf("%v: %v", line, resp.Error)
				}
			}
		}()
	}
	wg.Wait()
}
