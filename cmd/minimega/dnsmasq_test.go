// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// fake dnsmasq: answers -v with a version, else writes its pid to --pid-file
// and sleeps until SIGTERM.
const fakeDnsmasqScript = `#!/bin/sh
if [ "$1" = "-v" ]; then echo "Dnsmasq version 2.90  Copyright (c) 2000-2024 Simon Kelley"; exit 0; fi
for a in "$@"; do case "$a" in --pid-file=*) echo $$ > "${a#--pid-file=}";; esac; done
exec sleep 60
`

func runDnsmasq(t *testing.T, cmd string) *minicli.Response {
	t.Helper()
	resp := &minicli.Response{}
	if err := cliDnsmasq(nil, minicli.MustCompile(cmd), resp); err != nil {
		t.Fatalf("%q: %v", cmd, err)
	}
	return resp
}

type dnsmasqSignalCall struct {
	pid int
	sig os.Signal
}

// fakeDnsmasqProcess returns a process value for pid. Use it only where the
// test replaces dnsmasqSignal: no real signal must go to pid.
func fakeDnsmasqProcess(t *testing.T, pid int) *os.Process {
	t.Helper()

	p, err := os.FindProcess(pid)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Release() })
	return p
}

// fakeDnsmasq replaces the running dnsmasq servers with one server for each
// PID in pids and records the signals that minimega sends. Each PID is both
// the child PID and the content of the PID file. A PID of 0 gives a server
// that has no PID file.
func fakeDnsmasq(t *testing.T, pids ...int) (map[int]*dnsmasqServer, *[]dnsmasqSignalCall) {
	t.Helper()

	oldServers, oldSignal := dnsmasqServers, dnsmasqSignal
	t.Cleanup(func() { dnsmasqServers, dnsmasqSignal = oldServers, oldSignal })

	dnsmasqServers = map[int]*dnsmasqServer{}
	for id, pid := range pids {
		dir := t.TempDir()
		d := &dnsmasqServer{
			Path:        dir,
			Hostdir:     filepath.Join(dir, "hostdir"),
			DHCPdir:     filepath.Join(dir, "dhcpdir"),
			DHCPoptsdir: filepath.Join(dir, "dhcpoptsdir"),
			DHCPhosts:   map[string]string{},
			Hostnames:   map[string]string{},
			proc:        fakeDnsmasqProcess(t, pid),
		}
		for _, p := range []string{d.Hostdir, d.DHCPdir, d.DHCPoptsdir} {
			if err := os.MkdirAll(p, 0755); err != nil {
				t.Fatal(err)
			}
		}
		if pid != 0 {
			pidfile := filepath.Join(dir, "dnsmasq.pid")
			if err := os.WriteFile(pidfile, []byte(strconv.Itoa(pid)+"\n"), 0644); err != nil {
				t.Fatal(err)
			}
		}
		dnsmasqServers[id] = d
	}

	calls := &[]dnsmasqSignalCall{}
	dnsmasqSignal = func(p *os.Process, sig os.Signal) error {
		*calls = append(*calls, dnsmasqSignalCall{p.Pid, sig})
		if p.Pid == 999999 {
			return syscall.ESRCH
		}
		return nil
	}

	return dnsmasqServers, calls
}

func runDnsmasqConfigure(t *testing.T, input string) *minicli.Response {
	t.Helper()

	resp := &minicli.Response{}
	if err := cliDnsmasqConfigure(nil, minicli.MustCompile(input), resp); err != nil {
		t.Fatalf("%v: %v", input, err)
	}
	return resp
}

// "dnsmasq kill all" races with the waiter goroutines deleting from the map
// as the killed servers exit.
func TestDnsmasqKillAllRace(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "dnsmasq"), []byte(fakeDnsmasqScript), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))

	oldBase := *f_base
	*f_base = dir
	defer func() { *f_base = oldBase }()

	for i := 0; i < 5; i++ {
		runDnsmasq(t, fmt.Sprintf("dnsmasq start 10.0.0.%d 10.0.1.1 10.0.1.9", i+1))
	}

	// wait for the fake servers to write their pid files
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		ok := true
		for _, row := range runDnsmasq(t, "dnsmasq").Tabular {
			if row[5] == "-1" {
				ok = false
			}
		}
		if ok {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	runDnsmasq(t, "dnsmasq kill all")

	for time.Now().Before(deadline.Add(5 * time.Second)) {
		if len(runDnsmasq(t, "dnsmasq").Tabular) == 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("servers never exited")
}

func TestDnsmasqConfigureReloadsDHCPFiles(t *testing.T) {
	servers, calls := fakeDnsmasq(t, 4242)
	hup := []dnsmasqSignalCall{{4242, syscall.SIGHUP}}
	dhcp := filepath.Join(servers[0].DHCPdir, "dhcp")
	opts := filepath.Join(servers[0].DHCPoptsdir, "dhcp-options")

	runDnsmasqConfigure(t, "dnsmasq configure 0 ip 00:11:22:33:44:55 10.0.0.50")
	if !slices.Equal(*calls, hup) {
		t.Fatalf("after adding a static IP: got signals %v, want %v", *calls, hup)
	}

	// a changed entry stays active in dnsmasq until SIGHUP
	*calls = nil
	runDnsmasqConfigure(t, "dnsmasq configure 0 ip 00:11:22:33:44:55 10.0.0.60")
	if !slices.Equal(*calls, hup) {
		t.Fatalf("after changing a static IP: got signals %v, want %v", *calls, hup)
	}
	if got, want := readFile(t, dhcp), "00:11:22:33:44:55,10.0.0.60\n"; got != want {
		t.Errorf("dhcp file: got %q, want %q", got, want)
	}

	*calls = nil
	runDnsmasqConfigure(t, "dnsmasq configure 0 options option:dns-server,10.0.0.1")
	if !slices.Equal(*calls, hup) {
		t.Fatalf("after adding an option: got signals %v, want %v", *calls, hup)
	}
	if got, want := readFile(t, opts), "option:dns-server,10.0.0.1\n"; got != want {
		t.Errorf("options file: got %q, want %q", got, want)
	}

	// queries, DNS entries, and upstream servers do not need a reload:
	// dnsmasq rereads --hostsdir files and polls the resolv file by itself
	*calls = nil
	runDnsmasqConfigure(t, "dnsmasq configure 0 ip")
	runDnsmasqConfigure(t, "dnsmasq configure 0 options")
	runDnsmasqConfigure(t, "dnsmasq configure 0 dns 10.0.0.50 foo.example")
	runDnsmasqConfigure(t, "dnsmasq configure 0 dns upstream server 1.1.1.1")
	if len(*calls) != 0 {
		t.Fatalf("got signals %v, want none", *calls)
	}
}

func TestDnsmasqConfigureReloadsEachServer(t *testing.T) {
	servers, calls := fakeDnsmasq(t, 100, 200)

	runDnsmasqConfigure(t, "dnsmasq configure all ip 00:11:22:33:44:55 10.0.0.50")

	got := slices.Clone(*calls)
	slices.SortFunc(got, func(a, b dnsmasqSignalCall) int { return a.pid - b.pid })
	want := []dnsmasqSignalCall{{100, syscall.SIGHUP}, {200, syscall.SIGHUP}}
	if !slices.Equal(got, want) {
		t.Fatalf("got signals %v, want %v", got, want)
	}

	for id, d := range servers {
		if got := readFile(t, filepath.Join(d.DHCPdir, "dhcp")); got != "00:11:22:33:44:55,10.0.0.50\n" {
			t.Errorf("server %v dhcp file: %q", id, got)
		}
	}
}

// A dnsmasq that has no PID file yet, or that exited, must not turn a
// successful file write into a command error.
func TestDnsmasqConfigureReloadFailure(t *testing.T) {
	servers, calls := fakeDnsmasq(t, 0, 999999)

	runDnsmasqConfigure(t, "dnsmasq configure 0 ip 00:11:22:33:44:55 10.0.0.50")
	if len(*calls) != 0 {
		t.Errorf("server without a PID file: got signals %v, want none", *calls)
	}

	runDnsmasqConfigure(t, "dnsmasq configure 1 options option:dns-server,10.0.0.1")
	if want := []dnsmasqSignalCall{{999999, syscall.SIGHUP}}; !slices.Equal(*calls, want) {
		t.Errorf("exited server: got signals %v, want %v", *calls, want)
	}

	if got := readFile(t, filepath.Join(servers[0].DHCPdir, "dhcp")); got != "00:11:22:33:44:55,10.0.0.50\n" {
		t.Errorf("dhcp file: %q", got)
	}
	if got := readFile(t, filepath.Join(servers[1].DHCPoptsdir, "dhcp-options")); got != "option:dns-server,10.0.0.1\n" {
		t.Errorf("options file: %q", got)
	}
}

// A failed write must not reload dnsmasq.
func TestDnsmasqConfigureWriteFailure(t *testing.T) {
	servers, calls := fakeDnsmasq(t, 4242)
	missing := filepath.Join(t.TempDir(), "missing")
	servers[0].DHCPdir = missing
	servers[0].DHCPoptsdir = missing

	runDnsmasqConfigure(t, "dnsmasq configure 0 ip 00:11:22:33:44:55 10.0.0.50")
	if len(*calls) != 0 {
		t.Errorf("failed hosts write: got signals %v, want none", *calls)
	}

	*calls = nil
	runDnsmasqConfigure(t, "dnsmasq configure 0 options option:dns-server,10.0.0.1")
	if len(*calls) != 0 {
		t.Errorf("failed options write: got signals %v, want none", *calls)
	}
}

// A bad PID file must not send a signal or give a command error.
func TestDnsmasqConfigureBadPIDFile(t *testing.T) {
	tests := []struct {
		content string
		child   int
	}{
		{content: "x\n", child: 4242},
		{content: "", child: 4242},
		// the child PID equals the file so that only the range check applies
		{content: "0\n", child: 0},
		{content: "-1\n", child: -1},
		{content: "1\n", child: 1},
	}

	for _, tt := range tests {
		servers, calls := fakeDnsmasq(t, 4242)
		servers[0].proc = fakeDnsmasqProcess(t, tt.child)
		pidfile := filepath.Join(servers[0].Path, "dnsmasq.pid")
		if err := os.WriteFile(pidfile, []byte(tt.content), 0644); err != nil {
			t.Fatal(err)
		}

		runDnsmasqConfigure(t, "dnsmasq configure 0 ip 00:11:22:33:44:55 10.0.0.50")
		runDnsmasqConfigure(t, "dnsmasq configure 0 options option:dns-server,10.0.0.1")
		if len(*calls) != 0 {
			t.Errorf("PID file %q: got signals %v, want none", tt.content, *calls)
		}
	}
}

// A PID file that names another process must not send a signal.
func TestDnsmasqConfigurePIDMismatch(t *testing.T) {
	servers, calls := fakeDnsmasq(t, 4242)
	servers[0].proc = fakeDnsmasqProcess(t, 4243)

	runDnsmasqConfigure(t, "dnsmasq configure 0 ip 00:11:22:33:44:55 10.0.0.50")
	runDnsmasqConfigure(t, "dnsmasq configure 0 options option:dns-server,10.0.0.1")
	if len(*calls) != 0 {
		t.Errorf("got signals %v, want none", *calls)
	}
}

// After Wait reaped the dnsmasq child, the OS can give its PID to another
// process, so reload must send nothing even when the PID file has that PID.
func TestDnsmasqReloadReapedProcess(t *testing.T) {
	cmd := exec.Command("true")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	pidfile := filepath.Join(dir, "dnsmasq.pid")
	if err := os.WriteFile(pidfile, []byte(strconv.Itoa(cmd.Process.Pid)+"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	d := &dnsmasqServer{Path: dir, proc: cmd.Process}

	var warnings strings.Builder
	var logMu sync.Mutex
	log.AddLogger("test:"+t.Name(), writerFunc(func(p []byte) (int, error) {
		logMu.Lock()
		defer logMu.Unlock()
		return warnings.Write(p)
	}), log.WARN, false)
	t.Cleanup(func() { log.DelLogger("test:" + t.Name()) })

	oldSignal := dnsmasqSignal
	t.Cleanup(func() { dnsmasqSignal = oldSignal })
	var sigErr error
	dnsmasqSignal = func(p *os.Process, sig os.Signal) error {
		sigErr = oldSignal(p, sig)
		return sigErr
	}

	d.reload()
	if !errors.Is(sigErr, os.ErrProcessDone) {
		t.Errorf("signal to reaped process: got %v, want %v", sigErr, os.ErrProcessDone)
	}
	logMu.Lock()
	defer logMu.Unlock()
	if got := warnings.String(); got != "" {
		t.Errorf("got warnings %q, want none", got)
	}
}

func TestReadDnsmasqPID(t *testing.T) {
	dir := t.TempDir()
	if _, err := readDnsmasqPID(dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing PID file: got %v, want ErrNotExist", err)
	}

	pidfile := filepath.Join(dir, "dnsmasq.pid")
	for _, content := range []string{"x\n", "", "0\n", "-1\n", "1\n"} {
		if err := os.WriteFile(pidfile, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
		if pid, err := readDnsmasqPID(dir); err == nil {
			t.Errorf("PID file %q: got %v, want an error", content, pid)
		}
	}

	if err := os.WriteFile(pidfile, []byte("1234\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if pid, err := readDnsmasqPID(dir); err != nil || pid != 1234 {
		t.Errorf("got %v, %v, want 1234", pid, err)
	}
}

func TestDnsmasqClientIDArgs(t *testing.T) {
	tests := []struct {
		version []int
		err     error
		want    bool
	}{
		{version: []int{2, 73}},
		{version: []int{2, 80}},
		{version: []int{2, 81}, want: true},
		{version: []int{2, 90}, want: true},
		{version: []int{3, 0}, want: true},
		{err: errors.New("check dnsmasq version failed")},
	}

	for _, tt := range tests {
		for _, userConfig := range []bool{false, true} {
			probes := 0
			got := dnsmasqClientIDArgs(func() ([]int, error) {
				probes++
				return tt.version, tt.err
			}, userConfig)

			var want []string
			if tt.want && !userConfig {
				want = []string{"--dhcp-ignore-clid"}
			}
			if !slices.Equal(got, want) {
				t.Errorf("version %v, err %v, user config %v: got %q, want %q", tt.version, tt.err, userConfig, got, want)
			}
			if userConfig && probes != 0 {
				t.Errorf("version %v, err %v: probed the version with a user config", tt.version, tt.err)
			}
		}
	}
}

func TestDnsmasqArgs(t *testing.T) {
	d := &dnsmasqServer{
		Addr:        "10.0.0.1",
		MinRange:    "10.0.0.2",
		MaxRange:    "10.0.0.254",
		Path:        "/mm/dnsmasq_1",
		Hostdir:     "/mm/dnsmasq_1/hostdir",
		DHCPdir:     "/mm/dnsmasq_1/dhcpdir",
		DHCPoptsdir: "/mm/dnsmasq_1/dhcpoptsdir",
	}
	newDnsmasq := func() ([]int, error) { return []int{2, 91}, nil }
	oldDnsmasq := func() ([]int, error) { return []int{2, 79}, nil }

	base := []string{
		"/usr/sbin/dnsmasq",
		"--keep-in-foreground",
		"--user=root",
		"--dhcp-hostsdir=/mm/dnsmasq_1/dhcpdir",
		"--dhcp-optsdir=/mm/dnsmasq_1/dhcpoptsdir",
		"--hostsdir=/mm/dnsmasq_1/hostdir",
		"--pid-file=/mm/dnsmasq_1/dnsmasq.pid",
		"--resolv-file=/mm/dnsmasq_1/resolv.conf",
	}
	dhcp := []string{
		"--except-interface", "lo",
		"--listen-address", "10.0.0.1",
		"--bind-interfaces",
		"--dhcp-range", "10.0.0.2,10.0.0.254",
		"--dhcp-leasefile=/mm/dnsmasq_1/dnsmasq.leases",
		"--dhcp-lease-max=4294967295",
	}
	join := func(parts ...[]string) []string { return slices.Concat(parts...) }

	// dnsmasq start 10.0.0.1 10.0.0.2 10.0.0.254
	got := d.args("/usr/sbin/dnsmasq", "", newDnsmasq)
	if want := join(base, []string{"--dhcp-ignore-clid"}, dhcp); !slices.Equal(got, want) {
		t.Errorf("no config file:\ngot  %q\nwant %q", got, want)
	}

	got = d.args("/usr/sbin/dnsmasq", "", oldDnsmasq)
	if want := join(base, dhcp); !slices.Equal(got, want) {
		t.Errorf("dnsmasq 2.79:\ngot  %q\nwant %q", got, want)
	}

	// dnsmasq start 10.0.0.1 10.0.0.2 10.0.0.254 /tmp/extra.conf
	got = d.args("/usr/sbin/dnsmasq", "/tmp/extra.conf", newDnsmasq)
	if want := join(base, dhcp, []string{"--conf-file=/tmp/extra.conf"}); !slices.Equal(got, want) {
		t.Errorf("with config file:\ngot  %q\nwant %q", got, want)
	}

	// dnsmasq start /tmp/extra.conf
	d.Addr, d.MinRange, d.MaxRange = "", "", ""
	got = d.args("/usr/sbin/dnsmasq", "/tmp/extra.conf", newDnsmasq)
	if want := join(base, []string{"--conf-file=/tmp/extra.conf"}); !slices.Equal(got, want) {
		t.Errorf("config file only:\ngot  %q\nwant %q", got, want)
	}
}
