// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/textproto"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/internal/testenv"
)

// The server listened only on IPv4 addresses, and ended protonuke with
// -ipv4=false.
func TestSMTPServerAddress(t *testing.T) {
	addrs := make(chan [2]string, 1)
	set(t, &listen, func(network, address string) (net.Listener, error) {
		addrs <- [2]string{network, address}
		return net.Listen("tcp", "127.0.0.1:0")
	})
	start(t, smtpServer)

	if got := <-addrs; got != [2]string{"tcp", smtpPort} {
		t.Errorf("listen%q, want all addresses", got)
	}
}

// startSMTP starts the server, and makes it the target of the client.
func startSMTP(t *testing.T) *countedListener {
	t.Helper()

	port, l := startCounted(t, smtpServer)
	set(t, &smtpPort, ":"+port)
	targets(t, "127.0.0.1")

	return l
}

// The client sends mail with TLS and without it.
func TestSMTPClient(t *testing.T) {
	for _, useTLS := range []bool{true, false} {
		// each server sets TLSconfig, so the first one must end before the second
		t.Run(fmt.Sprintf("TLS_%v", useTLS), func(t *testing.T) {
			startSMTP(t)
			set(t, f_smtpTls, useTLS)
			out := logOutput(t)
			before := smtpReportMail.Load()
			start(t, smtpClient)

			waitLog(t, out, "Got email message:", "INFO smtp.go")
			polltest.Until(t, "the client sends more mail", func() bool { return smtpReportMail.Load() > before+5 })
		})
	}
}

func TestSMTPGetFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "files", "sub"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "empty"), 0700); err != nil {
		t.Fatal(err)
	}
	files := filepath.Join(dir, "files")
	for _, name := range []string{"a", "sub/b"} {
		if err := os.WriteFile(filepath.Join(files, name), []byte("text of "+filepath.Base(name)), 0600); err != nil {
			t.Fatal(err)
		}
	}

	if b, name, err := smtpGetFile(mail{}); b != nil || name != "" || err != nil {
		t.Errorf("no file: %q, %q, %v", b, name, err)
	}

	// a folder gives each of its files at some time
	seen := make(map[string]bool)
	for _, path := range []string{filepath.Join(files, "a"), files} {
		polltest.Until(t, "each file of "+path+" was chosen", func() bool {
			b, name, err := smtpGetFile(mail{File: path})
			text, _ := base64.StdEncoding.DecodeString(string(b))
			if err != nil || string(text) != "text of "+name {
				t.Fatalf("%v: %q, %q, %v", path, text, name, err)
			}
			seen[name] = true
			return seen["a"] && (path != files || seen["b"])
		})
	}

	for path, want := range map[string]string{"none": "no such file", "empty": "no files in directory"} {
		if _, _, err := smtpGetFile(mail{File: filepath.Join(dir, path)}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v: %v, want %v", path, err, want)
		}
	}
	if err := smtpSendMail(context.Background(), "127.0.0.1", mail{File: filepath.Join(dir, "none")}, "tcp"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("mail with no file: %v", err)
	}
}

// A folder that lists its files but does not let the user read them ended
// protonuke with a panic.
func TestSMTPGetFileNoAccess(t *testing.T) {
	if os.Geteuid() == 0 {
		testenv.Skipf(t, "root can read each folder")
	}

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0400); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0700) })

	if _, _, err := smtpGetFile(mail{File: dir}); !errors.Is(err, fs.ErrPermission) {
		t.Errorf("error = %v, want permission denied", err)
	}
}

// smtpScript is an SMTP server that sends fixed replies.
type smtpScript struct {
	replies map[string]string
	mu      sync.Mutex
	lines   []string
}

// startSMTPScript starts an smtpScript, and makes it the target of the client.
// replies replaces its good replies; "." is the end of a message.
func startSMTPScript(t *testing.T, replies map[string]string) *smtpScript {
	t.Helper()

	s := &smtpScript{replies: map[string]string{
		"greeting": "220 hello", "EHLO": "250 hello", "MAIL": "250 ok", "RCPT": "250 ok", "DATA": "354 go on", ".": "250 ok", "STARTTLS": "502 no",
	}}
	for command, reply := range replies {
		s.replies[command] = reply
	}
	port, _ := startCounted(t, func(ctx context.Context, _ string) {
		l, _ := listen("tcp", "")
		serveConns(ctx, l, s.serve)
	})
	set(t, &smtpPort, ":"+port)
	targets(t, "127.0.0.1")

	return s
}

func (s *smtpScript) serve(conn net.Conn) {
	fmt.Fprint(conn, s.replies["greeting"]+"\r\n")
	data := false
	for in := bufio.NewScanner(conn); in.Scan(); {
		s.mu.Lock()
		s.lines = append(s.lines, in.Text())
		s.mu.Unlock()

		command, _, _ := strings.Cut(in.Text(), " ")
		if data && command != "." {
			continue
		}
		data = command == "DATA" && strings.HasPrefix(s.replies["DATA"], "354")
		fmt.Fprint(conn, s.replies[command]+"\r\n")
	}
}

// text returns all lines that the client sent.
func (s *smtpScript) text() string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return strings.Join(s.lines, "\n") + "\n"
}

// A mail that the server refused counted as sent.
func TestSMTPSendMailRefused(t *testing.T) {
	for _, command := range []string{"greeting", "MAIL", "RCPT", "DATA", "."} {
		t.Run(command, func(t *testing.T) {
			startSMTPScript(t, map[string]string{command: "550 refused"})
			set(t, f_smtpTls, false)

			err := smtpSendMail(context.Background(), "127.0.0.1", mail{To: "a@b", From: "c@d", Msg: "hi"}, "tcp")
			var reply *textproto.Error
			if !errors.As(err, &reply) || *reply != (textproto.Error{Code: 550, Msg: "refused"}) {
				t.Errorf("error = %v, want the reply", err)
			}
		})
	}
}

// The client sends the mail also to a server with no TLS, and logs the reason.
func TestSMTPSendMail(t *testing.T) {
	s := startSMTPScript(t, nil)
	out := logOutput(t)
	file := filepath.Join(t.TempDir(), "data.bin")
	content := bytes.Repeat([]byte("0123456789"), 100)
	if err := os.WriteFile(file, content, 0600); err != nil {
		t.Fatal(err)
	}

	err := smtpSendMail(context.Background(), "127.0.0.1", mail{To: "a@b", From: "c@d", Subject: "about", Msg: "hi", File: file}, "tcp")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "could not start tls: 502 ") { // Go 1.25 quotes the text
		t.Errorf("the log has no reason:\n%v", out)
	}

	text := s.text()
	for _, want := range []string{
		"\nMAIL FROM:<c@d>\nRCPT TO:<a@b>\nDATA\nSubject: about\nMIME-Version: 1.0\n",
		"\nContent-Type: text/html\nContent-Transfer-Encoding:8bit\n\nhi\n--PROTONUKE-MIME-BOUNDARY\n",
		"attachment; filename=\"data.bin\"\n\n",
		"\n--PROTONUKE-MIME-BOUNDARY--\n.\n",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("the client does not send %q:\n%v", want, text)
		}
	}
	_, rest, _ := strings.Cut(text, "data.bin\"\n\n")
	encoded, _, _ := strings.Cut(rest, "\n--")
	if got, err := base64.StdEncoding.DecodeString(encoded); err != nil || !bytes.Equal(got, content) {
		t.Errorf("the attachment has %v bytes, %v, want the file with %v", len(got), err, len(content))
	}
}

// The client ignored -smtpuser. A user in the file of -smtpmail has priority.
func TestSMTPClientUser(t *testing.T) {
	file := filepath.Join(t.TempDir(), "mail")
	if err := os.WriteFile(file, []byte(`[{"To": "to@mail"}, {"From": "from@mail"}]`), 0600); err != nil {
		t.Fatal(err)
	}

	for _, tt := range []struct {
		file, user string
		want       string
	}{
		{"", "bob", `MAIL FROM:<[a-z0-9]{1,10}@protonuke\.org>\nRCPT TO:<bob@127\.0\.0\.1>\n`},
		{"", "", `MAIL FROM:<[a-z0-9]{1,10}@protonuke\.org>\nRCPT TO:<[a-z0-9]{1,10}@127\.0\.0\.1>\n`},
		{file, "bob", `MAIL FROM:<[a-z0-9]{1,10}@protonuke\.org>\nRCPT TO:<to@mail>\n`},
		{file, "bob", `MAIL FROM:<from@mail>\nRCPT TO:<bob@127\.0\.0\.1>\n`},
	} {
		s := startSMTPScript(t, nil)
		set(t, f_smtpUser, tt.user)
		set(t, f_smtpmail, tt.file)
		stop := start(t, smtpClient)
		polltest.UntilWithin(t, "the client sends "+tt.want, polltestLong, func() bool {
			return regexp.MustCompile(tt.want).MatchString(s.text())
		})
		stop()
	}
}

// scriptConn is a connection whose peer sent in and then closed its side.
type scriptConn struct {
	net.Conn
	in  io.Reader
	out bytes.Buffer
}

func (c *scriptConn) Read(p []byte) (int, error)  { return c.in.Read(p) }
func (c *scriptConn) Write(p []byte) (int, error) { return c.out.Write(p) }
func (c *scriptConn) Close() error                { return nil }
func (c *scriptConn) SetDeadline(time.Time) error { return nil }
func (c *scriptConn) RemoteAddr() net.Addr        { return &net.TCPAddr{} }

// smtpCodes returns the first 4 bytes of each line that the server sends.
func smtpCodes(input string) []string {
	conn := &scriptConn{in: strings.NewReader(input)}
	NewSMTPClientSession(conn).Handler()

	var codes []string
	for _, line := range strings.Split(strings.TrimSuffix(conn.out.String(), "\r\n"), "\r\n") {
		codes = append(codes, line[:4])
	}

	return codes
}

func TestSMTPSession(t *testing.T) {
	for _, tt := range []struct {
		name, input string
		want        []string // after the greeting
	}{
		{"mail", "HELO a\r\nMAIL FROM:<a>\r\nRCPT TO:<b>\r\nDATA\r\nhi\r\n.\r\nQUIT\r\nNOOP\r\n", []string{"250 ", "250 ", "250 ", "354 ", "250 ", "221 "}},
		// the server waited for the end of an empty message until its timeout
		{"empty mail", "DATA\r\n.\r\nNOOP\r\n", []string{"354 ", "250 ", "250 "}},
		{"dot line", "DATA\r\n..\r\nNOOP\r\n.\r\n", []string{"354 ", "250 "}},
		{"EHLO", "ehlo a\r\n", []string{"250-", "250-", "250-", "250 "}},
		{"other", "RSET\r\nMAIL FROM:\r\nRCPT TO:\r\nVRFY a\r\n", []string{"250 ", "250 ", "250 ", "500 "}},
		{"no line", "", nil},
	} {
		if diff := cmp.Diff(append([]string{"220 "}, tt.want...), smtpCodes(tt.input)); diff != "" {
			t.Errorf("%v: replies (-want +got):\n%s", tt.name, diff)
		}
	}
}

// A message that is longer than max_size does not end the server.
func TestSMTPSessionLongMessage(t *testing.T) {
	set(t, &max_size, 100)
	out := logOutput(t)
	smtpCodes("DATA\r\n" + strings.Repeat("x", 200) + "\r\n.\r\nQUIT\r\n")
	waitLog(t, out, "Maximum DATA size exceeded (100)")
}

// A client that starts TLS and sends no TLS gets no reply, and does not end the
// server.
func TestSMTPSessionNoTLS(t *testing.T) {
	set(t, &TLSconfig, &tls.Config{})
	out := logOutput(t)
	if got := smtpCodes("STARTTLS\r\nno TLS\r\n"); got[1] != "220 " {
		t.Errorf("replies = %v", got)
	}
	waitLog(t, out, "Could not TLS handshake:")
}

// No input stops a session from its end, and each reply has a code.
func FuzzSMTPSession(f *testing.F) {
	f.Add("EHLO a\r\nMAIL FROM:<a>\r\nRCPT TO:<b>\r\nDATA\r\nhi\r\n.\r\nQUIT\r\n")
	f.Add("data\r\n.\r\nrset\r\nnoop\n\r\nvrfy")
	f.Add("DATA\r\nx\r\n.\r\n\x00\r\n")

	old := TLSconfig
	f.Cleanup(func() { TLSconfig = old })
	TLSconfig = &tls.Config{}
	f.Fuzz(func(t *testing.T, input string) {
		for _, code := range smtpCodes(input) {
			if !regexp.MustCompile(`^[2345]\d\d[ -]$`).MatchString(code) && !strings.Contains(strings.ToUpper(input), "STARTTLS") {
				t.Errorf("reply %q", code)
			}
		}
	})
}
