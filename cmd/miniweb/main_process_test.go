// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"flag"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// mainEnv makes TestMainHelper run main in place of the tests.
const mainEnv = "MM_TEST_MAIN"

// mainWait bounds the start and the end of a process that runs main.
const mainWait = 30 * time.Second

// TestMainHelper is the process that newProcess returns: miniweb with the
// arguments after "--". In a normal run it does nothing.
func TestMainHelper(t *testing.T) {
	if os.Getenv(mainEnv) != "1" {
		return
	}

	// main adds its own loggers
	log.DelLogger("stderr")
	os.Args = append([]string{"miniweb"}, os.Args[slices.Index(os.Args, "--")+1:]...)
	main()
	os.Exit(0)
}

// output collects the output of a process.
type output struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (o *output) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()

	return o.buf.Write(p)
}

func (o *output) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()

	return o.buf.String()
}

// process is a process that runs main.
type process struct {
	cmd            *exec.Cmd
	stdout, stderr output
	exited         chan struct{}
}

func newProcess(args ...string) *process {
	p := &process{exited: make(chan struct{})}
	p.cmd = exec.Command(os.Args[0], append([]string{"-test.run=^TestMainHelper$", "--"}, args...)...)
	// a race build sleeps 1 s at its end
	p.cmd.Env = append([]string{"GORACE=atexit_sleep_ms=0"}, os.Environ()...)
	p.cmd.Env = append(p.cmd.Env, mainEnv+"=1", "TERM=xterm")
	if dir := flag.Lookup("test.gocoverdir").Value.String(); dir != "" {
		p.cmd.Env = append(p.cmd.Env, "GOCOVERDIR="+dir)
	}
	p.cmd.Stdout, p.cmd.Stderr = &p.stdout, &p.stderr

	return p
}

// start starts p with start and kills it when the test ends.
func (p *process) start(t *testing.T, start func() error) *process {
	t.Helper()

	if err := start(); err != nil {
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

// wait waits for the end of p and returns its exit status.
func (p *process) wait(t *testing.T) int {
	t.Helper()

	polltest.UntilWithin(t, "miniweb ends", mainWait, func() bool {
		select {
		case <-p.exited:
			return true
		default:
			return false
		}
	})

	return p.cmd.ProcessState.ExitCode()
}

func TestMainErrors(t *testing.T) {
	dir := t.TempDir()
	bad := filepath.Join(dir, "bad")
	if err := os.WriteFile(bad, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		args   []string
		status int
		want   string
	}{
		{[]string{"-h"}, 0, "limit miniweb to a namespace"},
		// Bug: the text named a flag that does not exist
		{[]string{"-bootstrap"}, 1, "must specify -passwords for bootstrap"},
		{[]string{"-passwords", bad}, 1, "unexpected EOF"},
		{[]string{"-passwords", bad + "-missing"}, 1, "no such file or directory"},
		{[]string{"-root", bad + "-missing"}, 1, "no such file or directory"},
		{[]string{"-root", dir, "-cert", bad}, 1, "must specify both cert and key files to enable TLS"},
		{[]string{"-root", dir, "-addr", "127.0.0.1:x"}, 1, "listen tcp"},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			p := newProcess(tc.args...)
			if got := p.start(t, p.cmd.Start).wait(t); got != tc.status {
				t.Errorf("exit status %v, want %v", got, tc.status)
			}
			if got := p.stderr.String(); !strings.Contains(got, tc.want) {
				t.Errorf("stderr = %q, want %q", got, tc.want)
			}
		})
	}
}

// writeCert writes a certificate for 127.0.0.1 and its key to dir.
func writeCert(t *testing.T, dir string) (cert, key string, pool *x509.CertPool) {
	t.Helper()

	private, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotAfter:     time.Now().Add(time.Hour),
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1)},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, private.Public(), private)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(private)
	if err != nil {
		t.Fatal(err)
	}

	cert, key = filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	if err := os.WriteFile(cert, certPEM, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(key, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0600); err != nil {
		t.Fatal(err)
	}
	pool = x509.NewCertPool()
	pool.AppendCertsFromPEM(certPEM)

	return cert, key, pool
}

// freeAddr returns a loopback address with a port that is free now.
func freeAddr(t *testing.T) string {
	t.Helper()

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	return l.Addr().String()
}

// TestMainServe runs the server with HTTP and with HTTPS until SIGTERM.
func TestMainServe(t *testing.T) {
	cert, key, pool := writeCert(t, t.TempDir())
	setRules(t, "/ jon")
	passwd := filepath.Join(t.TempDir(), "passwd")
	if err := savePasswords(passwd); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		scheme string
		args   []string
	}{
		{"http", nil},
		{"https", []string{"-cert", cert, "-key", key}},
	} {
		t.Run(tc.scheme, func(t *testing.T) {
			addr := freeAddr(t)
			p := newProcess(append([]string{"-addr", addr, "-root", "../../web", "-base", t.TempDir(), "-passwords", passwd}, tc.args...)...)
			p.start(t, p.cmd.Start)

			client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
				DisableKeepAlives: true,
				TLSClientConfig:   &tls.Config{RootCAs: pool},
			}}
			get := func(login bool) (int, error) {
				req, err := http.NewRequest("GET", tc.scheme+"://"+addr+"/hosts", nil)
				if err != nil {
					return 0, err
				}
				if login {
					req.SetBasicAuth("jon", "pw")
				}
				resp, err := client.Do(req)
				if err != nil {
					return 0, err
				}
				resp.Body.Close()
				return resp.StatusCode, nil
			}

			polltest.UntilWithin(t, "miniweb serves", mainWait, func() bool {
				select {
				case <-p.exited:
					t.Fatalf("miniweb ended with %v:\n%v", p.cmd.ProcessState, p.stderr.String())
				default:
				}
				_, err := get(false)
				return err == nil
			})
			for login, want := range map[bool]int{false: http.StatusUnauthorized, true: http.StatusOK} {
				if got, err := get(login); got != want {
					t.Errorf("GET /hosts, login %v = %v, %v, want %v", login, got, err, want)
				}
			}

			if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil {
				t.Fatal(err)
			}
			if got := p.wait(t); got != 0 {
				t.Errorf("exit status %v after SIGTERM, want 0", got)
			}
		})
	}
}

// TestMainBootstrap answers the prompts of -bootstrap on a terminal.
func TestMainBootstrap(t *testing.T) {
	const eof = "\x04"

	for _, tc := range []struct {
		name string
		// a prompt, then its answer
		talk   []string
		status int
		want   string
		rules  []string
	}{
		{"two users", []string{
			"Username: ", "jon\r", "Password: ", "pw1\r", "Confirm Password: ", "pw1\r",
			"Path: ", "/vm/fritz\r", "Username: ", "fritz\r", "Password: ", "pw2\r", "Confirm Password: ", "pw2\r",
			"Path: ", eof,
		}, 0, "", []string{"/ jon pw1", "/vm/fritz fritz pw2"}},
		{"end at a user name", []string{"Username: ", eof}, 1, "no passwords recorded", nil},
		{"end at a password", []string{"Username: ", "jon\r", "Password: ", eof}, 1, "no passwords recorded", nil},
		{"end at the second password", []string{"Username: ", "jon\r", "Password: ", "a\r", "Confirm Password: ", eof}, 1, "no passwords recorded", nil},
		{"no user name", []string{"Username: ", "\r"}, 1, "invalid username, must not be empty", nil},
		{"no password", []string{"Username: ", "jon\r", "Password: ", "\r", "Confirm Password: ", "\r"}, 1, "invalid password, must not be empty", nil},
		{"two different passwords", []string{"Username: ", "jon\r", "Password: ", "a\r", "Confirm Password: ", "b\r"}, 1, "passwords do not match", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fname := filepath.Join(t.TempDir(), "passwd")
			p := newProcess("-bootstrap", "-passwords", fname)

			// a terminal of its own, with a width for the prompts
			ptm, pts, err := pty.Open()
			if err != nil {
				t.Fatal(err)
			}
			defer ptm.Close()
			defer pts.Close()
			if err := pty.Setsize(ptm, &pty.Winsize{Rows: 24, Cols: 80}); err != nil {
				t.Fatal(err)
			}
			p.cmd.Stdin, p.cmd.Stdout = pts, pts
			p.start(t, p.cmd.Start)

			var seen strings.Builder
			ptm.SetReadDeadline(time.Now().Add(mainWait))
			for i := 0; i < len(tc.talk); i += 2 {
				for !strings.HasSuffix(seen.String(), tc.talk[i]) {
					var b [1]byte
					if _, err := ptm.Read(b[:]); err != nil {
						t.Fatalf("no prompt %q after %q: %v, stderr %q", tc.talk[i], seen.String(), err, p.stderr.String())
					}
					seen.Write(b[:])
				}
				seen.Reset()
				if _, err := ptm.Write([]byte(tc.talk[i+1])); err != nil {
					t.Fatal(err)
				}
			}

			if got := p.wait(t); got != tc.status {
				t.Errorf("exit status %v, want %v", got, tc.status)
			}
			if got := p.stderr.String(); !strings.Contains(got, tc.want) {
				t.Errorf("stderr = %q, want %q", got, tc.want)
			}

			setRules(t)
			if tc.status != 0 {
				if _, err := os.Stat(fname); !os.IsNotExist(err) {
					t.Errorf("password file after an error: %v", err)
				}
				return
			}
			if err := parsePasswords(fname); err != nil {
				t.Fatal(err)
			}
			if len(passwords) != len(tc.rules) {
				t.Fatalf("%v rules, want %v", len(passwords), len(tc.rules))
			}
			for i, rule := range tc.rules {
				f := strings.Fields(rule)
				if passwords[i].Path != f[0] || !passwords[i].Match(f[1], f[2]) {
					t.Errorf("rule %v = %v %v, want %v", i, passwords[i].Path, passwords[i].Username, rule)
				}
			}
		})
	}
}
