// Copyright 2015-2023 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"math/rand"
	"net"
	"slices"
	"strings"
	"sync"
	"time"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/terminal"
)

var id_rsa = `-----BEGIN RSA PRIVATE KEY-----
MIIEogIBAAKCAQEAu+Yi5/0cK8PrCfoWlabrxgeUP7BRECb/bEh6c70X4HZ/CojX
JVCigyvrzlXc0oR42+lSxpRfMdcuAfK2hTCm7U6eLRa0BuniwirtJnomQU6raauN
Zil3a3SK8R+Eh/N5BUytMq1khTneo1lNbjzxvNTG/79wBcDUdhYqraCT1xnxFDLN
d9Vdn1H8cA8qGYKqOXyCu2j2OLTM5A8g68wRBcnn/HAszNVNTuJDYz932IBkiQc6
M5NtgBkTsG/Wlc9okEZ/BfsoO1UANhGdDTQVUzjvw5zqA4isWzwXJykuW5KFSxN2
+JVC2Dx5kuhnkSdtlI7/2hNm8TiSrLRXoQyQAwIDAQABAoIBAGQeM+s4ypHnSo1+
XBpRXr+dujhVUlww61hfJiAVWWuYuAh88WZImM8b0AGZbpgdTeifYiO9WxvLdBBF
q0s8qTU49r8/oZ0tck3TYZlm7ItPx7X+WtFctuzipEXmbU+jQ5C3UnH2QeFa/G49
Xyyl/IiJN599+cqW/J4PIZ5yOVQa7Cwbhma6v13oxAOIAZ8GFTQAYSwtLby718zm
g68NfslpADDcb7kyG8hsjEnOiycEtOxvDaYQ9+u94aBne3Y5J0CY+cMlhHzFXon1
rLrPVq+qc8HAjlfLqtzwzzf8d8VHwV6Krgtg6oZg/Bgj50qhX6/NCXvdShRzfd/f
yMm5+IECgYEA67vd27qCVabkTkjhfP5gmQ3SkGMaor276fZSODAqPiksC/TRFUqf
/oNX9yaukHnW0UwGewbxsLouual6MM6b665yGMzq2AhSu1Ol33Y7DBrBH4md9iOD
dOZvzr0ejgjOwOtzzWRbnihjvJG+VDUyU6ngA+Lac7p7WbQ8JxpCCQkCgYEAzA1/
rjgCHEIH+E/K0ON6XEinYwidbb2kz2SwaajqJyXAr1N6fbD/BYZVL77cpB41ey8h
/DCSRNyC20z6QKBmlsq4dyRdu1U+8iL2OAs+HOAEmltGy9DQ0vy3yLsgCOFmpLdF
9Jq+JTDJ4dPURvsBwJYx/sYzkclCsGmeimxhD6sCgYBbMZU1MKTFD8gYhNc+bIXg
D9naY4xlUrMEYncSJ4ff/jt88JuF+hWE9zircvprB8dTtm53X4tWS+BRkL+la/gj
p5uZ/oQHSMkAkO6FUQ6ssxjs42cJVlm/enncZ4sPdVbOiQeGeIF84LEcvOD9YIr0
lK4FstfBl22qmTAADIdpSQKBgGwkl0+Q9WVehXTPbRDKDnZMNxIgZbbcdDVKCsjk
sbwvoPAKkPd+T5nw+MLGJ49/Rx7S+vL6FvsR1vQ81sBbgiNWqu7Rwi9fXW3co5tO
MgwBmc7ooxuvvoyjTQ/ARJkQRGL1ksixHib9tXDO4EkCDIqxzytUhc402Pg/8bsw
9zvjAoGASKRVGhZu9ccGLiCmJdv5Vmzryap27I7IqdQc7b9VZBwaND0mMpQn1iiq
Oh65gWn5H1NDyAVnzcu1j3QDVGnh7LxxY73e2lRNBK4XzYYLx0F7TQxr7UM1xesb
Ju2wJ6nHR3zeAxwqnmhl3VPKTHjIQu0GkQ83Z9NcnYZsLSYnuz8=
-----END RSA PRIVATE KEY-----
`

type sshConn struct {
	Config    *ssh.ClientConfig
	Client    *ssh.Client
	Session   *ssh.Session
	Host      string
	Stdin     io.Writer
	StdoutBuf lockedBuffer

	conn net.Conn
	stop func() bool // ends the wait for the context, which closes conn
}

func (sc *sshConn) close() {
	sc.stop()
	sc.conn.Close()
}

// maxOutput is the size of lockedBuffer. The echo of the longest line that
// the client types is under 1 KB.
const maxOutput = 64 << 10

// lockedBuffer keeps the last maxOutput bytes of a session's output, which a
// library goroutine writes.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	n, err := b.buf.Write(p)
	if b.buf.Len() > maxOutput {
		b.buf.Next(b.buf.Len() - maxOutput)
	}

	return n, err
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

func (b *lockedBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.buf.Reset()
}

var (
	sshConns []*sshConn
	PORT     = ":22"
)

// ssh client events include connecting, disconnecting, or typing in an
// existing session.  it's not very representative to constantly connect and
// disconnect, so the event pump will randomly choose to issue the listed
// events with weights. 10% chance to connect/disconnect (100% to connect if no
// connections exist), and 90% chance to issue commands on existing
// connections.
func sshClient(ctx context.Context, protocol string) {
	log.Debugln("sshClient")

	defer func() {
		for len(sshConns) > 0 {
			sshClientDisconnect(0)
		}
	}()

	t := NewEventTicker(*f_mean, *f_stddev, *f_min, *f_max)
	for t.Tick(ctx) {
		// special case - if we have no connections, make a connection
		if len(sshConns) == 0 {
			h, o := randomHost()
			log.Debug("ssh host %v from %v", h, o)
			sshClientConnect(ctx, h, protocol)
		} else {
			s := rand.NewSource(time.Now().UnixNano())
			r := rand.New(s)
			switch r.Intn(10) {
			case 0: // new connection
				h, o := randomHost()
				// make sure we're not already connected
				if slices.ContainsFunc(sshConns, func(c *sshConn) bool { return c.Host == h }) {
					log.Debugln("ssh: already connected")
					continue
				}
				log.Debug("ssh host %v from %v", h, o)
				sshClientConnect(ctx, h, protocol)
			case 1: // disconnect
				i := r.Intn(len(sshConns))
				log.Debug("ssh disconnect on %v", sshConns[i].Host)
				sshClientDisconnect(i)
			default: // event on one of the existing connections
				i := r.Intn(len(sshConns))
				log.Debug("ssh activity on %v", sshConns[i].Host)
				sshClientActivity(ctx, i)
			}
		}
	}
}

func sshClientConnect(ctx context.Context, host string, protocol string) {
	sc := &sshConn{}
	sc.Config = &ssh.ClientConfig{
		User: "protonuke",
		Auth: []ssh.AuthMethod{
			ssh.Password("password"),
		},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
	}

	// url notation requires leading and trailing [] on ipv6 addresses
	dHost := host
	if isIPv6(dHost) {
		dHost = "[" + dHost + "]"
	}

	var err error
	sc.conn, err = dialer.DialContext(ctx, protocol, dHost+PORT)
	if err != nil {
		if ctx.Err() == nil {
			log.Errorln(err)
		}
		return
	}
	sc.stop = context.AfterFunc(ctx, func() { sc.conn.Close() })
	sc.conn.SetDeadline(time.Now().Add(idleTimeout))

	c, chans, reqs, err := ssh.NewClientConn(sc.conn, dHost+PORT, sc.Config)
	if err != nil {
		sc.close()
		if ctx.Err() == nil {
			log.Errorln(err)
		}
		return
	}
	sc.Client = ssh.NewClient(c, chans, reqs)

	if err := sc.shell(); err != nil {
		sc.close()
		if ctx.Err() == nil {
			log.Errorln(err)
		}
		return
	}

	sc.conn.SetDeadline(time.Time{})
	sc.Host = host

	sshConns = append(sshConns, sc)
}

func (sc *sshConn) shell() (err error) {
	sc.Session, err = sc.Client.NewSession()
	if err != nil {
		return err
	}

	sc.Session.Stdout = &sc.StdoutBuf
	sc.Stdin, err = sc.Session.StdinPipe()
	if err != nil {
		return err
	}

	return sc.Session.Shell()
}

func sshClientDisconnect(index int) {
	sshConns[index].Session.Close()
	sshConns[index].close()
	sshConns = append(sshConns[:index], sshConns[index+1:]...)
}

func sshClientActivity(ctx context.Context, index int) {
	sc := sshConns[index]

	s := rand.NewSource(time.Now().UnixNano())
	r := rand.New(s)

	// generate a random byte slice
	l := r.Intn(128)
	b := make([]byte, l)
	for i, _ := range b {
		b[i] = byte(r.Int())
	}

	data := base64.StdEncoding.EncodeToString(b)
	log.Debug("ssh activity to %v with %v", sc.Host, data)

	start := time.Now().UnixNano()

	// a write blocks if the server does not read
	sc.conn.SetDeadline(time.Now().Add(idleTimeout))
	defer sc.conn.SetDeadline(time.Time{})

	if _, err := sc.Stdin.Write([]byte(data + "\r\n")); err != nil {
		if ctx.Err() == nil {
			log.Errorln(err)
		}
		sshClientDisconnect(index)
		return
	}
	sshReportBytes.Add(uint64(len(data)))

	for i := 0; i < 100 && !sshEchoed(sc.StdoutBuf.String(), data); i++ {
		if !sleep(ctx, 10*time.Millisecond) {
			break
		}
	}

	stop := time.Now().UnixNano()
	log.Info("ssh %v %vns", sc.Host, uint64(stop-start))

	log.Debugln("ssh: ", sc.StdoutBuf.String())

	sc.StdoutBuf.Reset()
}

var sshNewlines = strings.NewReplacer("\r", "", "\n", "")

// sshEchoed reports whether out ends with the typed data, the reply, and the
// prompt. It ignores line endings: the terminal wraps long lines.
func sshEchoed(out, data string) bool {
	return strings.HasSuffix(sshNewlines.Replace(out), data+data+"> ")
}

func sshServer(ctx context.Context, p string) {
	log.Debugln("sshServer")

	config := &ssh.ServerConfig{
		PasswordCallback: func(conn ssh.ConnMetadata, password []byte) (*ssh.Permissions, error) {
			if conn.User() == "protonuke" && string(password) == "password" {
				return &ssh.Permissions{}, nil
			}

			return nil, errors.New("invalid user/password")
		},
	}

	private, err := ssh.ParsePrivateKey([]byte(id_rsa))
	if err != nil {
		log.Fatalln(err)
	}

	config.AddHostKey(private)

	// Once a ServerConfig has been configured, connections can be accepted.
	listener, err := listen(p, PORT)
	if err != nil {
		log.Fatalln(err)
	}

	serveConns(ctx, listener, func(conn net.Conn) {
		// Before use, a handshake must be performed on the incoming net.Conn.
		conn.SetDeadline(time.Now().Add(idleTimeout))
		_, chans, reqs, err := ssh.NewServerConn(conn, config)
		if err != nil {
			if ctx.Err() == nil {
				log.Errorln(err)
			}
			return
		}

		conn.SetDeadline(time.Time{})

		// The incoming Request channel must be serviced.
		go ssh.DiscardRequests(reqs)

		sshHandleChannels(conn, chans)
	})
}

func sshHandleChannels(conn net.Conn, chans <-chan ssh.NewChannel) {
	// Service the incoming Channel channel.
	for newChannel := range chans {
		go sshHandleChannel(conn, newChannel)
	}
}

func sshHandleChannel(conn net.Conn, newChannel ssh.NewChannel) {
	// Channels have a type, depending on the application level protocol
	// intended. In the case of a shell, the type is "session" and ServerShell
	// may be used to present a simple terminal interface.
	if newChannel.ChannelType() != "session" {
		newChannel.Reject(ssh.UnknownChannelType, "unknown channel type")
		return
	}
	channel, requests, err := newChannel.Accept()
	if err != nil {
		log.Errorln(err)
		return
	}

	// Sessions have out-of-band requests such as "shell", "pty-req" and "env".
	// Here we handle only the "shell" request.
	go func(in <-chan *ssh.Request) {
		for req := range in {
			ok := false
			switch req.Type {
			case "shell":
				ok = true
				if len(req.Payload) > 0 {
					// We don't accept any commands, only the default shell.
					ok = false
				}
			case "pty-req":
				ok = true
			}
			req.Reply(ok, nil)
		}
	}(requests)

	term := terminal.NewTerminal(channel, "> ")

	go func() {
		defer channel.Close()

		for {
			line, err := term.ReadLine()
			start := time.Now().UnixNano()
			if err != nil {
				if err != io.EOF {
					log.Errorln(err)
				}
				return
			}
			sshReportBytes.Add(uint64(len(line)))
			// just echo the message
			log.Debugln("ssh received: ", line)
			term.Write([]byte(line))
			term.Write([]byte{'\r', '\n'})

			stop := time.Now().UnixNano()
			log.Info("ssh %v %vns", conn.RemoteAddr(), uint64(stop-start))
		}
	}()
}
