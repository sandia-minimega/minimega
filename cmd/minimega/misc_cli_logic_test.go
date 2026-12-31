// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/pprof"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/internal/miniplumber"
	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/internal/version"
	"github.com/sandia-minimega/minimega/v2/internal/vlans"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
)

// A script with a namespace name that is not valid ended the daemon, or left a
// namespace with that name.
func TestReadInvalidNamespace(t *testing.T) {
	cliTFresh(t)
	ns := cliTNamespace(t, "read-invalid-ns")
	nameErr := "|" + validNameErr.Error()

	for _, tc := range []struct {
		name string
		want []string
	}{
		{"a b", []string{nameErr, nameErr}},
		{"a/b", []string{nameErr, nameErr}},
		{"a\u00a0b", []string{nameErr, "|f.mm:2 unexpected escaped character: u"}},
	} {
		got := cliTFlat(cliTRead(t, ns, "namespace \""+tc.name+"\"\necho one\n"))
		if diff := cmp.Diff(tc.want, got); diff != "" {
			t.Errorf("name %q: responses (-want +got):\n%s", tc.name, diff)
		}

		for _, n := range allNamespaces() {
			if n.Name == tc.name {
				t.Errorf("read created the namespace %q", tc.name)
			}
		}
	}
}

// Parallel starts and stops of the CPU profile were a data race, which could
// end the daemon.
func TestDebugCPUParallel(t *testing.T) {
	cliTFiles(t)
	ns := cliTNamespace(t, "debug-cpu-parallel")

	cliTParallel(5, func(i int) {
		runCmd(t, ns, fmt.Sprintf("debug cpu start c%d", i))
	}, func(int) {
		runCmd(t, ns, "debug cpu stop")
	})

	// fails when the last of the parallel commands was a stop
	runCmd(t, ns, "debug cpu stop")

	cpuProfileLock.Lock()
	defer cpuProfileLock.Unlock()

	if cpuProfileOut != nil {
		t.Error("the CPU profile is still open after the last stop")
	}
}

// "debug" reported success for a profile that it did not write, and an empty
// file name left a CPU profile that no stop could end.
func TestDebugReportsWriteErrors(t *testing.T) {
	cliTFiles(t)
	ns := cliTNamespace(t, "debug-write-errors")

	const (
		invalid = "|invalid argument"
		full    = "|write /dev/full: no space left on device"
	)

	for _, tc := range []struct {
		cmds []string
		want []string
	}{
		{[]string{"debug memory /dev/full"}, []string{full}},
		{[]string{"debug goroutine /dev/full"}, []string{full}},
		{[]string{"debug cpu start /dev/full", "debug cpu stop"}, []string{"|", full}},
		{[]string{`debug memory ""`}, []string{invalid}},
		{[]string{`debug goroutine ""`}, []string{invalid}},
		{[]string{`debug cpu start ""`, "debug cpu stop"}, []string{invalid, "|CPU profile not running"}},
	} {
		t.Run(tc.cmds[0], func(t *testing.T) {
			var got []string
			for _, cmd := range tc.cmds {
				got = append(got, cliTFlat(runCmd(t, ns, cmd))...)
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("responses (-want +got):\n%s", diff)
			}

			runCmdOK(t, ns, "debug cpu start next")
			runCmdOK(t, ns, "debug cpu stop")
		})
	}
}

// cliTProfileOpen reports whether a CPU profile runs.
func cliTProfileOpen() bool {
	cpuProfileLock.Lock()
	defer cpuProfileLock.Unlock()

	return cpuProfileOut != nil
}

func TestStopCPUProfileAtExit(t *testing.T) {
	base := cliTFiles(t)
	ns := cliTNamespace(t, "debug-cpu-exit")

	// with no profile, and then with one
	stopCPUProfileAtExit()
	runCmdOK(t, ns, "debug cpu start c")
	stopCPUProfileAtExit()

	if cliTProfileOpen() {
		t.Error("the CPU profile is still open")
	}
	if b, err := os.ReadFile(filepath.Join(base, "c")); err != nil || !strings.HasPrefix(string(b), "\x1f\x8b") {
		t.Errorf("profile starts with %q, %v; want a gzip header", b[:min(len(b), 10)], err)
	}
}

// TestStopCPUProfileAtExitBlocked checks that a debug command that keeps the
// lock does not stop the teardown.
func TestStopCPUProfileAtExitBlocked(t *testing.T) {
	cliTFiles(t)
	ns := cliTNamespace(t, "debug-cpu-exit-blocked")

	old := cpuProfileExitWait
	cpuProfileExitWait = 20 * time.Millisecond
	t.Cleanup(func() { cpuProfileExitWait = old })

	runCmdOK(t, ns, "debug cpu start c")

	func() {
		cpuProfileLock.Lock()
		defer cpuProfileLock.Unlock()

		polltest.Within(t, "the stop at exit", stopCPUProfileAtExit)
		if cpuProfileOut == nil {
			t.Error("the stop at exit changed the profile without the lock")
		}
	}()

	runCmdOK(t, ns, "debug cpu stop")
}

// The teardown did not wait for a "debug cpu stop" in progress, so the exit
// left an empty profile.
func TestStopCPUProfileAtExitWaits(t *testing.T) {
	cliTFiles(t)
	ns := cliTNamespace(t, "debug-cpu-exit-waits")

	old := cpuProfileExitWait
	cpuProfileExitWait = time.Minute
	t.Cleanup(func() { cpuProfileExitWait = old })

	runCmdOK(t, ns, "debug cpu start c")

	done := make(chan struct{})
	func() {
		cpuProfileLock.Lock()
		defer cpuProfileLock.Unlock()

		go func() {
			defer close(done)
			stopCPUProfileAtExit()
		}()

		select {
		case <-done:
			t.Error("the stop at exit did not wait for the lock")
		case <-time.After(100 * time.Millisecond):
		}
	}()

	polltest.Within(t, "the stop at exit", func() { <-done })
	if cliTProfileOpen() {
		t.Error("the CPU profile is still open")
		runCmdOK(t, ns, "debug cpu stop")
	}
}

// "status updates" read the period without its lock, which was a data race.
func TestStatusUpdatesParallel(t *testing.T) {
	ns := cliTNamespace(t, "status-updates-parallel")
	cliTStatusPeriod(t)

	cliTParallel(20, func(int) {
		runCmdOK(t, ns, "status updates 5s")
	}, func(int) {
		got := runCmdOK(t, ns, "status updates")[0].Response
		if got != "status update frequency: 3s" && got != "status update frequency: 5s" {
			t.Errorf("status updates = %q", got)
		}
	})
}

// cliTStatusPeriod sets the status period to its default and restores it when
// the test ends.
func cliTStatusPeriod(t *testing.T) {
	t.Helper()

	set := func(d time.Duration) time.Duration {
		meshageStatusLock.Lock()
		defer meshageStatusLock.Unlock()

		old := meshageStatusPeriod
		meshageStatusPeriod = d

		return old
	}

	old := set(3 * time.Second)
	t.Cleanup(func() { set(old) })
}

// TestNestedCommandLimits checks the commands that a mesh message and "ns run"
// must not run.
func TestNestedCommandLimits(t *testing.T) {
	cliTFresh(t)
	ns := cliTNamespace(t, "nested-limits")

	// the second host is not this node
	for _, host := range []string{hostname, "kn1"} {
		ns.setHosts(map[string]bool{host: true})

		for _, line := range []string{"read f", "mesh send x version", "ns run version"} {
			resp := meshageExec(meshageCommand{Command: minicli.Command{Original: line, Source: SourceMeshage, Namespace: ns.Name}, TID: 7})
			if want := "cannot run `" + line + "` via meshage"; resp.Error != want || resp.TID != 7 {
				t.Errorf("host %v: mesh %q: error %q, TID %d; want %q, 7", host, line, resp.Error, resp.TID, want)
			}
		}

		for _, line := range []string{
			"read f", "mesh send x version", "ns run version", "vm launch",
			"rea f", "mesh sen x version", "ns ru version", "vm laun",
		} {
			want := "|cannot run `" + line + "` using `ns run`"
			if diff := cmp.Diff([]string{want}, cliTFlat(runCmd(t, ns, "ns run "+line))); diff != "" {
				t.Errorf("host %v: ns run %q: responses (-want +got):\n%s", host, line, diff)
			}
		}
	}
}

// TestMeshageExecManyResponses checks that a command with more than one
// response sends the first with an error, and logs the others.
func TestMeshageExecManyResponses(t *testing.T) {
	ns := cliTNamespace(t, "mesh-many-responses")
	logged := cliTLog(t)

	for i, tc := range []struct{ script, want, wantErr string }{
		{"echo one\necho two\n", "one", "the mesh sent only the first of 2 responses"},
		// an error of the first response stays
		{"mesh timeout x\necho two\n", "", `strconv.Atoi: parsing "x": invalid syntax`},
	} {
		file := cliTWrite(t, t.TempDir(), "f.mm", tc.script)

		resp := meshageExec(meshageCommand{Command: minicli.Command{Original: "read " + file, Namespace: ns.Name}, TID: 7})
		if resp.Response.Response != tc.want || resp.Error != tc.wantErr || resp.TID != 7 {
			t.Errorf("response = %q, error %q, TID %d; want %q, %q, 7", resp.Response.Response, resp.Error, resp.TID, tc.want, tc.wantErr)
		}
		if n := logged("unsure how to process multiple responses"); n != i+1 {
			t.Errorf("the error was logged %d times, want %d", n, i+1)
		}
	}
}

func TestReadScript(t *testing.T) {
	cliTFresh(t)
	first, second := cliTNamespace(t, "read-first"), cliTNamespace(t, "read-second")
	cliTActive(t, first)
	minicli.ClearHistory()

	resps := cliTRead(t, first, "\n# note\nnamespace read-second\nvlans add foo 105\nnosuch\necho last\n")

	want := []string{"|", "|", "|f.mm:5 invalid command: `nosuch`"}
	if diff := cmp.Diff(want, cliTFlat(resps)); diff != "" {
		t.Errorf("responses (-want +got):\n%s", diff)
	}
	if vlan, err := vlans.GetVLAN(second.Name, "foo"); err != nil || vlan != 105 {
		t.Errorf("VLAN in the new namespace = %v, %v; want 105", vlan, err)
	}
	if ns := GetNamespace(); ns != second {
		t.Errorf("active namespace = %v, want %v", ns, second)
	}

	want = []string{"# note", "namespace read-second", `namespace "read-second" vlans add foo 105`}
	if diff := cmp.Diff(want, strings.Split(minicli.History(), "\n")); diff != "" {
		t.Errorf("history (-want +got):\n%s", diff)
	}
}

// TestReadNewNamespace checks that read makes a namespace that a script changes to.
func TestReadNewNamespace(t *testing.T) {
	cliTFresh(t)
	ns := cliTNamespace(t, "read-old")
	cliTActive(t, ns)

	resps := cliTRead(t, ns, "namespace read-new\nvlans add foo 105\n")
	if diff := cmp.Diff([]string{"|", "|"}, cliTFlat(resps)); diff != "" {
		t.Errorf("responses (-want +got):\n%s", diff)
	}
	if vlan, err := vlans.GetVLAN("read-new", "foo"); err != nil || vlan != 105 {
		t.Errorf("VLAN = %v, %v; want 105", vlan, err)
	}
}

// TestReadNamespacePrefix checks that a namespace before a command is only
// for that command.
func TestReadNamespacePrefix(t *testing.T) {
	cliTFresh(t)
	first, second := cliTNamespace(t, "read-prefix"), cliTNamespace(t, "read-prefix-other")
	cliTActive(t, first)

	resps := cliTRead(t, first, "namespace read-prefix-other vlans add foo 105\nvlans add bar 106\n")
	if diff := cmp.Diff([]string{"|", "|"}, cliTFlat(resps)); diff != "" {
		t.Errorf("responses (-want +got):\n%s", diff)
	}
	for _, tc := range []struct {
		ns    *Namespace
		alias string
		want  int
	}{
		{second, "foo", 105},
		{first, "bar", 106},
	} {
		if vlan, err := vlans.GetVLAN(tc.ns.Name, tc.alias); err != nil || vlan != tc.want {
			t.Errorf("VLAN %v in %v = %v, %v; want %v", tc.alias, tc.ns, vlan, err, tc.want)
		}
	}
	if ns := GetNamespace(); ns != first {
		t.Errorf("active namespace = %v, want %v", ns, first)
	}
}

// A script stayed in its namespace after a short or quoted form of "namespace"
// and after "clear namespace".
func TestReadFollowsNamespace(t *testing.T) {
	names := []string{"read-ns-a", "read-ns-b", "read-ns-c", DefaultNamespace}

	for _, tc := range []struct{ line, want string }{
		{"namespace read-ns-b", "read-ns-b"},
		{"namesp read-ns-b", "read-ns-b"},
		{`"namespace" read-ns-b`, "read-ns-b"},
		{".record false namesp read-ns-b", "read-ns-b"},
		{"clear namespace", DefaultNamespace},
		{"clear namesp", DefaultNamespace},
		{".record false clear namespace", DefaultNamespace},
		{"mesh send all clear namespace", "read-ns-a"},
		{"ns run clear namespace", "read-ns-a"},
		{"clear namespace read-ns-c", "read-ns-a"},
		{"namespace", "read-ns-a"},
		{"namespace read-ns-b echo x", "read-ns-a"},
	} {
		t.Run(tc.line, func(t *testing.T) {
			cliTFresh(t)
			ns := cliTNamespace(t, "read-ns-a")
			cliTActive(t, ns)
			GetOrCreateNamespace("read-ns-c")

			for _, resp := range cliTRead(t, ns, tc.line+"\nvlans add foo 105\n") {
				if resp.Error != "" {
					t.Errorf("error = %q, want none", resp.Error)
				}
			}

			var got []string
			for _, name := range names {
				if _, err := vlans.GetVLAN(name, "foo"); err == nil {
					got = append(got, name)
				}
			}
			if diff := cmp.Diff([]string{tc.want}, got); diff != "" {
				t.Errorf("namespaces with the alias (-want +got):\n%s", diff)
			}
		})
	}
}

// Bug: a script went on during the teardown, and nothing ended the VMs that it launched.
func TestReadTeardown(t *testing.T) {
	cliTFresh(t)
	ns := cliTNamespace(t, "read-teardown")
	t.Cleanup(func() { commandSocketClosed.Store(false) })

	fifo := filepath.Join(t.TempDir(), "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)

		// this waits until the first line of the script runs
		f, err := os.OpenFile(fifo, os.O_WRONLY, 0)
		if err != nil {
			t.Error(err)
			return
		}
		defer f.Close()
		commandSocketClose()
		if _, err := f.WriteString("one"); err != nil {
			t.Error(err)
		}
	}()

	got := cliTFlat(cliTRead(t, ns, "shell cat "+fifo+"\necho two\necho three\n"))
	if diff := cmp.Diff([]string{"one|", "|f.mm:2 minimega is shutting down"}, got); diff != "" {
		t.Errorf("responses (-want +got):\n%s", diff)
	}
	polltest.Within(t, "the writer", func() { <-done })
}

func TestReadErrors(t *testing.T) {
	cliTFresh(t)
	ns := cliTNamespace(t, "read-errors")
	dir := t.TempDir()

	const addVLAN = "vlans add foo 105\n"

	for _, tc := range []struct {
		name   string
		script string
		args   string
		want   []string
	}{
		{"nested read", "echo one\nread g\necho two\n", "", []string{"one|", "|f.mm:2 cannot run nested `read` commands"}},
		{"nested read in a namespace", "namespace foo read g\n", "", []string{"|f.mm:1 cannot run nested `read` commands"}},
		{"short nested read", "rea g\n", "", []string{"|f.mm:1 cannot run nested `read` commands"}},
		{"quoted nested read", "\"read\" g\n", "", []string{"|f.mm:1 cannot run nested `read` commands"}},
		{"short nested read in a namespace", "namespace foo rea g\n", "", []string{"|f.mm:1 cannot run nested `read` commands"}},
		{"long line", strings.Repeat("x", 70000) + "\n", "", []string{"|bufio.Scanner: token too long"}},
		{"check", "# note\n\n" + addVLAN, " check", nil},
		{"check a bad line", addVLAN + "nosuch\n", " check", []string{"|f.mm:2 invalid command: `nosuch`"}},
		{"check a nested read", addVLAN + "read g\n", " check", []string{"|f.mm:2 cannot run nested `read` commands"}},
		{"check a short nested read", addVLAN + "rea g\n", " check", []string{"|f.mm:2 cannot run nested `read` commands"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := cliTFlat(runCmd(t, ns, "read "+cliTWrite(t, dir, "f.mm", tc.script)+tc.args))
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("responses (-want +got):\n%s", diff)
			}
			if vlan, err := vlans.GetVLAN(ns.Name, "foo"); err == nil {
				t.Errorf("check added the VLAN %v", vlan)
			}
		})
	}

	missing := filepath.Join(dir, "missing")
	want := []string{"|open " + missing + ": no such file or directory"}
	if diff := cmp.Diff(want, cliTFlat(runCmd(t, ns, "read "+missing))); diff != "" {
		t.Errorf("missing file: responses (-want +got):\n%s", diff)
	}
}

func TestDebugProfiles(t *testing.T) {
	base := cliTFiles(t)
	ns := cliTNamespace(t, "debug-profiles")

	for _, tc := range []struct{ cmd, want string }{
		{"debug cpu stop", "|CPU profile not running"},
		{"debug memory m", "|"},
		{"debug goroutine g", "|"},
		{"debug cpu start c", "|"},
		{"debug cpu stop", "|"},
		{"debug cpu stop", "|CPU profile not running"},
		{"debug memory no/such", "|open " + base + "/no/such: no such file or directory"},
	} {
		if diff := cmp.Diff([]string{tc.want}, cliTFlat(runCmd(t, ns, tc.cmd))); diff != "" {
			t.Errorf("%q: responses (-want +got):\n%s", tc.cmd, diff)
		}
	}

	for name, prefix := range map[string]string{"m": "\x1f\x8b", "c": "\x1f\x8b", "g": "goroutine "} {
		if b, err := os.ReadFile(filepath.Join(base, name)); err != nil || !strings.HasPrefix(string(b), prefix) {
			t.Errorf("profile %s starts with %q, %v; want %q", name, b[:min(len(b), 10)], err, prefix)
		}
	}

	resp := runCmdOK(t, ns, "debug")[0]
	if diff := cmp.Diff([]string{"goversion", "goroutines", "cgocalls"}, resp.Header); diff != "" {
		t.Errorf("header (-want +got):\n%s", diff)
	}
	if len(resp.Tabular) != 1 || len(resp.Tabular[0]) != 3 || resp.Tabular[0][0] != runtime.Version() {
		t.Errorf("table = %q, want one row of three columns with %v", resp.Tabular, runtime.Version())
	}
}

// TestDebugCPUProfilerInUse checks a start while another profile runs, which
// minimega did not start.
func TestDebugCPUProfilerInUse(t *testing.T) {
	cliTFiles(t)
	ns := cliTNamespace(t, "debug-cpu-in-use")

	if err := pprof.StartCPUProfile(io.Discard); err != nil {
		t.Skip(err) // go test -cpuprofile
	}
	defer pprof.StopCPUProfile()

	if got, want := runCmdErr(t, ns, "debug cpu start c"), "cpu profiling already in use"; got != want {
		t.Errorf("start: error %q, want %q", got, want)
	}
	if got, want := runCmdErr(t, ns, "debug cpu stop"), "CPU profile not running"; got != want {
		t.Errorf("stop: error %q, want %q", got, want)
	}
}

func TestStatusUpdates(t *testing.T) {
	ns := cliTNamespace(t, "status-updates")
	cliTStatusPeriod(t)

	for _, tc := range []struct{ cmd, want string }{
		{"status updates", "status update frequency: 3s|"},
		{"status updates 5s", "|"},
		{"status updates", "status update frequency: 5s|"},
		{"status updates x", "|invalid frequency duration provided"},
		{"status updates", "status update frequency: 5s|"},
		{"status updates -5s", "|invalid frequency duration provided"},
		{"status updates", "status update frequency: 5s|"},
		{"status updates 0", "|"},
		{"status updates", "status updates disabled|"},
	} {
		if diff := cmp.Diff([]string{tc.want}, cliTFlat(runCmd(t, ns, tc.cmd))); diff != "" {
			t.Errorf("%q: responses (-want +got):\n%s", tc.cmd, diff)
		}
	}
}

func TestQuit(t *testing.T) {
	ns := cliTNamespace(t, "quit")

	// one Shutdown for each fresh, because Shutdown keeps shutdownMu
	fresh := func(t *testing.T) {
		old := shutdown
		shutdown = make(chan os.Signal, 1)
		t.Cleanup(func() {
			signal.Stop(teardownSignals)
			shutdown = old
			shutdownMu = sync.Mutex{}
		})
	}
	closed := func(t *testing.T) {
		polltest.Within(t, "the shutdown", func() { <-shutdown })
	}

	t.Run("delay", func(t *testing.T) {
		fresh(t)
		if diff := cmp.Diff([]string{"quitting after 0 seconds|"}, cliTFlat(runCmd(t, ns, "quit 0"))); diff != "" {
			t.Errorf("responses (-want +got):\n%s", diff)
		}
		closed(t)
	})

	t.Run("no delay", func(t *testing.T) {
		fresh(t)
		go cliQuit(ns, &minicli.Command{}, &minicli.Response{})
		closed(t)
	})

	// "quit" with this delay leaves a goroutine that sleeps, so call the check
	t.Run("longest delay", func(t *testing.T) {
		if got, err := parseQuitDelay("9223372036"); int64(got) != 9223372036 || err != nil {
			t.Errorf("got %v, %v; want 9223372036", got, err)
		}
	})

	const rangeErr = "delay must be from 0 to 9223372036 seconds"

	for _, tc := range []struct{ delay, want string }{
		{"x", `strconv.Atoi: parsing "x": invalid syntax`},
		{"-5", rangeErr},
		{"9223372037", rangeErr},
	} {
		t.Run("bad delay "+tc.delay, func(t *testing.T) {
			fresh(t)
			resps := cliTFlat(runCmd(t, ns, "quit "+tc.delay))
			if diff := cmp.Diff([]string{"|" + tc.want}, resps); diff != "" {
				t.Errorf("responses (-want +got):\n%s", diff)
			}
			if resps[0] == "quitting after "+tc.delay+" seconds|" {
				closed(t) // or it ends a later subtest
			}
			select {
			case <-shutdown:
				t.Error("a bad delay started the shutdown")
			default:
			}
		})
	}
}

func TestClearAll(t *testing.T) {
	cliTFresh(t)
	setTestHostname()
	cliTActive(t, GetOrCreateNamespace(DefaultNamespace))

	oldPlumber := plumber
	plumber = miniplumber.New(nil)
	t.Cleanup(func() { plumber = oldPlumber })

	setup := func() {
		runCmdOK(t, nil, "namespace clear-all")
		runCmdOK(t, nil, "vlans add foo 107")
		runCmdOK(t, nil, "vlans blacklist 108")
	}
	check := func(when, wantErr string) {
		t.Helper()

		if diff := cmp.Diff([]string{"|" + wantErr}, cliTFlat(runCmd(t, nil, "clear all"))); diff != "" {
			t.Errorf("%s: responses (-want +got):\n%s", when, diff)
		}
		if diff := cmp.Diff([]string{DefaultNamespace}, ListNamespaces()); diff != "" {
			t.Errorf("%s: namespaces (-want +got):\n%s", when, diff)
		}
		if rows := vlans.Tabular(""); len(rows) != 0 {
			t.Errorf("%s: VLAN aliases = %v, want none", when, rows)
		}
		if got := vlans.GetBlacklist(); len(got) != 0 {
			t.Errorf("%s: VLAN blacklist = %v, want none", when, got)
		}
		if got := minicli.History(); got != "clear all" {
			t.Errorf("%s: history = %q, want only clear all", when, got)
		}
	}
	pipes := func() []string {
		var res []string
		for _, p := range plumber.Pipes() {
			res = append(res, p.Name())
		}

		return res
	}

	setup()
	w := plumber.NewWriter("clear-all-pipe")
	check("with an open writer", "cannot delete named pipe with open writers")
	if diff := cmp.Diff([]string{"clear-all-pipe"}, pipes()); diff != "" {
		t.Errorf("pipes with an open writer (-want +got):\n%s", diff)
	}

	setup()
	close(w)
	polltest.Until(t, "the pipe has no writers", func() bool {
		return plumber.Pipes()[0].NumWriters() == 0
	})
	check("with no writer", "")
	if left := pipes(); len(left) != 0 {
		t.Errorf("pipes with no writer = %v, want none", left)
	}
}

// "clear all" at the prompt sends "clear namespace all" to the mesh. If it did
// not, a VM on another node would keep a VLAN that this node gives away again.
func TestClearAllGoesToMesh(t *testing.T) {
	cliTFresh(t)
	setTestHostname()
	cliTActive(t, GetOrCreateNamespace(DefaultNamespace))
	GetOrCreateNamespace("clear-all")

	oldPlumber := plumber
	plumber = miniplumber.New(nil)
	t.Cleanup(func() { plumber = oldPlumber })

	// a send to the mesh waits for this lock
	meshageCommandLock.Lock()

	done := make(chan struct{})
	go func() {
		defer close(done)
		runCmd(t, nil, "clear all")
	}()

	polltest.Until(t, "the local namespace to go", func() bool {
		return !slices.Contains(ListNamespaces(), "clear-all")
	})

	select {
	case <-done:
		t.Error("clear all ended with no send to the mesh")
	case <-time.After(200 * time.Millisecond):
	}

	meshageCommandLock.Unlock()
	polltest.Within(t, "clear all to end", func() { <-done })
}

// TestClearAllFromMesh checks that a node that gets "mesh send all clear all"
// clears its namespaces, VLANs, and pipes, and sends the command to no node.
func TestClearAllFromMesh(t *testing.T) {
	nsTRegistry(t)
	net := meshTStart(t)
	meshTTimeout(t, 50*time.Millisecond) // the peers do not answer

	kn1, kn2 := net.Join("kn1", nil), net.Join("kn2", nil)
	runCmd(t, GetOrCreateNamespace(DefaultNamespace), "mesh send all clear all")
	got := (<-kn1.Receive()).Body.(meshageCommand)
	<-kn2.Receive()

	for i, name := range []string{"clear-a", "clear-b"} {
		GetOrCreateNamespace(name)
		if err := vlans.AddAlias(name, "foo", 107+i); err != nil {
			t.Fatal(err)
		}
		plumber.Mode(name+"//p", miniplumber.MODE_RND)
	}
	if _, err := kn1.Set([]string{hostname}, got); err != nil {
		t.Fatal(err)
	}

	var answer *meshageResponse
	polltest.Within(t, "the answer to clear all", func() {
		for answer == nil {
			switch body := (<-kn1.Receive()).Body.(type) {
			case meshageResponse:
				answer = &body
			case meshageCommand:
				t.Errorf("the node sent %q", body.Original)
			}
		}
	})
	if answer.Error != "" || answer.TID != got.TID {
		t.Errorf("answer = %+v, want no error and the TID %d", answer, got.TID)
	}
	if n := len(kn2.Receive()); n != 0 {
		t.Errorf("the node sent %d messages to the other peer, want none", n)
	}

	if diff := cmp.Diff([]string{DefaultNamespace}, ListNamespaces()); diff != "" {
		t.Errorf("namespaces (-want +got):\n%s", diff)
	}
	if rows, pipes := vlans.Tabular(""), plumber.Pipes(); len(rows) != 0 || len(pipes) != 0 {
		t.Errorf("%d VLANs and %d pipes, want none", len(rows), len(pipes))
	}
}

// Bug: with a namespace in front, as in a script, the history had the commands with
// ".record false" and "clear history".
func TestHistoryHiddenInNamespace(t *testing.T) {
	cliTFresh(t)
	ns := cliTNamespace(t, "hidden")
	const (
		before = "echo before"
		after  = `namespace "hidden" echo after`
	)

	for _, tc := range []struct {
		line string
		want []string // the history after a script with line and "echo after"
	}{
		{".record false echo x", []string{before, after}},
		{".rec false echo x", []string{before, after}},
		{"namespace hidden .record false echo x", []string{before, after}},
		{".record", []string{before, after}},
		{"clear history", []string{after}},
		{"clear hist", []string{after}},
		// these stay in the history, as without a namespace
		{".columns a .record false echo x", []string{before, `namespace "hidden" .columns a .record false echo x`, after}},
		{"echo .record false", []string{before, `namespace "hidden" echo .record false`, after}},
	} {
		check := func(how string) {
			t.Helper()
			if diff := cmp.Diff(tc.want, strings.Split(minicli.History(), "\n")); diff != "" {
				t.Errorf("%s of %q: history (-want +got):\n%s", how, tc.line, diff)
			}
		}

		minicli.ClearHistory()
		runCmdOK(t, ns, before)
		cliTRead(t, ns, tc.line+"\necho after\n")
		check("read")

		// "-namespace hidden -e" sends this line
		minicli.ClearHistory()
		runCmdOK(t, ns, before)
		runCmdOK(t, ns, `namespace "hidden" `+tc.line)
		runCmdOK(t, ns, after)
		check("a command")
	}

	// the lines after ".record false" also stay out
	minicli.ClearHistory()
	cliTRead(t, ns, "echo a\n.record false\necho b\n.record true\necho c\n")
	want := `namespace "hidden" echo a` + "\n" + `namespace "hidden" echo c`
	if got := minicli.History(); got != want {
		t.Errorf("history = %q, want %q", got, want)
	}
}

func TestHistoryCommands(t *testing.T) {
	ns := cliTNamespace(t, "history")
	dir := t.TempDir()
	file := filepath.Join(dir, "h")

	minicli.ClearHistory()
	runCmdOK(t, ns, "echo a")
	runCmdOK(t, ns, "echo b")
	runCmdOK(t, ns, "write "+file)

	if b, err := os.ReadFile(file); err != nil || string(b) != "echo a\necho b" {
		t.Errorf("written history = %q, %v; want %q", b, err, "echo a\necho b")
	}
	if got, want := runCmdOK(t, ns, "history")[0].Response, "echo a\necho b\nwrite "+file; got != want {
		t.Errorf("history = %q, want %q", got, want)
	}

	runCmdOK(t, ns, "clear history")
	if got := runCmdOK(t, ns, "history")[0].Response; got != "" {
		t.Errorf("history after the clear = %q, want none", got)
	}

	for path, want := range map[string]string{
		filepath.Join(dir, "missing", "h"): "no such file or directory",
		"/dev/full":                        "no space left on device",
	} {
		if got := runCmdErr(t, ns, "write "+path); !strings.HasSuffix(got, want) {
			t.Errorf("write %v: error %q, want %q", path, got, want)
		}
	}
}

func TestHelpVersionArgs(t *testing.T) {
	ns := cliTNamespace(t, "help-version-args")

	if got, want := runCmdOK(t, ns, "help quit")[0].Response, "quit [delay]"; !strings.Contains(got, want) {
		t.Errorf("help quit = %q, want the usage %q", got, want)
	}
	if got := runCmdOK(t, ns, "help")[0].Response; !regexp.MustCompile(`(?m)^quit \[delay\]\s.*\squit minimega\s*$`).MatchString(got) {
		t.Errorf("help has no line for quit:\n%s", got)
	}

	want := []string{fmt.Sprintf("minimega %v %v %v|", version.Version, version.Revision, version.Date)}
	if diff := cmp.Diff(want, cliTFlat(runCmd(t, ns, "version"))); diff != "" {
		t.Errorf("version (-want +got):\n%s", diff)
	}

	resp := runCmdOK(t, ns, "args")[0]
	i := slices.Index(resp.Header, "base")
	if i < 0 || len(resp.Tabular) != 1 || len(resp.Tabular[0]) != len(resp.Header) {
		t.Fatalf("args: header %q, table %q", resp.Header, resp.Tabular)
	}
	if got := resp.Tabular[0][i]; got != *f_base {
		t.Errorf("args: base = %q, want %q", got, *f_base)
	}
}
