// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

// rtrTServe is a dnsmasq that writes its arguments to $RTR_ARGS and its PID to
// the PID file, and then runs until a signal ends it.
const rtrTServe = `for a in "$@"; do
	echo "$a"
	case "$a" in --pid-file=*) p="${a#--pid-file=}";; esac
done > "${RTR_ARGS:-/dev/null}"
echo $$ > "$p.new"
mv "$p.new" "$p"
exec sleep 60`

// rtrTDnsmasq gives the test its own base folder and list of dnsmasq servers,
// and a dnsmasq that runs script. It returns the base folder. When the test
// ends, it kills the servers and waits for them.
func rtrTDnsmasq(t *testing.T, script string) string {
	t.Helper()

	setTestHostname()
	nsTTool(t, "dnsmasq", `[ "$1" = -v ] && echo "Dnsmasq version 2.90" && exit 0`+"\n"+script)

	base, oldBase := t.TempDir(), *f_base
	*f_base = base

	dnsmasqLock.Lock()
	oldServers := dnsmasqServers
	dnsmasqServers = map[int]*dnsmasqServer{}
	dnsmasqLock.Unlock()

	t.Cleanup(func() {
		dnsmasqLock.Lock()
		for _, d := range dnsmasqServers {
			if d.proc != nil {
				d.proc.Kill()
			}
		}
		dnsmasqLock.Unlock()
		waitFor(t, "the dnsmasq servers end", func() bool { return len(rtrTFolders(t, base)) == 0 })

		dnsmasqLock.Lock()
		dnsmasqServers = oldServers
		dnsmasqLock.Unlock()
		*f_base = oldBase
	})

	return base
}

// rtrTFolders returns the folders of the dnsmasq servers in base.
func rtrTFolders(t *testing.T, base string) []string {
	t.Helper()

	dirs, err := filepath.Glob(filepath.Join(base, "dnsmasq_*"))
	if err != nil {
		t.Fatal(err)
	}

	return dirs
}

// Bug: a newline in an argument added a line to a file of dnsmasq.
func TestDnsmasqConfigureNewline(t *testing.T) {
	base := rtrTDnsmasq(t, rtrTServe)
	runCmdOK(t, nil, "dnsmasq start 10.0.0.1 10.0.0.2 10.0.0.9")

	for _, id := range []string{dnsmasqRows(t)[0][0], Wildcard} {
		for _, tc := range []struct{ args, key string }{
			{`ip "x\ny" 10.0.0.5`, "mac"},
			{`ip 00:11:22:33:44:55 "x\ny"`, "ip"},
			{`dns "x\ny" h`, "ip"},
			{`dns 10.0.0.5 "x\ny"`, "hostname"},
			{`dns upstream server "x\ny"`, "ip"},
			{`options "x\ny"`, "optionstring"},
		} {
			cmd := fmt.Sprintf("dnsmasq configure %v %v", id, tc.args)
			want := tc.key + ` must be a single line: "x\ny"`
			if got := runCmd(t, nil, cmd)[0].Error; got != want {
				t.Errorf("%v: got %q, want %q", cmd, got, want)
			}
		}
	}

	var files []string
	err := filepath.WalkDir(base, func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && !strings.HasPrefix(d.Name(), "dnsmasq.pid") {
			files = append(files, d.Name())
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 0 {
		t.Errorf("the refused commands wrote %q", files)
	}
}
