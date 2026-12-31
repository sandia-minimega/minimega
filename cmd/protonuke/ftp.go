// Copyright 2017-2021 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"io/ioutil"
	"math"
	"math/rand"
	"net"
	"strconv"
	"time"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"

	"github.com/dutchcoders/goftp"
	"github.com/goftp/server"
)

const (
	FILE_PATH   = ""
	USER        = "anonymous"
	PASS        = "anonymous"
	SERVER_NAME = "protoFTP"
)

// The FTP library opens its own listener, so tests set the address here. An
// empty ftpHost means all addresses.
var (
	ftpHost = ""
	ftpPort = 21
)

var FTPImage []byte

type FTPAuth struct{}

func (a FTPAuth) CheckPasswd(user, pass string) (bool, error) {
	return true, nil
}

// ftpHits returns the function that counts the commands of a connection.
func ftpHits(useTLS bool) func() {
	if useTLS {
		return func() { ftpTLSReportHits.Add(1) }
	}

	return func() { ftpReportHits.Add(1) }
}

// ftpSession is the connection of an FTP or FTPS client.
type ftpSession struct {
	ftp     *goftp.FTP // nil when not connected
	useTLS  bool
	auth    bool
	tlsAuth bool
}

func ftpClient(ctx context.Context, _ string) {
	(&ftpSession{}).run(ctx)
}

func ftpsClient(ctx context.Context, _ string) {
	(&ftpSession{useTLS: true}).run(ctx)
}

func (s *ftpSession) run(ctx context.Context) {
	defer s.close()

	t := NewEventTicker(*f_mean, *f_stddev, *f_min, *f_max)
	for t.Tick(ctx) {
		// Connect to a host
		if s.ftp == nil {
			h, o := randomHost()
			log.Debug("ftp host %v from %v", h, o)

			if err := s.connect(h); err != nil {
				log.Errorln(err)
				continue
			}
			log.Debug("Connected to host")
			continue
		}

		if err := s.step(); err != nil {
			log.Errorln(err)
			if ftpLost(err) {
				s.close()
			}
		}
	}
}

// connect opens the connection to host and counts its commands.
func (s *ftpSession) connect(host string) error {
	ftp, err := goftp.Connect(net.JoinHostPort(host, strconv.Itoa(ftpPort)))
	if err != nil {
		return err
	}
	ftp.HitCallback(ftpHits(s.useTLS))
	s.ftp = ftp

	return nil
}

// ftpLost reports whether err is a connection error, and not a reply of the
// server.
func ftpLost(err error) bool {
	var netErr net.Error
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.As(err, &netErr)
}

func (s *ftpSession) close() {
	if s.ftp != nil {
		s.ftp.Close()
	}
	*s = ftpSession{useTLS: s.useTLS}
}

func (s *ftpSession) step() (err error) {
	// the library does not check the length of a reply, and panics
	defer func() {
		if r := recover(); r != nil {
			s.close()
			err = fmt.Errorf("invalid reply to an FTP command: %v", r)
		}
	}()

	// Authenticate
	if !s.auth {
		if err := s.ftp.Login(USER, PASS); err != nil {
			return err
		}
		s.auth = true
		log.Debug("Logged in as %v", USER)
		return nil
	}

	// TLS Auth
	if s.useTLS && !s.tlsAuth {
		var version uint16
		if *f_tlsVersion != "" {
			switch *f_tlsVersion {
			case "tls1.0":
				version = tls.VersionTLS10
			case "tls1.1":
				version = tls.VersionTLS11
			case "tls1.2":
				version = tls.VersionTLS12
			}
		}

		tlsConfig := &tls.Config{
			InsecureSkipVerify: true,
			MinVersion:         tls.VersionSSL30,
			MaxVersion:         version,
		}

		if err := s.ftp.AuthTLS(tlsConfig); err != nil {
			s.quit()
			return err
		}
		s.tlsAuth = true
		log.Debug("TLS auth ok")
		return nil
	}

	// Random ftp actions
	switch rand.Intn(6) {
	case 0:
		// get current path
		var curpath string
		curpath, err = s.ftp.Pwd()
		log.Debug("Current path: %v", curpath)
	case 1:
		// get system type of remote host
		var syst string
		syst, err = s.ftp.Syst()
		log.Debug("System: %v", syst)
	case 2:
		// Get the filesize of the protonuke binary
		var size int
		size, err = s.ftp.Size("/tmp/ftpimage")
		log.Debug("ftpimage file size: %v", size)
	case 3:
		// get directory listing
		var files []string
		files, err = s.ftp.List("/tmp")
		log.Debug("Directory listing: %v", files)
	case 4:
		// request file transfer
		var reply string
		reply, err = s.ftp.Retr("/tmp/ftpimage", func(r io.Reader) error {
			_, err := io.Copy(ioutil.Discard, r)
			return err
		})
		log.Debug("Retr: %v", reply)
	case 5:
		// quit
		s.quit()
		log.Debug("Logged out")
	}

	return err
}

func (s *ftpSession) quit() {
	if err := s.ftp.Quit(); err != nil {
		log.Errorln(err)
		s.close()
		return
	}

	// Quit closed the connection
	s.ftp = nil
	s.close()
}

func ftpServer(ctx context.Context, _ string) {
	ftpServe(ctx, false)
}

func ftpsServer(ctx context.Context, _ string) {
	ftpServe(ctx, true)
}

func ftpServe(ctx context.Context, useTLS bool) {
	ftpMakeImage()

	var factory server.DriverFactory
	perm := server.NewSimplePerm(USER, PASS)
	factory = &FileDriverFactory{
		FILE_PATH,
		perm,
	}

	addrs, err := net.InterfaceAddrs()
	if err != nil {
		log.Errorln(err)
	}

	cert, key := generateCerts()

	opt := &server.ServerOpts{
		Factory:      factory,
		Auth:         FTPAuth{},
		Name:         SERVER_NAME,
		PublicIp:     pasvIP(addrs),
		PassivePorts: "",
		Hostname:     ftpHost,
		Port:         ftpPort,
		TLS:          useTLS,
		CertFile:     cert,
		KeyFile:      key,
		ExplicitFTPS: useTLS,
		HitFunc:      ftpHits(useTLS),
	}
	srv := server.NewServer(opt)
	srv.Factory = &stopFactory{DriverFactory: factory, ctx: ctx, srv: srv}

	// a connection makes the library call NewDriver, which stops the server.
	// Retry, since the first try can come before the server listens.
	served, end := context.WithCancel(context.Background())
	defer end()
	host := ftpHost
	if host == "" {
		host = "127.0.0.1"
	}
	self := net.JoinHostPort(host, strconv.Itoa(ftpPort))
	defer context.AfterFunc(ctx, func() {
		for ok := true; ok; ok = sleep(served, 20*time.Millisecond) {
			if conn, err := net.Dial("tcp", self); err == nil {
				conn.Close()
			}
		}
	})()
	if err := srv.ListenAndServe(); err != nil {
		log.Error("Error starting server: %v", err)
	}
}

// pasvIP returns the address for the PASV reply, which can only hold IPv4:
// the last non-loopback IPv4 address, if any.
func pasvIP(addrs []net.Addr) string {
	ip := "127.0.0.1"
	for _, addr := range addrs {
		if ipnet, ok := addr.(*net.IPNet); ok && !ipnet.IP.IsLoopback() && ipnet.IP.To4() != nil {
			ip = ipnet.IP.String()
		}
	}

	return ip
}

// stopFactory closes the listener of srv once ctx is done. It does so in
// NewDriver, on the goroutine that uses the listener: srv has no lock for it.
// Open connections stay open.
type stopFactory struct {
	server.DriverFactory
	ctx context.Context
	srv *server.Server
}

func (f *stopFactory) NewDriver() (server.Driver, error) {
	if err := f.ctx.Err(); err != nil {
		f.srv.Shutdown()
		return nil, err
	}

	return f.DriverFactory.NewDriver()
}

func ftpMakeImage() {
	s := rand.NewSource(time.Now().UnixNano())
	r := rand.New(s)

	pixelcount := f_ftpFileSize / 4
	side := int(math.Sqrt(float64(pixelcount)))
	log.Debug("Image served will be %v by %v", side, side)

	m := image.NewRGBA(image.Rect(0, 0, side, side))
	for i := 0; i < len(m.Pix); i++ {
		m.Pix[i] = uint8(r.Int())
	}

	buf := new(bytes.Buffer)
	png.Encode(buf, m)
	FTPImage = buf.Bytes()
}
