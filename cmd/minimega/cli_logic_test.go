// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/sandia-minimega/minimega/v2/internal/meshage"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
)

// cliTNamespace registers a new namespace that has only this host.
func cliTNamespace(t *testing.T, name string) *Namespace {
	t.Helper()

	setTestHostname()
	ns := &Namespace{Name: name, Hosts: map[string]bool{hostname: true}, Bridges: map[string]uint32{}}
	addTestNamespace(t, ns)

	return ns
}

// cliTMesh sets meshageNode to a node with no peers. The restore takes
// meshageCommandLock, because meshageSend reads meshageNode under it.
func cliTMesh(t *testing.T) {
	t.Helper()

	old := meshageNode
	meshageNode = &meshage.Node{}
	t.Cleanup(func() {
		meshageCommandLock.Lock()
		defer meshageCommandLock.Unlock()

		meshageNode = old
	})
}

// cliTFiles gives the test an empty files folder and an iom with no files. It
// returns the folder.
func cliTFiles(t *testing.T) string {
	t.Helper()

	useEmptyMesh(t)

	old := *f_iomBase
	*f_iomBase = t.TempDir()
	t.Cleanup(func() { *f_iomBase = old })

	return *f_iomBase
}

// cliTWrite writes a file and returns its path.
func cliTWrite(t *testing.T, dir, name, data string) string {
	t.Helper()

	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}

	return path
}

// cliTRead writes script to f.mm in a new folder and runs "read" on it.
func cliTRead(t *testing.T, ns *Namespace, script string) minicli.Responses {
	t.Helper()

	return runCmd(t, ns, "read "+cliTWrite(t, t.TempDir(), "f.mm", script))
}

// cliTFlat returns the response and the error of each response as "response|error".
func cliTFlat(resps minicli.Responses) []string {
	var res []string
	for _, r := range resps {
		res = append(res, r.Response+"|"+r.Error)
	}

	return res
}

// cliTFresh gives the test its own namespaces, VLANs, and base folder, a mesh
// with no peers, and an empty files folder. It destroys each namespace that a
// command makes. Handmade namespaces must be added after it.
func cliTFresh(t *testing.T) {
	t.Helper()

	cliTFiles(t)
	setupClearVLANsBlacklist(t)
	cliTMesh(t)
	t.Cleanup(func() {
		if err := DestroyNamespace(Wildcard); err != nil {
			t.Error(err)
		}
	})
}

// cliTParallel calls each of fns with 0 to n-1, each call in its own
// goroutine, and waits for all of them.
func cliTParallel(n int, fns ...func(i int)) {
	var wg sync.WaitGroup
	for i := range n {
		for _, fn := range fns {
			wg.Add(1)
			go func() {
				defer wg.Done()
				fn(i)
			}()
		}
	}
	wg.Wait()
}
