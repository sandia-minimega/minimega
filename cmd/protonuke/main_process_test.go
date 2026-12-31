// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
)

// mainEnv makes TestMainHelper run main in place of the tests. Its value is the
// port of the parent that all clients except HTTP and HTTPS connect to.
const mainEnv = "PROTONUKE_TEST_PORT"

// stopWaitEnv is stopWait in TestMainHelper.
const stopWaitEnv = "PROTONUKE_TEST_STOP_WAIT"

// noListenEnv makes each server in TestMainHelper fail to listen.
const noListenEnv = "PROTONUKE_TEST_NO_LISTEN"

// TestMainHelper is the process that startMain starts. Its servers listen on
// free loopback ports and write "listen <network> <address> <port>".
func TestMainHelper(t *testing.T) {
	port := os.Getenv(mainEnv)
	if port == "" {
		return
	}

	listen = func(network, address string) (net.Listener, error) {
		if os.Getenv(noListenEnv) != "" {
			return nil, errors.New("no listener")
		}
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err == nil {
			fmt.Println("listen", network, address, l.Addr().(*net.TCPAddr).Port)
		}
		return l, err
	}
	listenPacket = func(network, address string) (net.PacketConn, error) {
		if os.Getenv(noListenEnv) != "" {
			return nil, errors.New("no listener")
		}
		c, err := net.ListenPacket("udp", "127.0.0.1:0")
		if err == nil {
			fmt.Println("listen", network, address, c.LocalAddr().(*net.UDPAddr).Port)
		}
		return c, err
	}
	dnsPort, PORT, smtpPort, *f_ircport = port, ":"+port, ":"+port, port
	ftpHost = "127.0.0.1"
	ftpPort, _ = strconv.Atoi(port)
	if d, err := time.ParseDuration(os.Getenv(stopWaitEnv)); err == nil {
		stopWait = d
	}

	os.Args = append([]string{"protonuke"}, os.Args[slices.Index(os.Args, "--")+1:]...)
	main()
	os.Exit(0)
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// mainProc is a process that runs main.
type mainProc struct {
	cmd            *exec.Cmd
	stdout, stderr syncBuffer
	exited         chan struct{}
}

// startMain runs main with args in a process of its own. Its clients connect to
// port. The test kills it when it ends.
func startMain(t *testing.T, port string, env []string, args ...string) *mainProc {
	t.Helper()

	p := &mainProc{exited: make(chan struct{})}
	p.cmd = exec.Command(os.Args[0], append([]string{"-test.run=^TestMainHelper$", "--"}, args...)...)
	p.cmd.Env = append(os.Environ(), mainEnv+"="+port, "TMPDIR="+t.TempDir())
	p.cmd.Env = append(p.cmd.Env, env...)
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

// interrupt sends SIGINT to p.
func (p *mainProc) interrupt(t *testing.T) {
	t.Helper()

	if err := p.cmd.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
}

// ended reports whether p ended.
func (p *mainProc) ended() bool {
	select {
	case <-p.exited:
		return true
	default:
		return false
	}
}

// wait waits for the end of p and returns its exit status.
func (p *mainProc) wait(t *testing.T) int {
	t.Helper()

	polltest.UntilWithin(t, "protonuke ends", 30*time.Second, p.ended)

	return p.cmd.ProcessState.ExitCode()
}

// waitOutput waits until stdout matches re and returns the submatches.
func (p *mainProc) waitOutput(t *testing.T, re string) []string {
	t.Helper()

	var m []string
	polltest.UntilWithin(t, "stdout matches "+re, 30*time.Second, func() bool {
		if p.ended() {
			t.Fatalf("protonuke ended with %v:\n%s", p.cmd.ProcessState, p.stderr.String())
		}
		m = regexp.MustCompile(re).FindStringSubmatch(p.stdout.String())
		return m != nil
	})

	return m
}

// SIGINT ends all servers, and protonuke then exits with status 0.
func TestMainServers(t *testing.T) {
	ftp := strconv.Itoa(freePort(t))
	p := startMain(t, ftp, nil, "-serve", "-level", "warn", "-report", "20ms",
		"-dns", "-http", "-https", "-irc", "-ftps", "-ssh", "-smtp")
	p.waitOutput(t, `(?s)(listen (tcp|udp) :`+ftp+` .*){4}`) // dns, irc, smtp, and ssh
	p.waitOutput(t, `(?m)^listen tcp :https \d+$`)
	port := p.waitOutput(t, `(?m)^listen tcp :http (\d+)$`)[1]
	dialUp(t, ftp)

	resp, err := http.Get("http://127.0.0.1:" + port)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	http.DefaultClient.CloseIdleConnections()
	p.waitOutput(t, `(?m)^http\t+1\t+\d+\.\d hits/min$`)

	p.interrupt(t)
	if status := p.wait(t); status != 0 || p.stderr.String() != "" {
		t.Errorf("exit status %v, stderr %q", status, p.stderr.String())
	}
}

// Bug: SIGTERM ended protonuke without the stop of its services.
func TestMainTerminate(t *testing.T) {
	p := startMain(t, "1", nil, "-serve", "-http")
	p.waitOutput(t, `(?m)^listen tcp :http \d+$`)
	if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if status := p.wait(t); status != 0 || p.stderr.String() != "" {
		t.Errorf("%v, stderr %q, want status 0", p.cmd.ProcessState, p.stderr.String())
	}
}

// With -ftp and -ftps, two servers used the same port, and one of them failed.
func TestMainFTPAndFTPS(t *testing.T) {
	for _, flags := range [][]string{{"-ftp"}, {"-ftp", "-ftps"}} {
		t.Run(strings.Join(flags, ""), func(t *testing.T) {
			t.Parallel()

			port := strconv.Itoa(freePort(t))
			p := startMain(t, port, nil, append([]string{"-serve", "-report", "20ms"}, flags...)...)
			dialUp(t, port)
			p.waitOutput(t, `(?m)^`+flags[len(flags)-1][1:]+`\t+0\t+0.0 hits/min$`)
			p.interrupt(t)
			if status := p.wait(t); status != 0 || p.stderr.String() != "" {
				t.Errorf("exit status %v, stderr %q", status, p.stderr.String())
			}
		})
	}
}

// SIGINT ends all clients, also when a server sends nothing.
func TestMainClients(t *testing.T) {
	port, l := silentServer(t)
	proxy := "=http://127.0.0.1:" + port

	for _, tt := range []struct {
		name  string
		env   []string
		args  []string
		conns int
	}{
		{"tcp", nil, []string{"-ssh", "-smtp", "-irc", "-dns", "-report", "0", "127.0.0.1"}, 3},
		// the proxy keeps the name of the host from a resolver
		{"http", []string{"HTTP_PROXY" + proxy, "HTTPS_PROXY" + proxy}, []string{"-http", "-https", "protonuke.test"}, 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := startMain(t, port, append(tt.env, stopWaitEnv+"=20s"), append([]string{"-level", "warn"}, tt.args...)...)
			polltest.UntilWithin(t, "all clients connect", 30*time.Second, func() bool { return int(l.open.Load()) == tt.conns })

			p.interrupt(t)
			if status := p.wait(t); status != 0 || strings.Contains(p.stderr.String(), "did not stop") {
				t.Errorf("exit status %v, stderr %q", status, p.stderr.String())
			}
			polltest.Until(t, "the connections end", func() bool { return l.open.Load() == 0 })
		})
	}
}

// The FTP library cannot end a read, so main does not wait for the client of a
// silent server longer than stopWait, or than the next SIGINT.
func TestMainStopWait(t *testing.T) {
	port, l := silentServer(t)

	for _, tt := range []struct {
		flag     string
		wait     string
		again    bool // send SIGINT until protonuke ends
		wantWarn bool
	}{
		{"-ftp", "50ms", false, true},
		{"-ftps", "1h", true, false},
	} {
		t.Run(tt.wait, func(t *testing.T) {
			p := startMain(t, port, []string{stopWaitEnv + "=" + tt.wait}, "-level", "warn", tt.flag, "127.0.0.1")
			polltest.UntilWithin(t, "the client connects", 30*time.Second, func() bool { return l.open.Load() == 1 })

			p.interrupt(t)
			polltest.UntilWithin(t, "protonuke ends", 30*time.Second, func() bool {
				if tt.again {
					p.cmd.Process.Signal(syscall.SIGINT)
				}
				return p.ended()
			})
			if status := p.wait(t); status != 0 {
				t.Errorf("exit status %v", status)
			}
			if got := strings.Contains(p.stderr.String(), "did not stop within"); got != tt.wantWarn {
				t.Errorf("stderr = %q", p.stderr.String())
			}
			polltest.Until(t, "the connection ends", func() bool { return l.open.Load() == 0 })
		})
	}
}

// Each invalid use ends with status 1 and its reason.
func TestMainErrors(t *testing.T) {
	dir := t.TempDir()
	for name, text := range map[string]string{"empty": "[]", "invalid": "{"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}

	for _, tt := range []struct {
		args []string
		want string
	}{
		{[]string{"127.0.0.1"}, "no enabled services"},
		{[]string{"-http", "-httptlscert", "a", "127.0.0.1"}, "must provide both"},
		{[]string{"-http", "-httptlskey", "a", "127.0.0.1"}, "must provide both"},
		{[]string{"-http", "-u", "-1s", "127.0.0.1"}, "must be > 0"},
		{[]string{"-http", "a b"}, "invalid host or ip a b"},
		{[]string{"-http"}, "no hosts specified"},
		{[]string{"-http", "-ipv4=false", "-ipv6=false", "127.0.0.1"}, "at least one of IPv4 or IPv6"},
		{[]string{"-serve", "-https", "-httptlscert", dir + "/none", "-httptlskey", dir + "/none"}, "no such file"},
		{[]string{"-serve", "-smtp", "-httptlscert", dir + "/none", "-httptlskey", dir + "/none"}, "no such file"},
		{[]string{"-serve", "-ftps", "-httptlscert", dir + "/none", "-httptlskey", dir + "/none"}, "no such file"},
		// this printed reports with no pause
		{[]string{"-http", "-report", "-1s", "127.0.0.1"}, "time between reports must be >= 0"},
		// the log did not have the reason
		{[]string{"-irc", "-messages", dir, "127.0.0.1"}, "is a directory"},
		{[]string{"-smtp", "-smtpmail", dir + "/none", "127.0.0.1"}, "no such file"},
		{[]string{"-smtp", "-smtpmail", dir + "/invalid", "127.0.0.1"}, "invalid: unexpected EOF"},
		// Bug: an unknown TLS version set no limit.
		{[]string{"-https", "-tlsversion", "tls12", "127.0.0.1"}, "unknown TLS version tls12"},
		{[]string{"-serve", "-ftps", "-tlsversion", "1.2"}, "unknown TLS version 1.2"},
		// this was a panic at the first mail
		{[]string{"-smtp", "-smtpmail", dir + "/empty", "127.0.0.1"}, "no email in " + dir},
	} {
		t.Run(strings.ReplaceAll(strings.Join(tt.args, " "), dir, "dir"), func(t *testing.T) {
			p := startMain(t, "1", nil, tt.args...)
			if status := p.wait(t); status != 1 || !strings.Contains(p.stderr.String(), tt.want) {
				t.Errorf("exit status %v, want 1, stderr %q, want %q", status, p.stderr.String(), tt.want)
			}
		})
	}

	p := startMain(t, "1", []string{"TMPDIR=" + dir + "/none"}, "-serve", "-ftps")
	if status := p.wait(t); status != 1 || !strings.Contains(p.stderr.String(), "no such file") {
		t.Errorf("no temporary folder: exit status %v, want 1, stderr %q", status, p.stderr.String())
	}
}

// A server that cannot listen ends protonuke with status 1.
func TestMainNoListener(t *testing.T) {
	for _, flag := range []string{"-dns", "-http", "-https", "-irc", "-smtp", "-ssh"} {
		p := startMain(t, "1", []string{noListenEnv + "=1"}, "-serve", flag)
		if status := p.wait(t); status != 1 || !strings.Contains(p.stderr.String(), "no listener") {
			t.Errorf("%v: exit status %v, want 1, stderr %q", flag, status, p.stderr.String())
		}
	}

	// Bug: the FTP server only logged the error, and protonuke went on.
	port, _ := silentServer(t)
	for _, flag := range []string{"-ftp", "-ftps"} {
		p := startMain(t, port, nil, "-serve", flag)
		if status := p.wait(t); status != 1 || !strings.Contains(p.stderr.String(), "Error starting server: listen tcp 127.0.0.1:"+port+": ") {
			t.Errorf("%v: exit status %v, want 1, stderr %q", flag, status, p.stderr.String())
		}
	}
}

func TestMainProtocol(t *testing.T) {
	for flag, want := range map[string]string{"-ipv4=true": "tcp", "-ipv6=false": "tcp4", "-ipv4=false": "tcp6"} {
		t.Run(flag, func(t *testing.T) {
			t.Parallel()

			p := startMain(t, "1", nil, "-serve", "-http", flag)
			p.waitOutput(t, `(?m)^listen `+want+` :http \d+$`)
			p.interrupt(t)
			if status := p.wait(t); status != 0 {
				t.Errorf("exit status %v", status)
			}
		})
	}
}

// protonuke starts with each TLS version of the help text.
func TestMainTLSVersion(t *testing.T) {
	for _, version := range []string{"tls1.0", "tls1.1", "tls1.2", "tls1.3"} {
		t.Run(version, func(t *testing.T) {
			t.Parallel()

			p := startMain(t, "1", nil, "-serve", "-http", "-tlsversion", version)
			p.waitOutput(t, `(?m)^listen tcp :http \d+$`)
			p.interrupt(t)
			if status := p.wait(t); status != 0 {
				t.Errorf("exit status %v", status)
			}
		})
	}
}

func TestMainUsage(t *testing.T) {
	p := startMain(t, "1", nil, "-h")
	if status := p.wait(t); status != 0 {
		t.Errorf("exit status %v", status)
	}
	for _, want := range []string{"Usage: protonuke [flags] target(s)\n", "\n  -httpimagesize value\n", "\n  -smtpuser string\n", "\n  targets may include a hostname"} {
		if !strings.Contains(p.stderr.String(), want) {
			t.Errorf("the usage does not have %q:\n%v", want, p.stderr.String())
		}
	}
}
