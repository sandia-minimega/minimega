package main

import (
	"io"
	"testing"

	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

func TestCLILogRingInvalidSize(t *testing.T) {
	for _, size := range []string{"0", "-1"} {
		oldRing := logRing
		t.Cleanup(func() {
			log.DelLogger("ring")
			logRing = oldRing
		})

		c := &minicli.Command{StringArgs: map[string]string{"size": size}}
		if err := cliLogRing(nil, c, &minicli.Response{}); err == nil {
			t.Errorf("log ring %s: expected error", size)
		}

		// later log calls must not panic
		log.Info("after log ring %s", size)
	}
}

func TestCLILogMeshSelfKeepsExisting(t *testing.T) {
	// a goroutine of an earlier capture test can still read hostname, so do
	// not change it here
	setTestHostname()

	oldMesh := logMeshNode
	t.Cleanup(func() {
		log.DelLogger("meshage")
		logMeshNode = oldMesh
	})

	// an existing mesh logger to the head node; a discard writer stands in for
	// meshageLogWriter so the test needs no meshage node
	log.AddLogger("meshage", io.Discard, log.INFO, false)
	logMeshNode = "head"

	c := &minicli.Command{StringArgs: map[string]string{"node": hostname}}
	if err := cliLogMesh(nil, c, &minicli.Response{}); err == nil {
		t.Fatal("expected error for self as destination")
	}

	if logMeshNode != "head" {
		t.Errorf("logMeshNode = %q, want head", logMeshNode)
	}
	if _, err := log.GetLevel("meshage"); err != nil {
		t.Errorf("existing meshage logger was removed: %v", err)
	}
}
