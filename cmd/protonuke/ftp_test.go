package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/textproto"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
)

// ftpClient must reach an IPv6 target: before the fix it dialed "::1:21".
func TestFTPClientIPv6Target(t *testing.T) {
	requireIPv6(t)
	targets(t, "::1")

	l, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Fatal(err)
	}
	set(t, &ftpPort, l.Addr().(*net.TCPAddr).Port)
	defer l.Close()
	accepted := make(chan struct{}, 1)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			select {
			case accepted <- struct{}{}:
			default:
			}
			c.Close()
		}
	}()

	start(t, ftpClient)

	select {
	case <-accepted:
	case <-time.After(3 * time.Second):
		t.Fatal("ftpClient never connected to IPv6 target ::1")
	}
}

// The client does all its actions.
func TestFTPClient(t *testing.T) {
	s := startFTPScript(t, nil)
	targets(t, "127.0.0.1")
	out := logOutput(t)
	before, secure := ftpReportHits.Load(), ftpTLSReportHits.Load()
	stop := start(t, ftpClient)

	waitLog(t, out,
		"Logged in as anonymous\n",
		"Current path: /tmp\n",
		"System: UNIX\n",
		"ftpimage file size: 1\n",
		"Directory listing: [a file\n]\n",
		"Retr: \n",
		"Logged out\n",
	)
	if strings.Contains(out.String(), "ERROR") {
		t.Errorf("the log has errors:\n%v", out)
	}

	stop()
	if got, want := ftpReportHits.Load()-before, uint64(s.count("")); got != want || ftpTLSReportHits.Load() != secure {
		t.Errorf("%v FTP hits and %v FTPS hits for %v commands", got, ftpTLSReportHits.Load()-secure, want)
	}
}

// The client closes its connection at the stop.
func TestFTPClientStop(t *testing.T) {
	s := startFTPScript(t, nil)
	targets(t, "127.0.0.1")
	set(t, f_mean, 200*time.Millisecond) // the stop is between two actions
	set(t, f_max, 200*time.Millisecond)
	stop := start(t, ftpClient)

	polltest.Until(t, "the client connects", func() bool { return s.l.open.Load() == 1 })
	stop()
	polltest.Until(t, "the client closes its connection", func() bool { return s.l.open.Load() == 0 })
}

// startFTPSession starts a server and returns a session of the client with it.
func startFTPSession(t *testing.T, s service, useTLS bool) *ftpSession {
	t.Helper()

	startFTPServer(t, s)
	targets(t, "127.0.0.1")

	return ftpLogin(t, useTLS)
}

// The library has a data race in its passive mode, so this test asks for no
// transfer with PASV.
func TestFTPServer(t *testing.T) {
	for name, s := range map[string]service{"ftp": ftpServer, "ftps": ftpsServer} {
		for _, useTLS := range []bool{false, true} {
			t.Run(fmt.Sprintf("%v_TLS_%v", name, useTLS), func(t *testing.T) {
				plain, secure := ftpReportHits.Load(), ftpTLSReportHits.Load()
				session := startFTPSession(t, s, useTLS)
				if useTLS {
					err := session.step()
					if want := name == "ftps"; session.tlsAuth != want || (err == nil) != want {
						t.Fatalf("TLS = %v, error %v", session.tlsAuth, err)
					}
					if err != nil {
						return
					}
				}

				if path, err := session.ftp.Pwd(); err != nil || path != "/" {
					t.Errorf("Pwd = %q, %v", path, err)
				}
				if syst, err := session.ftp.Syst(); err != nil || syst != "UNIX Type: L8" {
					t.Errorf("Syst = %q, %v", syst, err)
				}
				if size, err := session.ftp.Size("/tmp/ftpimage"); err != nil || size != len(FTPImage) {
					t.Errorf("Size = %v, %v, want %v", size, err, len(FTPImage))
				}
				session.quit()

				// The server and the client count each command, as FTP or as FTPS.
				// USER, PASS, PWD, SYST, SIZE, and QUIT, and also AUTH, PBSZ, and PROT
				commands, wantSecure := uint64(6), uint64(0)
				if useTLS {
					commands = 9
					wantSecure += commands
				}
				if name == "ftps" {
					wantSecure += commands
				}
				plain, secure = ftpReportHits.Load()-plain, ftpTLSReportHits.Load()-secure
				if plain != 2*commands-wantSecure || secure != wantSecure {
					t.Errorf("%v FTP hits and %v FTPS hits, want %v and %v", plain, secure, 2*commands-wantSecure, wantSecure)
				}
			})
		}
	}
}

// The server sends its image and its listing, and accepts all changes without
// an effect.
func TestFTPServerDriver(t *testing.T) {
	startFTPServer(t, ftpServer)
	conn, err := textproto.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(ftpPort)))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	reply := func(command string, want int) {
		t.Helper()
		if _, _, err := conn.ReadResponse(want); err != nil {
			t.Fatalf("%v: %v, want code %v", command, err, want)
		}
	}
	run := func(command string, want int) {
		t.Helper()
		conn.PrintfLine("%v", command)
		reply(command, want)
	}

	// transfer runs command in active mode and returns the data of the server.
	// The server does not read or close the connection of STOR.
	transfer := func(command string) string {
		t.Helper()

		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		data := make(chan string, 1)
		go func() {
			defer close(data)
			if c, err := l.Accept(); err == nil {
				defer c.Close()
				if !strings.HasPrefix(command, "STOR") {
					b, _ := io.ReadAll(c)
					data <- string(b)
				}
			}
		}()

		port := l.Addr().(*net.TCPAddr).Port
		run(fmt.Sprintf("PORT 127,0,0,1,%v,%v", port>>8, port&255), 200)
		run(command, 150)
		reply(command, 226)
		return <-data
	}

	reply("connect", 220)
	run("USER anonymous", 331)
	run("PASS anonymous", 230)

	if got := transfer("RETR /tmp/ftpimage"); got != string(FTPImage) {
		t.Errorf("RETR sends %v bytes, want the image with %v", len(got), len(FTPImage))
	}
	if got := transfer("LIST /tmp"); !strings.HasPrefix(got, "-rw-rw-rw-") || !strings.HasSuffix(got, " ftpFile\r\n\r\n") || !strings.Contains(got, "protonuke protonuke") {
		t.Errorf("LIST sends %q", got)
	}

	transfer("STOR /tmp/x")
	run("CWD /tmp", 250)
	run("DELE /tmp", 250)
	run("MKD /tmp", 257)
	run("RMD /tmp", 250)
	run("RNFR /tmp", 350)
	run("RNTO /x", 250)
}

// An FTP and an FTPS client in one process shared their state: one of them used
// the connection before the other one had made it.
func TestFTPClientsTogether(t *testing.T) {
	s := startFTPScript(t, nil)
	targets(t, "127.0.0.1")
	plain, secure := ftpReportHits.Load(), ftpTLSReportHits.Load()
	start(t, ftpClient)
	start(t, ftpsClient)

	polltest.UntilWithin(t, "both clients work", polltestLong, func() bool {
		return ftpReportHits.Load() > plain+20 && ftpTLSReportHits.Load() > secure+20 && s.count("AUTH") > 0
	})
}

// A server that sent no reply to one client also stopped the other client. The
// two clients took turns, because the library had one counter for all of them.
func TestFTPClientSilentServer(t *testing.T) {
	done := make(chan struct{})
	t.Cleanup(func() { <-done })
	silent := startFTPScript(t, map[string]string{"USER": "silent"})
	first := ftpConnect(t, false)
	go func() {
		defer close(done)
		defer first.close()
		first.step()
	}()
	polltest.Until(t, "the first client waits for a reply", func() bool { return silent.count("USER") == 1 })

	startFTPScript(t, nil)
	second := ftpConnect(t, false)
	t.Cleanup(second.close)
	polltest.Within(t, "the login at another server", func() { second.step() })
	if !second.auth {
		t.Error("the second client has no login")
	}
}

// All connections had the counter of the last one.
func TestFTPClientOwnHits(t *testing.T) {
	startFTPScript(t, nil)
	ftp, ftps := ftpConnect(t, false), ftpConnect(t, true)
	defer ftp.close()
	defer ftps.close()

	plain, secure := ftpReportHits.Load(), ftpTLSReportHits.Load()
	if err := ftp.step(); err != nil {
		t.Fatal(err)
	}
	if got := ftpReportHits.Load() - plain; got != 2 || ftpTLSReportHits.Load() != secure {
		t.Errorf("%v FTP hits and %v FTPS hits for the 2 commands of an FTP login", got, ftpTLSReportHits.Load()-secure)
	}
	if err := ftps.step(); err != nil {
		t.Fatal(err)
	}
	if got := ftpTLSReportHits.Load() - secure; got != 2 || ftpReportHits.Load() != plain+2 {
		t.Errorf("%v FTPS hits and %v FTP hits for the 2 commands of an FTPS login", got, ftpReportHits.Load()-plain-2)
	}
}

// The hits of an FTPS client are its commands.
func TestFTPSClientHits(t *testing.T) {
	s := startFTPScript(t, nil)
	targets(t, "127.0.0.1")
	plain, before := ftpReportHits.Load(), ftpTLSReportHits.Load()
	stop := start(t, ftpsClient)
	polltest.Until(t, "the client sends commands", func() bool { return s.count("AUTH") > 3 })
	stop()

	if got, want := ftpTLSReportHits.Load()-before, uint64(s.count("")); got != want || ftpReportHits.Load() != plain {
		t.Errorf("%v FTPS hits and %v FTP hits for %v commands", got, ftpReportHits.Load()-plain, want)
	}
}

// ftpScript is an FTP server that sends fixed replies. It replaces the reply
// "data" with a transfer, and "silent" with nothing.
type ftpScript struct {
	l        *countedListener
	replies  map[string]string // an empty reply closes the connection
	mu       sync.Mutex
	commands []string
}

// startFTPScript starts an ftpScript and makes its port the FTP port. replies
// replaces its good replies.
func startFTPScript(t *testing.T, replies map[string]string) *ftpScript {
	t.Helper()

	s := &ftpScript{replies: map[string]string{
		"AUTH": "500 no", "MLSD": "data", "PASS": "230 ok", "PASV": "data", "PWD": `257 "/tmp" ok`, "QUIT": "221 bye",
		"RETR": "data", "SIZE": "213 1", "SYST": "215 UNIX", "TYPE": "200 ok", "USER": "331 ok",
	}}
	for command, reply := range replies {
		s.replies[command] = reply
	}

	port, l := startCounted(t, func(ctx context.Context, _ string) {
		l, _ := listen("tcp", "")
		serveConns(ctx, l, s.serve)
	})
	s.l = l
	n, _ := strconv.Atoi(port)
	set(t, &ftpPort, n)

	return s
}

func (s *ftpScript) serve(conn net.Conn) {
	data, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return
	}
	defer data.Close()
	port := data.Addr().(*net.TCPAddr).Port

	fmt.Fprint(conn, "220 hello\r\n")
	for in := bufio.NewScanner(conn); in.Scan(); {
		command, _, _ := strings.Cut(in.Text(), " ")
		s.mu.Lock()
		s.commands = append(s.commands, command)
		s.mu.Unlock()

		switch reply := s.replies[command]; {
		case reply == "":
			return
		case reply == "silent":
		case reply == "data" && command == "PASV":
			fmt.Fprintf(conn, "227 ok (127,0,0,1,%v,%v)\r\n", port>>8, port&255)
		case reply == "data":
			c, err := data.Accept()
			if err != nil {
				return
			}
			fmt.Fprint(conn, "150 ok\r\n")
			fmt.Fprint(c, "a file\n")
			c.Close()
			fmt.Fprint(conn, "226 ok\r\n")
		default:
			fmt.Fprint(conn, reply+"\r\n")
		}
	}
}

// count returns how often a client sent command, or any command when it is empty.
func (s *ftpScript) count(command string) int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return len(slices.DeleteFunc(slices.Clone(s.commands), func(c string) bool { return command != "" && c != command }))
}

// A reply that the library does not expect ended protonuke with a panic.
func TestFTPClientInvalidReply(t *testing.T) {
	for command, reply := range map[string]string{
		"PASV": "227 no address",
		"PWD":  "257 no path",
		"SIZE": "213 ",
		"SYST": "215",
	} {
		t.Run(command, func(t *testing.T) {
			s := startFTPScript(t, map[string]string{command: reply})
			targets(t, "127.0.0.1")
			out := logOutput(t)
			start(t, ftpClient)

			waitLog(t, out, "invalid reply to an FTP command")
			seen := s.count(command)
			polltest.UntilWithin(t, "the client goes on", polltestLong, func() bool { return s.count(command) > seen })
		})
	}
}

// A client whose server closed the connection before the login never connected
// again.
func TestFTPClientConnectsAgain(t *testing.T) {
	s := startFTPScript(t, map[string]string{"USER": ""})
	targets(t, "127.0.0.1")
	start(t, ftpClient)

	polltest.Until(t, "the client connects again", func() bool { return s.l.accepted.Load() >= 3 })
}

// ftpConnect returns a session with the server on the FTP port.
func ftpConnect(t *testing.T, useTLS bool) *ftpSession {
	t.Helper()

	session := &ftpSession{useTLS: useTLS}
	if err := session.connect("127.0.0.1"); err != nil {
		t.Fatal(err)
	}

	return session
}

// ftpLogin returns a session that is logged in to the server on the FTP port.
func ftpLogin(t *testing.T, useTLS bool) *ftpSession {
	t.Helper()

	session := ftpConnect(t, useTLS)
	t.Cleanup(session.close)
	if err := session.step(); err != nil {
		t.Fatal(err)
	}

	return session
}

// The client logged "TLS auth ok" also when the server refused TLS, and it kept
// the connection open when the server gave no reply to QUIT.
func TestFTPClientNoTLS(t *testing.T) {
	for _, quit := range []string{"221 bye", "500 no", ""} {
		t.Run("QUIT_"+quit, func(t *testing.T) {
			s := startFTPScript(t, map[string]string{"QUIT": quit})
			session := ftpLogin(t, true)
			out := logOutput(t)

			if err := session.step(); err == nil || err.Error() != "500 no\r\n" {
				t.Errorf("error = %v, want the reply", err)
			}
			if strings.Contains(out.String(), "TLS auth ok") {
				t.Error("the log has TLS auth ok")
			}
			if session.ftp != nil || !session.useTLS || session.auth {
				t.Errorf("session after the refusal = %+v", session)
			}
			polltest.Until(t, "the client closes the connection", func() bool { return s.l.open.Load() == 0 })
		})
	}
}

func TestFTPLost(t *testing.T) {
	for _, tt := range []struct {
		err  error
		want bool
	}{
		{io.EOF, true},
		{io.ErrUnexpectedEOF, true},
		{&net.OpError{Op: "write", Err: errors.New("broken pipe")}, true},
		{errors.New("550 no such file\r\n"), false},
	} {
		if got := ftpLost(tt.err); got != tt.want {
			t.Errorf("ftpLost(%v) = %v", tt.err, got)
		}
	}
}

// A host with no IPv4 address outside of the loopback interface ended all
// servers of protonuke.
func TestPASVIP(t *testing.T) {
	addr := func(s string) net.Addr {
		ip, ipnet, err := net.ParseCIDR(s)
		if err != nil {
			t.Fatal(err)
		}
		return &net.IPNet{IP: ip, Mask: ipnet.Mask}
	}

	for _, tt := range []struct {
		addrs []net.Addr
		want  string
	}{
		{nil, "127.0.0.1"},
		{[]net.Addr{addr("127.0.0.2/8"), addr("::1/128"), addr("fd00::1/64")}, "127.0.0.1"},
		{[]net.Addr{addr("127.0.0.1/8"), addr("10.0.0.1/24"), addr("10.0.1.1/24"), addr("fe80::1/64")}, "10.0.1.1"},
	} {
		if got := pasvIP(tt.addrs); got != tt.want {
			t.Errorf("pasvIP(%v) = %v, want %v", tt.addrs, got, tt.want)
		}
	}
}

// The FTP server fails with a line in the log, and the other servers go on.
func TestFTPServerNoListener(t *testing.T) {
	set(t, &ftpHost, "192.0.2.1") // not an address of this host
	out := logOutput(t)
	ftpServer(context.Background(), "tcp")
	waitLog(t, out, "Error starting server: listen tcp 192.0.2.1:21: ")
}

// The client offers the TLS version of the user.
func TestFTPClientTLSVersion(t *testing.T) {
	startFTPServer(t, ftpsServer)
	for version, want := range map[string]bool{"tls1.0": false, "tls1.1": false, "tls1.2": true} {
		set(t, f_tlsVersion, version)
		session := ftpLogin(t, true)
		// the library has no TLS below 1.2 by default
		if err := session.step(); (err == nil) != want {
			t.Errorf("%v: error %v", version, err)
		}
		session.close()
	}
}
