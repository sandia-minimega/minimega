// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package meshage

import (
	"strings"
	"testing"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
	"go.uber.org/goleak"
)

const pkgPath = "github.com/sandia-minimega/minimega/v2/internal/meshage"

// testRing gets all log output at debug level: the debug blocks of the
// package run, and the real-node test reads what the node logged.
var testRing = log.NewRing(4096)

func TestMain(m *testing.M) {
	log.AddLogRing("meshage-test", testRing, log.DEBUG)
	goleak.VerifyTestMain(m, leakOptions()...)
}

// leakOptions ignores the loops that NewNode starts. They run for the life
// of the process and have no stop; only the real-node test starts them.
func leakOptions() []goleak.Option {
	var opts []goleak.Option
	for _, name := range []string{
		"connectionListener",
		"broadcastListener",
		"messageHandler",
		"periodicMSA",
		"periodicEffectiveNetwork",
	} {
		opts = append(opts, goleak.IgnoreAnyFunction(pkgPath+".(*Node)."+name))
	}

	return opts
}

// logged reports whether a line that the test ring holds contains substr.
func logged(substr string) bool {
	for _, line := range testRing.Dump() {
		if strings.Contains(line, substr) {
			return true
		}
	}

	return false
}
