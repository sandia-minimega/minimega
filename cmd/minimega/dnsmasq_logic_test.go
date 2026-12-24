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
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/sandia-minimega/minimega/v2/internal/testenv"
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

// dnsmasq accepts the arguments of each form of the start command.
func TestDnsmasqStartArgs(t *testing.T) {
	testenv.RequireCommands(t, "dnsmasq")

	dnsmasq, err := exec.LookPath("dnsmasq")
	if err != nil {
		t.Fatal(err)
	}
	conf := cliTWrite(t, t.TempDir(), "extra.conf", "log-dhcp\n")

	for _, tc := range []struct {
		name, args string
		want       []string
	}{
		{"range", "10.0.0.1 10.0.0.2 10.0.0.9", []string{"10.0.0.1", "10.0.0.2,10.0.0.9"}},
		{"range and config", "10.0.0.1 10.0.0.2 10.0.0.9 " + conf, []string{"10.0.0.1", "10.0.0.2,10.0.0.9", "--conf-file=" + conf}},
		{"config", conf, []string{"--conf-file=" + conf}},
		{"IPv6 range", "2001:db8::1 2001:db8::2 2001:db8::9", []string{"2001:db8::1", "2001:db8::2,2001:db8::9"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rtrTDnsmasq(t, rtrTServe)
			file := filepath.Join(t.TempDir(), "args")
			t.Setenv("RTR_ARGS", file)
			runCmdOK(t, nil, "dnsmasq start "+tc.args)

			args := strings.Split(strings.TrimSpace(readFile(t, file)), "\n")
			for _, a := range tc.want {
				if !slices.Contains(args, a) {
					t.Errorf("no argument %q in %q", a, args)
				}
			}
			if out, err := exec.Command(dnsmasq, append([]string{"--test"}, args...)...).CombinedOutput(); err != nil {
				t.Errorf("dnsmasq --test %q: %v: %s", args, err, out)
			}
		})
	}
}

// Each configure command changes the file and the list of its servers only.
func TestDnsmasqConfigureFiles(t *testing.T) {
	rtrTDnsmasq(t, rtrTServe)
	runCmdOK(t, nil, "dnsmasq start 10.0.0.1 10.0.0.2 10.0.0.9")
	runCmdOK(t, nil, "dnsmasq start 10.0.1.1 10.0.1.2 10.0.1.9")

	servers := dnsmasqRows(t)
	slices.SortFunc(servers, func(a, b []string) int { return strings.Compare(a[1], b[1]) })
	one, other := servers[0][0], servers[1][0]

	// one gets the lines 1 and 2, and the other server gets only the line 2
	for _, tc := range []struct {
		args, file, line, show string // # is the number of the line
		header, row            []string
	}{
		{"ip 00:11:22:33:44:5# 10.0.0.5#", "dhcpdir/dhcp", "00:11:22:33:44:5#,10.0.0.5#",
			"ip", []string{"id", "mac", "ip"}, []string{"00:11:22:33:44:5#", "10.0.0.5#"}},
		{"dns 10.0.0.5# h#.example", "hostdir/hosts", "10.0.0.5#\th#.example",
			"dns", []string{"id", "ip", "hostname"}, []string{"10.0.0.5#", "h#.example"}},
		{"dns upstream server 1.1.1.#", "resolv.conf", "nameserver 1.1.1.#",
			"dns upstream", []string{"id", "upstream server"}, []string{"1.1.1.#"}},
		{"options option:dns-server,10.0.0.#", "dhcpoptsdir/dhcp-options", "option:dns-server,10.0.0.#",
			"options", []string{"id", "option"}, []string{"option:dns-server,10.0.0.#"}},
	} {
		num := func(s, n string) string { return strings.ReplaceAll(s, "#", n) }
		runCmdOK(t, nil, "dnsmasq configure "+one+" "+num(tc.args, "1"))
		runCmdOK(t, nil, "dnsmasq configure all "+num(tc.args, "2"))

		for i, want := range [][]string{{num(tc.line, "1"), num(tc.line, "2")}, {num(tc.line, "2")}} {
			got := strings.Split(strings.TrimSpace(readFile(t, filepath.Join(servers[i][4], tc.file))), "\n")
			slices.Sort(got)
			if d := cmp.Diff(want, got); d != "" {
				t.Errorf("%v of server %d (-want +got):\n%s", tc.file, i, d)
			}
		}

		row := func(id, n string) []string {
			res := []string{id}
			for _, v := range tc.row {
				res = append(res, num(v, n))
			}
			return res
		}
		for id, want := range map[string][][]string{
			one:      {row(one, "1"), row(one, "2")},
			Wildcard: {row(one, "1"), row(one, "2"), row(other, "2")},
		} {
			resp := runCmdOK(t, nil, "dnsmasq configure "+id+" "+tc.show)[0]
			if d := cmp.Diff(tc.header, resp.Header); d != "" {
				t.Errorf("%v %v: header (-want +got):\n%s", id, tc.show, d)
			}
			if d := cmp.Diff(want, resp.Tabular); d != "" {
				t.Errorf("%v %v: rows (-want +got):\n%s", id, tc.show, d)
			}
		}
	}
}

// Bug: the rows of the dnsmasq commands had a random order. The upstream servers
// and the options keep the order of the commands that added them.
func TestDnsmasqRowsSorted(t *testing.T) {
	rtrTDnsmasq(t, rtrTServe)

	servers := map[int]*dnsmasqServer{}
	want := map[string][][]string{}
	for id := 5; id < 15; id++ {
		n := strconv.Itoa(id)
		d := &dnsmasqServer{Addr: n, Path: "/none", DHCPhosts: map[string]string{}, Hostnames: map[string]string{},
			UpstreamServers: []string{"9.9.9.9", "1.1.1.1"}, DHCPopts: []string{"6,10.0.0.1", "3,10.0.0.1"}}
		servers[id] = d

		want[""] = append(want[""], []string{n, n, "", "", "/none", "-1"})
		for _, v := range []string{"a", "b", "c", "d", "e"} {
			d.DHCPhosts[v], d.Hostnames[v] = "ip"+v, "host"+v
			want["ip"] = append(want["ip"], []string{n, v, "ip" + v})
			want["dns"] = append(want["dns"], []string{n, v, "host" + v})
		}
		want["dns upstream"] = append(want["dns upstream"], []string{n, "9.9.9.9"}, []string{n, "1.1.1.1"})
		want["options"] = append(want["options"], []string{n, "6,10.0.0.1"}, []string{n, "3,10.0.0.1"})
	}
	dnsmasqLock.Lock()
	dnsmasqServers = servers
	dnsmasqLock.Unlock()

	for show, rows := range want {
		cmd := "dnsmasq"
		if show != "" {
			cmd += " configure all " + show
		}
		if d := cmp.Diff(rows, runCmdOK(t, nil, cmd)[0].Tabular); d != "" {
			t.Errorf("%v (-want +got):\n%s", cmd, d)
		}
	}
}

// dnsmasq accepts the lines of the DHCP files.
func TestDnsmasqFilesParse(t *testing.T) {
	testenv.RequireCommands(t, "dnsmasq")

	dnsmasq, err := exec.LookPath("dnsmasq")
	if err != nil {
		t.Fatal(err)
	}
	rtrTDnsmasq(t, rtrTServe)
	runCmdOK(t, nil, "dnsmasq start 10.0.0.1 10.0.0.2 10.0.0.9")
	path := dnsmasqRows(t)[0][4]

	for _, args := range []string{
		"ip 00:11:22:33:44:55 10.0.0.5",
		"ip 00:11:22:33:44:56 10.0.0.6",
		"options option:dns-server,10.0.0.1",
		"options 3,10.0.0.1",
	} {
		runCmdOK(t, nil, "dnsmasq configure all "+args)
	}

	// "dnsmasq --test" does not read the files, so give it their lines as options
	var conf strings.Builder
	for file, option := range map[string]string{"dhcpdir/dhcp": "dhcp-host", "dhcpoptsdir/dhcp-options": "dhcp-option"} {
		for _, l := range strings.Split(strings.TrimSpace(readFile(t, filepath.Join(path, file))), "\n") {
			fmt.Fprintf(&conf, "%v=%v\n", option, l)
		}
	}
	file := cliTWrite(t, t.TempDir(), "test.conf", conf.String())
	if out, err := exec.Command(dnsmasq, "--test", "-C", file).CombinedOutput(); err != nil {
		t.Errorf("dnsmasq --test: %v: %s\n%s", err, out, conf.String())
	}
}

func TestDnsmasqErrors(t *testing.T) {
	rtrTDnsmasq(t, rtrTServe)
	logged := cliTLog(t)
	runCmdOK(t, nil, "dnsmasq start 10.0.0.1 10.0.0.2 10.0.0.9")
	if n := logged("has no PID file"); n != 0 {
		t.Errorf("%d warnings that the start did not see the PID file, want 0", n)
	}

	for _, tc := range []struct{ cmd, want string }{
		{"dnsmasq kill x", `strconv.Atoi: parsing "x": invalid syntax`},
		{"dnsmasq kill 99999", "invalid id"},
		{"dnsmasq configure x ip", "invalid dnsmasq ID"},
		{"dnsmasq configure 99999 ip", "invalid dnsmasq ID"},
	} {
		if got := runCmdErr(t, nil, tc.cmd); got != tc.want {
			t.Errorf("%v: got %q, want %q", tc.cmd, got, tc.want)
		}
	}

	var want [][]string
	var path string
	dnsmasqLock.Lock()
	for id, d := range dnsmasqServers {
		path = d.Path
		want = append(want, []string{strconv.Itoa(id), "10.0.0.1", "10.0.0.2", "10.0.0.9", path, strconv.Itoa(d.proc.Pid)})
	}
	dnsmasqLock.Unlock()

	resp := runCmdOK(t, nil, "dnsmasq")[0]
	if d := cmp.Diff([]string{"id", "address", "min", "max", "path", "pid"}, resp.Header); d != "" {
		t.Errorf("header (-want +got):\n%s", d)
	}
	if d := cmp.Diff(want, resp.Tabular); d != "" {
		t.Errorf("servers (-want +got):\n%s", d)
	}

	cliTWrite(t, path, "dnsmasq.pid", "x")
	want[0][5] = "-1"
	if d := cmp.Diff(want, dnsmasqRows(t)); d != "" {
		t.Errorf("servers with a wrong PID file (-want +got):\n%s", d)
	}
}
