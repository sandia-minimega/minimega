// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"encoding/json"
	"flag"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// mainEnv makes TestMainHelper run main in place of the tests.
const mainEnv = "MM_TEST_MAIN"

// sysClassNetEnv has the folder that main uses in place of /sys/class/net.
const sysClassNetEnv = "MM_TEST_SYS_CLASS_NET"

// mainWait bounds the start and the end of a process that runs main.
const mainWait = 30 * time.Second

// TestMainHelper is the process that mainProcess returns: minirouter with the
// arguments after "--". In a normal run it does nothing.
func TestMainHelper(t *testing.T) {
	if os.Getenv(mainEnv) != "1" {
		return
	}

	if dir := os.Getenv(sysClassNetEnv); dir != "" {
		sysClassNet = dir
	}
	// main adds its own loggers
	log.DelLogger("stderr")
	os.Args = append([]string{"minirouter"}, os.Args[slices.Index(os.Args, "--")+1:]...)
	main()
	os.Exit(0)
}

// mainProc is a process that runs main.
type mainProc struct {
	cmd            *exec.Cmd
	stdout, stderr syncBuffer
	exited         chan struct{}
}

// mainProcess starts a process that runs main with args and with the programs
// of the test. The end of the test kills it.
func mainProcess(t *testing.T, args ...string) *mainProc {
	t.Helper()

	p := &mainProc{exited: make(chan struct{})}
	p.cmd = exec.Command(os.Args[0], append([]string{"-test.run=^TestMainHelper$", "--"}, args...)...)
	// a race build waits 1 s before it exits
	p.cmd.Env = append(os.Environ(), mainEnv+"=1", "GORACE=atexit_sleep_ms=0")
	if dir := flag.Lookup("test.gocoverdir").Value.String(); dir != "" {
		p.cmd.Env = append(p.cmd.Env, "GOCOVERDIR="+dir)
	}
	p.cmd.Stdout, p.cmd.Stderr = &p.stdout, &p.stderr
	if err := p.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		defer close(p.exited)
		p.cmd.Wait()
	}()
	t.Cleanup(func() {
		p.cmd.Process.Kill()
		<-p.exited
	})

	return p
}

// wait waits for the end of p, and checks its exit status and its error output.
func (p *mainProc) wait(t *testing.T, status int, stderr string) {
	t.Helper()

	polltest.UntilWithin(t, "minirouter ends", mainWait, func() bool {
		select {
		case <-p.exited:
			return true
		default:
			return false
		}
	})
	if got := p.cmd.ProcessState.ExitCode(); got != status {
		t.Errorf("exit status %d, want %d", got, status)
	}
	if got := p.stderr.String(); !strings.Contains(got, stderr) || stderr == "" && got != "" {
		t.Errorf("stderr = %q, want %q", got, stderr)
	}
}

// connects reports if a daemon listens on the command socket in dir.
func connects(dir string) bool {
	c, err := net.Dial("unix", filepath.Join(dir, "minirouter"))
	if err != nil {
		return false
	}
	c.Close()

	return true
}

// The -cli output is the source of the API reference.
func TestMainCLI(t *testing.T) {
	p := mainProcess(t, "-cli")
	p.wait(t, 0, "")

	var handlers []struct {
		Patterns []string `json:"patterns"`
	}
	if err := json.Unmarshal([]byte(p.stdout.String()), &handlers); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(handlers, func(h struct {
		Patterns []string `json:"patterns"`
	}) bool {
		return slices.Contains(h.Patterns, "bird <flush,>")
	}) {
		t.Errorf("-cli has no pattern of bird: %v", handlers)
	}
}

// A daemon runs the config that "minirouter -u" sends, and ends at a SIGTERM.
//
// Bug: the statistics started before main read -miniccc. With the race
// detector, the daemon then ends with the status 66.
func TestMainDaemon(t *testing.T) {
	calls := fakePrograms(t, "ip", "miniccc")
	net := fakeSysClassNet(t, map[string]string{"eth0": "1"})
	stats := filepath.Join(net, "eth0", "statistics")
	if err := os.Mkdir(stats, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"rx_bytes", "tx_bytes"} {
		if err := os.WriteFile(filepath.Join(stats, name), []byte("7"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv(sysClassNetEnv, net)
	dir := filepath.Join(t.TempDir(), "base")
	args := []string{"-path", dir, "-miniccc", filepath.Join(os.Getenv("PATH"), "miniccc")}

	d := mainProcess(t, args...)
	polltest.UntilWithin(t, "the command socket works", mainWait, func() bool { return connects(dir) })

	config := filepath.Join(t.TempDir(), "config")
	// the route comes before any flush, as in a file that a user wrote
	const lines = "bird static fd00:14::/64 fd00::8 out\nip add lo 11.0.0.1/32\nip add lo dhcp\n"
	if err := os.WriteFile(config, []byte(lines), 0o644); err != nil {
		t.Fatal(err)
	}
	mainProcess(t, append(args, "-u", config)...).wait(t, 0, "")

	var got string
	polltest.UntilWithin(t, "the daemon runs the config, and minimega gets the log and the counters", mainWait, func() bool {
		got += strings.Join(calls(), "\n") + "\n"
		_, tag, _ := strings.Cut(got, "miniccc -tag minirouter_log ")
		return strings.Contains(got, "ip addr replace 11.0.0.1/32 dev lo\n") && strings.Contains(tag, "Cannot put dhcp on Loopback interface") &&
			strings.Contains(got, "miniccc -tag minirouter_eth0_rx_bytes 7\n")
	})

	mainProcess(t, args...).wait(t, 1, "minirouter appears to already be running, override with -force")

	if err := d.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	d.wait(t, 0, "Cannot put dhcp on Loopback interface")
	if _, err := os.Lstat(filepath.Join(dir, "minirouter")); !os.IsNotExist(err) {
		t.Errorf("the socket after the end of the daemon: %v", err)
	}
}

// A daemon that was killed leaves its socket. -force replaces it.
func TestMainForce(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	dir := t.TempDir()
	socket := filepath.Join(dir, "minirouter")
	if err := os.WriteFile(socket, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	d := mainProcess(t, "-path", dir, "-miniccc", "", "-force")
	polltest.UntilWithin(t, "the command socket works", mainWait, func() bool { return connects(dir) })

	// the end fails when the socket is gone
	if err := os.Remove(socket); err != nil {
		t.Fatal(err)
	}
	if err := d.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	d.wait(t, 1, "no such file or directory")
}

func TestMainErrors(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	full := t.TempDir()
	if err := os.MkdirAll(filepath.Join(full, "minirouter", "x"), 0o755); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		// Bug: minirouter -u succeeded when no daemon got the config
		{"update with no daemon", []string{"-path", dir, "-u", file}, "minirouter: connect: no such file or directory"},
		{"base path is a file", []string{"-path", file}, "mkdir base path: mkdir " + file + ": not a directory"},
		{"force with a folder", []string{"-path", full, "-force"}, "minirouter: directory not empty"},
		{"path is too long", []string{"-path", filepath.Join(dir, strings.Repeat("x", 120))}, "commandSocketStart: listen unix"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mainProcess(t, append(tc.args, "-miniccc", "")...).wait(t, 1, tc.want)
		})
	}
}
