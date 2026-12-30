// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// sysTLogs gives the test no log state, a mesh with no peers, and a namespace.
// The cleanup restores the state and the logger stderr of the test binary.
func sysTLogs(t *testing.T) *Namespace {
	t.Helper()

	ns := cliTNamespace(t, "sys-log")
	cliTMesh(t)

	level, file, ring, node := logLevel, logFile, logRing, logMeshNode
	logLevel, logFile, logRing, logMeshNode = log.WARN, nil, nil, ""
	t.Cleanup(func() {
		runCmdOK(t, ns, "clear log")
		logLevel, logFile, logRing, logMeshNode = level, file, ring, node
		log.Init()
	})

	return ns
}

const sysTNoDest = "log destination node not found: gone"

// Bug: after "clear log filter", each warning about a missing destination caused the next one.
func TestClearLogFilterWithMesh(t *testing.T) {
	ns := sysTLogs(t)
	logged := cliTLog(t)
	if err := setupMeshageLogging("gone"); err != nil {
		t.Fatal(err)
	}
	runCmdOK(t, ns, "clear log filter")

	const n = 50
	for i := range n {
		log.Warn("line %d", i)
	}
	polltest.Until(t, "each line has its warning", func() bool { return logged(sysTNoDest) >= n })
	if got := logged(sysTNoDest); got != n {
		t.Errorf("%d warnings for %d lines", got, n)
	}
}

// Bug: two nodes that log to each other sent each line back and forth forever.
func TestMeshLogNotSentBack(t *testing.T) {
	sysTLogs(t)
	logged := cliTLog(t)

	const line = "2026/12/23 10:00:00 INFO meshage.go:140: [node: %v] 2026/12/23 10:00:00 INFO a.go:1: x\n"
	w := meshageLogWriter{dest: "gone"}
	for range 50 {
		fmt.Fprintf(w, line, "gone")
		fmt.Fprint(w, "two fields\n")
	}
	fmt.Fprintf(w, line, "gone2")

	polltest.Until(t, "the line of another node is sent", func() bool { return logged(sysTNoDest) >= 1 })
	if got := logged(sysTNoDest); got != 1 {
		t.Errorf("sent %d lines, want 1", got)
	}
}

func TestLogLevelCommand(t *testing.T) {
	ns := sysTLogs(t)
	log.AddLogger("sys-test", io.Discard, log.FATAL, false)
	t.Cleanup(func() { log.DelLogger("sys-test") })
	if err := setupMeshageLogging("gone"); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		cmd, level, mesh string
	}{
		{"log level error", "error", "error"},
		{"log level debug", "debug", "info"},
		{"log level warn", "warn", "warn"},
		// Bug: with -level debug, "clear log level" gave the mesh logger its own debug logs.
		{"clear log level", "debug", "info"},
	} {
		runCmdOK(t, ns, tc.cmd)
		if got := runCmdOK(t, ns, "log level")[0].Response; got != tc.level {
			t.Errorf("log level after %q = %q, want %q", tc.cmd, got, tc.level)
		}
		for name, want := range map[string]string{"sys-test": tc.level, "meshage": tc.mesh} {
			if got, err := log.GetLevel(name); err != nil || got.String() != want {
				t.Errorf("level of %v after %q = %v, %v, want %v", name, tc.cmd, got, err, want)
			}
		}
	}
}

func TestLogCommands(t *testing.T) {
	ns := sysTLogs(t)
	dir := t.TempDir()
	file, other := filepath.Join(dir, "new", "a.log"), filepath.Join(dir, "b.log")
	blocked := cliTWrite(t, dir, "blocked", "")

	for _, tc := range []struct{ cmd, want, err string }{
		{"log stderr", "true", ""},
		{"log stderr false", "", ""},
		{"log stderr", "false", ""},
		{"log stderr true", "", ""},
		{"log stderr", "true", ""},

		{"log file", "", ""},
		{"log file " + file, "", ""},
		{"log file", file, ""},
		{"log file " + other, "", ""},
		{"log file", other, ""},
		{"log file " + dir, "", "is a directory"},
		{"log file " + blocked + "/x/y", "", "not a directory"},
		// Bug: a file that did not open ended the file logging.
		{"log file", other, ""},
		{"clear log file", "", ""},
		{"log file", "", ""},

		{"log mesh", "mesh logging disabled", ""},
		{"log mesh gone", "", "node gone not in mesh"},

		{"log ring", "", "cannot dump log ring, not enabled"},
		{"log ring x", "", `strconv.Atoi: parsing "x": invalid syntax`},
		{"log ring 0", "", "invalid log ring size: 0"},
		{"log ring -1", "", "invalid log ring size: -1"},
		{"log ring 5", "", ""},
		{"log ring", "", ""},
		{"clear log ring", "", ""},
		{"log ring", "", "cannot dump log ring, not enabled"},

		{"log syslog remote tcp 127.0.0.1:x", "", "x"},
	} {
		r := runCmd(t, ns, tc.cmd)[0]
		if tc.want != r.Response || (r.Error == "") != (tc.err == "") || !strings.Contains(r.Error, tc.err) {
			t.Errorf("%q: response %q, error %q; want %q, %q", tc.cmd, r.Response, r.Error, tc.want, tc.err)
		}
	}
}

// Bug: "clear log" ended the logging to stderr, which is on by default.
func TestClearLogStderr(t *testing.T) {
	ns := sysTLogs(t)
	old := log.VerboseFlag
	t.Cleanup(func() { log.VerboseFlag = old })

	for _, verbose := range []string{"true", "false"} {
		log.VerboseFlag = verbose == "true"
		for _, before := range []string{"true", "false"} {
			for _, cmd := range []string{"clear log stderr", "clear log"} {
				runCmdOK(t, ns, "log level error")
				runCmdOK(t, ns, "log stderr "+before)
				runCmdOK(t, ns, cmd)
				if got := runCmdOK(t, ns, "log stderr")[0].Response; got != verbose {
					t.Errorf("-v=%v: \"log stderr %v\", %q: log stderr = %v", verbose, before, cmd, got)
				}
				if level, err := log.GetLevel("stderr"); err == nil && level != logLevel {
					t.Errorf("-v=%v: \"log stderr %v\", %q: level %v, want %v", verbose, before, cmd, level, logLevel)
				}
			}
		}
	}
}

func TestLogFileContent(t *testing.T) {
	ns := sysTLogs(t)
	a, b := filepath.Join(t.TempDir(), "a"), filepath.Join(t.TempDir(), "b")
	for _, step := range []struct{ cmd, msg string }{
		{"log file " + a, "sys one"},
		{"log file " + b, "sys two"},
		{"log file " + a, "sys three"},
		{"clear log", "sys four"},
	} {
		runCmdOK(t, ns, step.cmd)
		log.Warn("%s", step.msg)
	}
	for file, want := range map[string]string{a: "sys one sys three", b: "sys two"} {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, l := range strings.Split(string(data), "\n") {
			if _, msg, ok := strings.Cut(l, ": sys "); ok {
				got = append(got, "sys "+msg)
			}
		}
		if diff := cmp.Diff(want, strings.Join(got, " ")); diff != "" {
			t.Errorf("%v (-want +got):\n%s", file, diff)
		}
	}
}

func TestLogRingDump(t *testing.T) {
	ns := sysTLogs(t)
	dump := func() string { return runCmdOK(t, ns, "log ring")[0].Response }

	runCmdOK(t, ns, "log ring 2")
	for i := range 3 {
		log.Warn("sys-ring %d", i)
	}
	if got := dump(); strings.Contains(got, "sys-ring 0") || !strings.Contains(got, "sys-ring 1") || !strings.Contains(got, "sys-ring 2") {
		t.Errorf("ring = %q, want the lines 1 and 2", got)
	}
	runCmdOK(t, ns, "log ring 3")
	if got := dump(); strings.Contains(got, "sys-ring") {
		t.Errorf("new ring = %q", got)
	}
}

func TestLogFilterCommand(t *testing.T) {
	ns := sysTLogs(t)
	log.AddLogger("sys-a", io.Discard, log.WARN, false)
	t.Cleanup(func() { log.DelLogger("sys-a") })
	logs := nsTLog(t, log.WARN)

	runCmdOK(t, ns, "log filter sys-secret")
	runCmdOK(t, ns, "log filter sys-secret")
	log.Warn("a sys-secret")
	if got := runCmdOK(t, ns, "log filter")[0].Response; got != "[sys-secret]" {
		t.Errorf("log filter = %q", got)
	}
	runCmdOK(t, ns, "clear log filter")
	log.Warn("b sys-secret")
	if got := runCmdOK(t, ns, "log filter")[0].Response; got != "" {
		t.Errorf("log filter after the clear = %q", got)
	}
	if got := logs.String(); strings.Contains(got, "a sys-secret") || !strings.Contains(got, "b sys-secret") {
		t.Errorf("log = %q", got)
	}
}

// Bug: after an error of Close, each later "log file" and "clear log" failed.
func TestLogFileCloseError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x")
	for _, cmd := range []string{"log file " + path, "clear log file"} {
		t.Run(strings.ReplaceAll(cmd, path, "F"), func(t *testing.T) {
			ns := sysTLogs(t)
			f, err := os.Create(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
			logFile = f

			if got, want := runCmdErr(t, ns, cmd), "file already closed"; !strings.Contains(got, want) {
				t.Errorf("error %q, want %q", got, want)
			}
			runCmdOK(t, ns, cmd)
		})
	}
}

// Bug: "clear log syslog" and a second "log syslog" left the connection open.
func TestLogSyslogClosesConnection(t *testing.T) {
	ns := sysTLogs(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	open := func() net.Conn {
		t.Helper()

		runCmdOK(t, ns, "log syslog remote tcp "+l.Addr().String())
		c, err := l.Accept()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		if err := c.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
			t.Fatal(err)
		}
		return c
	}
	// ended returns what the server read until the client closed
	ended := func(c net.Conn) string {
		t.Helper()

		b, err := io.ReadAll(c)
		if err != nil {
			t.Errorf("read to the end of the connection: %v", err)
		}
		return string(b)
	}

	first := open()
	log.Warn("sys one")
	second := open()
	log.Warn("sys two")
	runCmdOK(t, ns, "clear log syslog")
	log.Warn("sys three")

	if got := ended(first); !strings.Contains(got, "sys one") || strings.Contains(got, "sys two") {
		t.Errorf("first server got %q", got)
	}
	if got := ended(second); !strings.Contains(got, "sys two") || strings.Contains(got, "sys three") {
		t.Errorf("second server got %q", got)
	}
}

func TestLogSyslogUDP(t *testing.T) {
	ns := sysTLogs(t)
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	runCmdOK(t, ns, "log syslog remote udp "+pc.LocalAddr().String())
	log.Warn("sys udp")
	pc.SetReadDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, 4096)
	n, _, err := pc.ReadFrom(buf)
	if err != nil || !strings.Contains(string(buf[:n]), "sys udp") || !strings.Contains(string(buf[:n]), "minimega[") {
		t.Errorf("packet %q, %v", buf[:n], err)
	}
}

// Bug: the syslog logger kept the old level when "log level" ran during the dial.
func TestLogSyslogLevelDuringDial(t *testing.T) {
	ns := sysTLogs(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	// a blocked write holds the lock of the loggers, so AddSyslog waits after its dial
	pr, pw := io.Pipe()
	log.AddLogger("sys-block", pw, log.WARN, false)
	t.Cleanup(func() { log.DelLogger("sys-block") })
	defer pr.Close()
	go log.Warn("sys block")
	if _, err := pr.Read(make([]byte, 1)); err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		if r := runCmd(t, ns, "log syslog remote tcp "+l.Addr().String()); r.Error() != "" {
			t.Error(r.Error())
		}
	}()
	if err := l.(*net.TCPListener).SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	c, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	logStateLock.Lock()
	logLevel = log.ERROR
	logStateLock.Unlock()
	pr.Close()
	polltest.Within(t, "log syslog", func() { <-done })
	if got, err := log.GetLevel("syslog"); err != nil || got != log.ERROR {
		t.Errorf("level of the syslog logger = %v, %v, want error", got, err)
	}
}

// Bug: "log filter" failed when "clear log file" removed a logger between its two steps.
func TestLogFilterRace(t *testing.T) {
	ns := sysTLogs(t)
	file := filepath.Join(t.TempDir(), "log")
	// with more loggers, the time between the two steps is longer
	for i := range 50 {
		name := fmt.Sprintf("sys-%d", i)
		log.AddLogger(name, io.Discard, log.FATAL, false)
		t.Cleanup(func() { log.DelLogger(name) })
	}

	nsTRace(func(int) {
		if r := runCmd(t, ns, "log filter sys-secret"); r.Error() != "" {
			t.Error(r.Error())
		}
	}, func(int) {
		runCmd(t, ns, "log file "+file)
		runCmd(t, ns, "clear log file")
	})
}

// Bug: the log commands of two clients used the log state with no lock.
func TestLogCommandsRace(t *testing.T) {
	ns := sysTLogs(t)
	file := filepath.Join(t.TempDir(), "log")
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	addr := pc.LocalAddr().String()
	names := strings.NewReplacer(file, "F", addr, "A")

	// run returns a function that runs each command of cmds
	run := func(cmds string) func(int) {
		return func(int) {
			for _, cmd := range strings.Split(cmds, "; ") {
				runCmd(t, ns, cmd)
			}
		}
	}
	for _, tc := range [][2]string{
		{"log level warn", "log level"},
		{"log file " + file, "log file"},
		{"log file " + file, "clear log file"},
		{"log ring 5", "clear log ring"},
		{"clear log mesh", "log mesh"},
		// "log stderr true" reads the level only when the logger is off
		{"log level warn", "log stderr false; log stderr true"},
		{"log level warn", "log syslog remote udp " + addr},
	} {
		t.Run(names.Replace(tc[0]+","+tc[1]), func(t *testing.T) {
			nsTRace(run(tc[0]), run(tc[1]))
		})
	}
	// main starts the mesh logger when a node of the mesh can already send a command.
	// A command here would also take the lock of the loggers, which can hide the race.
	t.Run("log level,startMeshageLogging", func(t *testing.T) {
		nsTRace(func(int) {
			logStateLock.Lock()
			defer logStateLock.Unlock()

			logLevel = log.WARN
		}, func(int) {
			if err := startMeshageLogging("gone"); err != nil {
				t.Error(err)
			}
		})
	})
}

func TestLogMeshCommand(t *testing.T) {
	ns := sysTLogs(t)
	if err := setupMeshageLogging(""); err != nil || logMeshNode != "" {
		t.Errorf("no node: %v, %q", err, logMeshNode)
	}
	if err := setupMeshageLogging(hostname); err == nil {
		t.Error("the node logs to itself")
	}
	logLevel = log.DEBUG
	if err := setupMeshageLogging("gone"); err != nil {
		t.Fatal(err)
	}
	if got, err := log.GetLevel("meshage"); err != nil || got != log.INFO {
		t.Errorf("level of the mesh logger = %v, %v, want info", got, err)
	}
	if got, want := runCmdOK(t, ns, "log mesh")[0].Response, "sending all logs to node gone"; got != want {
		t.Errorf("log mesh = %q, want %q", got, want)
	}
	// a refused node keeps the logger
	if got, want := runCmdErr(t, ns, "log mesh "+hostname), "cannot use self as destination node for mesh logging"; got != want {
		t.Errorf("error %q, want %q", got, want)
	}
	if got, want := runCmdOK(t, ns, "log mesh")[0].Response, "sending all logs to node gone"; got != want {
		t.Errorf("log mesh = %q, want %q", got, want)
	}
	if _, err := log.GetLevel("meshage"); err != nil {
		t.Errorf("the mesh logger is gone: %v", err)
	}
	runCmdOK(t, ns, "clear log mesh")
	if got, want := runCmdOK(t, ns, "log mesh")[0].Response, "mesh logging disabled"; got != want {
		t.Errorf("log mesh = %q, want %q", got, want)
	}
	if _, err := log.GetLevel("meshage"); err == nil {
		t.Error("the mesh logger is still there")
	}
	// a new node replaces the old one: the mesh of a node with no name has only that node
	if err := setupMeshageLogging("gone"); err != nil {
		t.Fatal(err)
	}
	runCmdOK(t, ns, `log mesh ""`)
	if got, want := runCmdOK(t, ns, "log mesh")[0].Response, "mesh logging disabled"; got != want {
		t.Errorf("log mesh = %q, want %q", got, want)
	}
	if _, err := log.GetLevel("meshage"); err == nil {
		t.Error("the logger of the old node is still there")
	}
}
