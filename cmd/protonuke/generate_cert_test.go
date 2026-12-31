// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"crypto/tls"
	"os"
	"testing"
	"time"
)

// newCert makes a certificate in a temporary folder of the test and returns it with
// the names of its files.
func newCert(t *testing.T) (cert tls.Certificate, certFile, keyFile string) {
	t.Helper()

	t.Setenv("TMPDIR", t.TempDir())
	certFile, keyFile = generateCerts()
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		t.Fatal(err)
	}

	return cert, certFile, keyFile
}

// The servers use the certificate of the user.
func TestServersUserCert(t *testing.T) {
	cert, certFile, keyFile := newCert(t)
	set(t, f_httpTLSCert, certFile)
	set(t, f_httpTLSKey, keyFile)

	port, stop := startServer(t, httpTLSServer)
	conn, err := tls.Dial("tcp", "127.0.0.1:"+port, &tls.Config{InsecureSkipVerify: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := conn.ConnectionState().PeerCertificates[0]; !got.Equal(cert.Leaf) {
		t.Error("the HTTPS server does not use the certificate")
	}
	conn.Close()
	stop()

	stop = startFTPServer(t, ftpsServer)
	session := ftpLogin(t, true)
	if err := session.step(); err != nil {
		t.Error(err)
	}
	session.quit()
	stop()
}

// A client that knows the certificate accepts it for the name of the host.
func TestGenerateCerts(t *testing.T) {
	cert, _, _ := newCert(t)
	host, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}

	leaf := cert.Leaf
	if err := leaf.VerifyHostname(host); err != nil {
		t.Error(err)
	}
	if err := leaf.CheckSignature(leaf.SignatureAlgorithm, leaf.RawTBSCertificate, leaf.Signature); err != nil {
		t.Error(err)
	}
	if now := time.Now(); now.Before(leaf.NotBefore) || leaf.NotAfter.Before(now.Add(360*24*time.Hour)) {
		t.Errorf("valid from %v to %v", leaf.NotBefore, leaf.NotAfter)
	}
}
