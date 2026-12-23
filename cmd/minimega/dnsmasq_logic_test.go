// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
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

// Bug: a DNS record or an upstream server that minimega could not write to its
// file gave no error, and stayed in the list of the server.
func TestDnsmasqConfigureWriteError(t *testing.T) {
	rtrTDnsmasq(t, rtrTServe)

	dir := t.TempDir()
	dnsmasqLock.Lock()
	for id, name := range map[int]string{7: "none1", 8: "none2", 9: ""} {
		path := filepath.Join(dir, name)
		dnsmasqServers[id] = &dnsmasqServer{Path: path, Hostdir: path, Hostnames: map[string]string{}}
	}
	dnsmasqServers[7].Hostnames["10.0.0.5"] = "old"
	dnsmasqServers[7].UpstreamServers = []string{"9.9.9.9"}
	dnsmasqLock.Unlock()

	for _, tc := range []struct {
		args, file, want string
		show             string
		rows             [][]string
	}{
		{"dns 10.0.0.5 h", "hosts", "10.0.0.5\th\n",
			"dns", [][]string{{"7", "10.0.0.5", "old"}, {"9", "10.0.0.5", "h"}}},
		{"dns upstream server 1.1.1.1", "resolv.conf", "nameserver 1.1.1.1\n",
			"dns upstream", [][]string{{"7", "9.9.9.9"}, {"9", "1.1.1.1"}}},
	} {
		failed := func(name string) string {
			return fmt.Sprintf("open %v: no such file or directory", filepath.Join(dir, name, tc.file))
		}

		if got, want := runCmd(t, nil, "dnsmasq configure 7 "+tc.args)[0].Error, failed("none1"); got != want {
			t.Errorf("7 %v: got %q, want %q", tc.args, got, want)
		}

		got := strings.Split(runCmd(t, nil, "dnsmasq configure all "+tc.args)[0].Error, "\n")
		slices.Sort(got)
		if d := cmp.Diff([]string{failed("none1"), failed("none2")}, got); d != "" {
			t.Errorf("all %v: errors (-want +got):\n%s", tc.args, d)
		}
		if got := readFile(t, filepath.Join(dir, tc.file)); got != tc.want {
			t.Errorf("all %v: the server with a folder got %q, want %q", tc.args, got, tc.want)
		}

		rows := runCmdOK(t, nil, "dnsmasq configure all "+tc.show)[0].Tabular
		slices.SortFunc(rows, slices.Compare)
		if d := cmp.Diff(tc.rows, rows); d != "" {
			t.Errorf("%v after the failed writes (-want +got):\n%s", tc.show, d)
		}
	}
}

// Bug: a dnsmasq that ended before it was ready was reported as started.
func TestDnsmasqStartExits(t *testing.T) {
	const msg = "dnsmasq: failed to create listening socket for 10.0.0.1: Cannot assign requested address"

	for name, delay := range map[string]string{"at once": "", "after a delay": "sleep 0.2; "} {
		t.Run(name, func(t *testing.T) {
			base := rtrTDnsmasq(t, delay+"echo '"+msg+"' >&2; exit 2")

			got := runCmdErr(t, nil, "dnsmasq start 10.0.0.1 10.0.0.2 10.0.0.9")
			if want := "dnsmasq: exit status 2: " + msg; got != want {
				t.Errorf("got %q, want %q", got, want)
			}
			if rows := dnsmasqRows(t); len(rows) != 0 {
				t.Errorf("servers after the failed start: %v", rows)
			}
			waitFor(t, "the folder of the failed start is gone", func() bool { return len(rtrTFolders(t, base)) == 0 })
		})
	}
}

// Bug: the kill of a server with no PID file gave "invalid id".
func TestDnsmasqKillNoPIDFile(t *testing.T) {
	rtrTDnsmasq(t, "exec sleep 60")
	logged := cliTLog(t)

	old := dnsmasqStartTimeout
	dnsmasqStartTimeout = 20 * time.Millisecond
	t.Cleanup(func() { dnsmasqStartTimeout = old })

	runCmdOK(t, nil, "dnsmasq start /c")
	if n := logged("has no PID file after 20ms"); n != 1 {
		t.Errorf("%d warnings about the PID file, want 1", n)
	}
	rows := dnsmasqRows(t)
	if len(rows) != 1 || rows[0][5] != "-1" {
		t.Fatalf("servers = %v, want one with the PID -1", rows)
	}

	runCmdOK(t, nil, "dnsmasq kill "+rows[0][0])
	waitFor(t, "the server is gone", func() bool { return len(dnsmasqRows(t)) == 0 })
}

// Bug: the kill of an ended server sent the signal to the process that has its
// PID now.
func TestDnsmasqKillReapedProcess(t *testing.T) {
	rtrTDnsmasq(t, rtrTServe)

	other := exec.Command("sleep", "60")
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	ended := exec.Command("true")
	if err := ended.Run(); err != nil {
		t.Error(err)
	}

	dir := t.TempDir()
	cliTWrite(t, dir, "dnsmasq.pid", fmt.Sprintln(other.Process.Pid))
	dnsmasqLock.Lock()
	dnsmasqServers[7] = &dnsmasqServer{Path: dir, proc: ended.Process}
	dnsmasqLock.Unlock()

	if got := runCmd(t, nil, "dnsmasq kill 7")[0].Error; got != "" {
		t.Errorf("kill of the ended server: %v", got)
	}

	// the first fatal signal sets the status of the process
	other.Process.Kill()
	if err := other.Wait(); err == nil || err.Error() != "signal: killed" {
		t.Errorf("the other process ended before the test killed it: %v", err)
	}
}

// Bug: a start that failed left its folder.
func TestDnsmasqStartErrorRemovesFolder(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, base string)
		want  string // BASE is the base folder
	}{
		{"no dnsmasq", func(t *testing.T, base string) { t.Setenv("PATH", t.TempDir()) }, "not found in $PATH"},
		{"dnsmasq is not a program", func(t *testing.T, base string) {
			dir := t.TempDir()
			if err := os.Chmod(cliTWrite(t, dir, "dnsmasq", "x"), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir)
		}, "exec format error"},
		{"no base folder", func(t *testing.T, base string) { *f_base = filepath.Join(base, "none") }, "BASE/none: no such file or directory"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := rtrTDnsmasq(t, rtrTServe)
			tc.setup(t, base)

			want := strings.Replace(tc.want, "BASE", base, 1)
			if got := runCmdErr(t, nil, "dnsmasq start /c"); !strings.Contains(got, want) {
				t.Errorf("got %q, want %q", got, want)
			}
			if dirs := rtrTFolders(t, base); len(dirs) != 0 {
				t.Errorf("the failed start left %v", dirs)
			}
		})
	}
}
