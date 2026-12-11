package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// fake dnsmasq: writes its pid to --pid-file and sleeps until SIGTERM.
const fakeDnsmasq = `#!/bin/sh
for a in "$@"; do case "$a" in --pid-file=*) echo $$ > "${a#--pid-file=}";; esac; done
exec sleep 60
`

// dnsmasqRows returns the rows of the "dnsmasq" command.
func dnsmasqRows(t *testing.T) [][]string {
	t.Helper()

	resps := runCmdOK(t, nil, "dnsmasq")
	if len(resps) != 1 {
		t.Fatalf("dnsmasq gave %d responses, want 1", len(resps))
	}

	return resps[0].Tabular
}

// "dnsmasq kill all" races with the waiter goroutines deleting from the map
// as the killed servers exit.
func TestDnsmasqKillAllRace(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "dnsmasq"), []byte(fakeDnsmasq), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))

	oldBase := *f_base
	*f_base = dir
	defer func() { *f_base = oldBase }()

	for i := 0; i < 5; i++ {
		runCmdOK(t, nil, fmt.Sprintf("dnsmasq start 10.0.0.%d 10.0.1.1 10.0.1.9", i+1))
	}

	// wait for the fake servers to write their pid files
	waitFor(t, "the fake servers to write their pid files", func() bool {
		for _, row := range dnsmasqRows(t) {
			if row[5] == "-1" {
				return false
			}
		}
		return true
	})

	runCmdOK(t, nil, "dnsmasq kill all")

	waitFor(t, "the servers to exit", func() bool { return len(dnsmasqRows(t)) == 0 })
}
