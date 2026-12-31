package main

import (
	"net"
	"testing"
	"time"

	"github.com/stargrave/goircd"
	"go.uber.org/goleak"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

func TestMain(m *testing.M) {
	*f_mean, *f_max = 2*time.Millisecond, 2*time.Millisecond
	*f_channels = "#a"
	f_httpImageSize, f_ftpFileSize = 1000, 1000

	// the services log each error of a connection that a test ends
	log.DelLogger("stderr")

	// The goircd daemon cannot be stopped: one client starts its goroutines,
	// which goleak then ignores. A room ends up to 10 s after its last user left.
	conn, peer := net.Pipe()
	peer.Close()
	goircd.NewClient(conn).Processor(ircDaemon())

	goleak.VerifyTestMain(m, goleak.IgnoreCurrent(),
		goleak.IgnoreTopFunction("github.com/stargrave/goircd.(*Room).Processor"))
}
