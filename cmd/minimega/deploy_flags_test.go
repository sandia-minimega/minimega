package main

import (
	"flag"
	"strings"
	"testing"
)

// The remote minimega must run as a node. A flag that makes minimega print
// and exit, or that makes it a client, must not reach it.
func TestDeployFlagArgsSkipsOneShotFlags(t *testing.T) {
	got := " " + strings.Join(deployFlagArgs(flag.CommandLine, "hn"), " ") + " "

	for _, n := range []string{"suggest", "completion", "pipe", "e", "version", "attach", "cli"} {
		if strings.Contains(got, " -"+n+"=") {
			t.Errorf("-%s copied: %q", n, got)
		}
	}
	for _, want := range []string{" -headnode=hn ", " -port=9000 ", " -nostdin=true ", " -namespace= "} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %q", want, got)
		}
	}
	if n := strings.Count(got, " -headnode="); n != 1 {
		t.Errorf("%d -headnode flags in %q", n, got)
	}
}
