// Copyright 2015-2023 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"
	"fmt"
	"time"

	"github.com/ziutek/telnet"
)

// Implementation of a specific Tripp Lite PDU.
// This should hopefully work for any Tripp Lite device with an
// up-to-date SNMPWEBCARD interface
type TrippLitePDU struct {
	//	e *expect.Expecter
	username string
	password string
	c        *telnet.Conn
}

// Timeout of each read and write: the card can be slow to answer. Tests
// shorten it.
var trippLiteLimit = time.Minute

// Create a new instance. The port should point to the device's telnet
// CLI port, which appears to usually be 5214.
func NewTrippLitePDU(host, port, username, password string) (PDU, error) {
	var tp TrippLitePDU
	conn, err := dialPDU(host, port)
	if err != nil {
		return tp, err
	}
	tp.c = conn
	tp.username = username
	tp.password = password
	return tp, err
}

// read reads until token. It also answers the telnet options of the PDU.
func (p TrippLitePDU) read(token string) error {
	p.c.SetDeadline(time.Now().Add(trippLiteLimit))
	_, err := p.c.ReadUntil(token)
	return err
}

func (p TrippLitePDU) write(line string) error {
	p.c.SetWriteDeadline(time.Now().Add(trippLiteLimit))
	_, err := p.c.Write([]byte(line + "\r\n"))
	return err
}

// Convenience function, log in.
func (p TrippLitePDU) login() error {
	// wait for login prompt
	if err := p.read("login: "); err != nil {
		return err
	}
	if err := p.write(p.username); err != nil {
		return err
	}
	if err := p.read("Password: "); err != nil {
		return err
	}
	return p.write(p.password)
}

// Convenience function, log out.
func (p TrippLitePDU) logout() error {
	// send a blank line to make sure we get a prompt
	if err := p.write(""); err != nil {
		return err
	}
	if err := p.read("$> "); err != nil {
		return err
	}
	return p.write("exit")
}

// Log in, say "loadctl <action> -o <port> --force" for every port
// the user specified, and log out.
func (p TrippLitePDU) loadctl(action string, ports map[string]string) error {
	defer p.c.Close()

	if err := p.login(); err != nil {
		return err
	}
	for _, port := range ports {
		if err := p.read("$> "); err != nil {
			return err
		}
		if err := p.write(fmt.Sprintf("loadctl %s -o %s --force", action, port)); err != nil {
			return err
		}
	}
	return p.logout()
}

func (p TrippLitePDU) On(ports map[string]string) error {
	return p.loadctl("on", ports)
}

func (p TrippLitePDU) Off(ports map[string]string) error {
	return p.loadctl("off", ports)
}

func (p TrippLitePDU) Cycle(ports map[string]string) error {
	return p.loadctl("cycle", ports)
}

// This isn't done yet because I don't want to parse that crap yet.
// Should be pretty easy really, call "loadctl status -o" and then
// look for the lines corresponding to the listed nodes. Print only
// those lines.
func (p TrippLitePDU) Status(ports map[string]string) error {
	defer p.c.Close()

	return errors.New("the status of a Tripp Lite PDU is not yet implemented")
}
