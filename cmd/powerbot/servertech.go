// Copyright 2015-2023 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bufio"
	"bytes"
	"fmt"
	"sort"
	"strings"
	"time"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
	"github.com/ziutek/telnet"
)

var (
	prompt = "Switched CDU: "

	// Delay before the login, and the timeout of each read and write. Tests
	// shorten them.
	loginDelay  = 500 * time.Millisecond
	telnetLimit = 5 * time.Second
)

// Implementation of a specific Server Tech PDU.
// This should hopefully work for any Server Tech device with an
// up-to-date firmware interface
type ServerTechPDU struct {
	username string
	password string
	c        *telnet.Conn
}

// Create a new instance. The port should point to the device's telnet
// CLI port, which appears to usually be 5214.
func NewServerTechPDU(host, port, username, password string) (PDU, error) {
	var tp ServerTechPDU
	conn, err := dialPDU(host, port)
	if err != nil {
		return tp, err
	}
	tp.c = conn
	tp.username = username
	tp.password = password
	return tp, err
}

// Convenience function, log in.
func (p ServerTechPDU) login() error {
	// wait for login prompt
	log.Debug("Logging into PDU")
	time.Sleep(loginDelay)
	_, err := p.readTelnet("Username: ")
	if err != nil {
		return err
	}
	cmd := fmt.Sprintf("%s\r\n", p.username)
	err = p.writeTelnet(cmd, true)
	if err != nil {
		return err
	}
	_, err = p.readTelnet("Password: ")
	if err != nil {
		return err
	}
	cmd = fmt.Sprintf("%s\r\n", p.password)
	err = p.writeTelnet(cmd, false)
	if err != nil {
		return err
	}
	return nil
}

// Convenience function, log out.
func (p ServerTechPDU) logout() error {
	// send a blank line to make sure we get a prompt
	log.Debug("Logging out of PDU")
	err := p.writeTelnet("\r\n", true)
	if err != nil {
		return err
	}
	_, err = p.readTelnet(prompt)
	if err != nil {
		return err
	}
	err = p.writeTelnet("exit\r\n", true)
	if err != nil {
		return err
	}

	return p.c.Close()
}

// Log in, say "<action> <port>" for every port
// the user specified, and log out.
func (p ServerTechPDU) command(action string, ports map[string]string) error {
	if err := p.login(); err != nil {
		return err
	}
	for _, port := range ports {
		log.Debug("Attempting to %v %v", action, port)
		if _, err := p.readTelnet(prompt); err != nil {
			return err
		}
		if err := p.writeTelnet(fmt.Sprintf("%s %s\r\n", action, port), true); err != nil {
			return err
		}
	}
	return p.logout()
}

func (p ServerTechPDU) On(ports map[string]string) error {
	return p.command("on", ports)
}

func (p ServerTechPDU) Off(ports map[string]string) error {
	return p.command("off", ports)
}

func (p ServerTechPDU) Cycle(ports map[string]string) error {
	return p.command("reboot", ports)
}

func (p ServerTechPDU) Status(ports map[string]string) error {
	if err := p.login(); err != nil {
		return err
	}
	log.Debug("Attempting to get status")
	if _, err := p.readTelnet(prompt); err != nil {
		return err
	}
	if err := p.writeTelnet("status\r\n", true); err != nil {
		return err
	}
	result, err := p.readTelnet(prompt)
	if err != nil {
		return err
	}
	status, missing := parseStatus(result, ports)
	for _, s := range status {
		fmt.Println(s)
	}
	if err := p.logout(); err != nil {
		return err
	}
	if len(missing) > 0 {
		return fmt.Errorf("the PDU gave no status for %v", strings.Join(missing, ", "))
	}
	return nil
}

// parseStatus returns "<node>: <status>" for each node in ports whose outlet
// is in the reply to the status command, and the nodes without one.
func parseStatus(reply []byte, ports map[string]string) (status, missing []string) {
	outlets := make(map[string]string)
	scanner := bufio.NewScanner(bytes.NewReader(reply))
	for scanner.Scan() {
		// fields: ID, name, status, control state
		if fields := strings.Fields(scanner.Text()); len(fields) >= 3 {
			outlets[fields[0]] = fields[2]
		}
	}
	for node, outlet := range ports {
		if s, ok := outlets[outlet]; ok {
			status = append(status, fmt.Sprintf("%s: %s", node, s))
		} else {
			missing = append(missing, node)
		}
	}
	sort.Sort(ByNumber(status))
	sort.Sort(ByNumber(missing))
	return status, missing
}

func (p ServerTechPDU) readTelnet(token string) ([]byte, error) {
	dl := time.Now().Add(telnetLimit)
	// a read also answers the telnet options of the PDU
	p.c.SetDeadline(dl)
	read, err := p.c.ReadUntil(token)
	if len(read) != 0 {
		log.Debug("contents from telnet: %v", string(read))
	}
	if err != nil {
		log.Error("Read Timedout: waiting for %v", token)
		p.c.Close()
		return nil, err
	}
	return read, nil
}

func (p ServerTechPDU) writeTelnet(token string, tolog bool) error {
	if tolog {
		log.Debug("Attempting to write: %v", token)
	}
	dl := time.Now().Add(telnetLimit)
	p.c.SetWriteDeadline(dl)
	_, err := p.c.Write([]byte(token))
	if err != nil {
		log.Error("Write Timedout")
		p.c.Close()
		return err
	}
	return nil
}
