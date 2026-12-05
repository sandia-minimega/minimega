package miniplumber

import (
	"strings"
	"testing"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// An unknown mode must log an error and return "unknown", not exit.
func TestModeUnknown(t *testing.T) {
	ring := log.NewRing(8)
	log.AddLogRing(t.Name(), ring, log.ERROR)
	t.Cleanup(func() { log.DelLogger(t.Name()) })

	p := &Pipe{mode: 99}
	if got := p.Mode(); got != "unknown" {
		t.Errorf("Mode() = %q, want unknown", got)
	}
	if d := ring.Dump(); len(d) != 1 || !strings.Contains(d[0], "unknown mode") {
		t.Errorf("log = %q, want one unknown mode error", d)
	}
}
