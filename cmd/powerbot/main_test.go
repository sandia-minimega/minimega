// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bytes"
	"errors"
	"flag"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// mainEnv makes TestMainHelper run main in place of the tests.
const mainEnv = "MM_TEST_MAIN"

func TestMain(m *testing.M) {
	loginDelay = 0
	goleak.VerifyTestMain(m)
}

// TestMainHelper is the process that powerbot runs: main with the arguments
// after "--". In a normal run it does nothing.
func TestMainHelper(t *testing.T) {
	if os.Getenv(mainEnv) != "1" {
		return
	}

	telnetLimit = 500 * time.Millisecond
	os.Args = append([]string{"powerbot"}, os.Args[slices.Index(os.Args, "--")+1:]...)
	main()
	os.Exit(0)
}

// setVar sets a variable until the end of the test.
func setVar[T any](t *testing.T, v *T, value T) {
	t.Helper()

	old := *v
	*v = value
	t.Cleanup(func() { *v = old })
}

// powerbot runs powerbot to its end, with conf as its config file. It returns
// the exit status, stdout, and stderr.
func powerbot(t *testing.T, conf string, args ...string) (int, string, string) {
	t.Helper()

	args = append([]string{"-test.run=^TestMainHelper$", "--", "-config", writeConf(t, conf)}, args...)
	cmd := exec.Command(os.Args[0], args...)
	// the race detector waits 1 s at the end of a process
	cmd.Env = append(os.Environ(), mainEnv+"=1", "GORACE=atexit_sleep_ms=0")
	if dir := flag.Lookup("test.gocoverdir").Value.String(); dir != "" {
		cmd.Env = append(cmd.Env, "GOCOVERDIR="+dir)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr

	var err error
	polltest.Within(t, "powerbot", func() { err = cmd.Run() })
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatal(err)
	}

	return cmd.ProcessState.ExitCode(), stdout.String(), stderr.String()
}

// Bug: powerbot ended with status 0 when it did not do the action.
func TestMainFailures(t *testing.T) {
	p := serverTech()
	p.reply = map[string]string{"status": statusReply}
	p.start(t)
	gone := serverTech().start(t)
	gone.port = "1" // nothing listens there
	silent := serverTech()
	silent.silent = true
	silent.start(t)
	tl := trippLite().start(t)
	ipmi, _ := ipmitool(t)
	conf := "prefix n\n" + ipmi + p.device("p1", "servertech") + tl.device("tl", "tripplite") + gone.device("gone", "servertech") + silent.device("silent", "servertech") +
		"device p2 serialpdu /dev/tty0 nil nil nil\n" +
		"node n1 p1 .AA1\n" +
		"node n2 gone .AA1\n" +
		"node n3 silent .AA1\n" +
		"node n4 p1 .AA9\n" +
		"node n5 NA NA\n" +
		"node n6 NA NA 10.0.0.9 u p\n" +
		"node n7 p1 .AA2 10.0.0.9 u p\n" +
		"node n9 p2 1\n" +
		"node n10 tl 1\n"

	for _, tc := range []struct {
		args   []string
		status int
		stdout string
		stderr []string
	}{
		{[]string{"status", "n1"}, 0, "n1: On\n", nil},
		// IPMI fails, and the PDU does it
		{[]string{"status", "n7"}, 0, "n7: Off\n", nil},
		{[]string{"on", "n2"}, 1, "", []string{"gone: dial tcp 127.0.0.1:1: connect: connection refused"}},
		{[]string{"on", "n3"}, 1, "", []string{"silent: read tcp ", "i/o timeout"}},
		{[]string{"status", "n[1,4]"}, 1, "n1: On\n", []string{"p1: the PDU gave no status for n4"}},
		// one node fails, and the others get the action
		{[]string{"status", "n[1,5]"}, 1, "n1: On\n", []string{"n5: no PDU outlet, and no IPMI data"}},
		{[]string{"-pdu", "on", "n6"}, 1, "", []string{"n6: no PDU outlet" + log.Reset}},
		{[]string{"off", "n6"}, 1, "", []string{"n6: no PDU outlet, and IPMI failed: exit status 1: Error: Unable to establish IPMI v2 / RMCP+ session"}},
		// Bug: this was a panic.
		{[]string{"on", "n9"}, 1, "", []string{`p2: unknown PDU type "serialpdu"`}},
		{[]string{"on", "n10"}, 0, "", nil},
		{[]string{"status", "n10"}, 1, "", []string{"tl: the status of a Tripp Lite PDU is not yet implemented"}},
		{[]string{"off", "n8"}, 1, "", []string{"n8: no PDU outlet, and no IPMI data"}},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			status, stdout, stderr := powerbot(t, conf, tc.args...)
			if status != tc.status || stdout != tc.stdout {
				t.Errorf("exit status %d, stdout %q, want %d and %q", status, stdout, tc.status, tc.stdout)
			}
			for _, want := range tc.stderr {
				if !strings.Contains(stderr, want) {
					t.Errorf("stderr = %q, want %q", stderr, want)
				}
			}
			if tc.stderr == nil && stderr != "" {
				t.Errorf("stderr = %q, want nothing", stderr)
			}
		})
	}
}

// powerbot handles the PDUs in the order of their names. Here that is the reverse order of the
// nodes: a loop over a small map starts at a random entry, but it keeps the order.
func TestMainDeviceOrder(t *testing.T) {
	conf := "prefix n\n"
	for _, name := range []string{"p1", "p2", "p3"} {
		p := serverTech()
		p.reply = map[string]string{"status": statusReply}
		conf += p.start(t).device(name, "servertech")
	}
	conf += "node n1 p3 .AA1\nnode n2 p2 .AA2\nnode n3 p1 .AA3\n"

	status, stdout, stderr := powerbot(t, conf, "status")
	if want := "n3: On\nn2: Off\nn1: On\n"; status != 0 || stdout != want || stderr != "" {
		t.Errorf("exit status %d, stdout %q, stderr %q, want 0 and %q", status, stdout, stderr, want)
	}
}

// Bug: a node list with no action, and the action "full" from the help, were
// rejected. An unknown action connected to the PDU first, and two lists ran
// status for all nodes with exit status 0.
func TestMainArgs(t *testing.T) {
	const usage = "powerbot: control a PDU.\n"
	const all = "n1: On\nn2: Off\n"

	for _, tc := range []struct {
		args    []string
		status  int
		stdout  string // the start of stdout
		stderr  string // a part of stderr
		connect bool   // powerbot connects to the PDU
	}{
		{nil, 0, all, "", true},
		{[]string{"status"}, 0, all, "", true},
		{[]string{"n2"}, 0, "n2: Off\n", "", true},
		{[]string{"n[1-2]"}, 0, all, "", true},
		{[]string{"on"}, 1, "", "invalid range specification", false},
		{[]string{"off", "n1", "n2"}, 1, usage, "invalid arguments", false},
		{[]string{"reboot", "n1"}, 1, usage, "invalid arguments", false},
		// Bug: an empty list of nodes, such as from a variable that is not set, was all nodes.
		{[]string{"off", ""}, 1, usage, "invalid arguments", false},
		{[]string{"status", ""}, 0, all, "", true},
		{[]string{"temp", "n1"}, 1, "Invalid PDU command; Remaining nodes skipped.\n", "n1: a PDU has no sensors, and no IPMI data", false},
		{[]string{"info", "n[1-2]"}, 1, "Invalid PDU command; Remaining nodes skipped.\n", "n2: a PDU has no sensors, and no IPMI data", false},
		{[]string{"full", "n3"}, 0, "n3 :\nTemp ", "", false},
		{[]string{"-pdu", "full", "n3"}, 1, "Invalid PDU command; Remaining nodes skipped.\n", "n3: a PDU has no sensors" + log.Reset, false},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			p := serverTech()
			p.reply = map[string]string{"status": statusReply}
			p.start(t)
			ipmi, _ := ipmitool(t)
			conf := "prefix n\n" + ipmi + p.device("p1", "servertech") + "node n1 p1 .AA1\nnode n2 p1 .AA2\n"
			if slices.Contains(tc.args, "n3") {
				conf += "node n3 p1 .AA3 10.0.0.5 u p\n"
			}
			status, stdout, stderr := powerbot(t, conf, tc.args...)
			if status != tc.status || !strings.HasPrefix(stdout, tc.stdout) || tc.stdout == "" && stdout != "" {
				t.Errorf("exit status %d, stdout %q, want %d and %q", status, stdout, tc.status, tc.stdout)
			}
			if !strings.Contains(stderr, tc.stderr) || tc.stderr == "" && stderr != "" {
				t.Errorf("stderr = %q, want %q", stderr, tc.stderr)
			}
			p.mu.Lock()
			defer p.mu.Unlock()
			if got := len(p.conns) > 0; got != tc.connect {
				t.Errorf("connected to the PDU: %v, want %v", got, tc.connect)
			}
		})
	}
}

// Each action reaches the outlet of the node.
func TestMainActions(t *testing.T) {
	for action, want := range map[string]string{"on": "on .AA1", "off": "off .AA1", "cycle": "reboot .AA1"} {
		p := serverTech().start(t)
		status, stdout, stderr := powerbot(t, "prefix n\n"+p.device("p1", "servertech")+"node n1 p1 .AA1\nnode n2 p1 .AA2\n", action, "n1")
		if status != 0 || stdout != "" || stderr != "" {
			t.Errorf("%v: exit status %d, stdout %q, stderr %q, want 0 and no output", action, status, stdout, stderr)
		}
		if got := p.commands(); len(got) != 2 || !slices.Contains(got, want) || !slices.Contains(got, "exit") {
			t.Errorf("%v: the PDU got %q, want %q", action, got, want)
		}
	}
}
