// Copyright 2017-2021 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bytes"
	"fmt"
	"os/exec"
	"strings"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// Wrapper for ipmitool.
type IPMI struct {
	ip       string
	node     string
	password string
	path     string
	username string
}

func NewIPMI(ip, node, password, path, username string) IPMI {
	return IPMI{ip: ip, node: node, password: password, path: path, username: username}
}

func (i IPMI) On() error {
	out, err := i.sendCommand("chassis", "power", "on")
	log.Info("%v: %v", i.node, out)
	return err
}

func (i IPMI) Off() error {
	out, err := i.sendCommand("chassis", "power", "off")
	log.Info("%v: %v", i.node, out)
	return err
}

func (i IPMI) Cycle() error {
	out, err := i.sendCommand("chassis", "power", "cycle")
	log.Info("%v: %v", i.node, out)
	return err
}

func (i IPMI) Status() error {
	out, err := i.sendCommand("chassis", "power", "status")
	if err == nil {
		fmt.Printf("%v: %v", i.node, out)
	}
	return err
}

func (i IPMI) Temp() error {
	out, err := i.sendCommand("sdr", "type", "Temperature")
	fmt.Println(i.node, ":")
	fmt.Println(out)
	return err
}

func (i IPMI) Info() error {
	fmt.Println(i.node, ":")
	out, err := i.sendCommand("sdr", "elist", "full")
	fmt.Println(out)
	return err
}

func (i IPMI) sendCommand(c ...string) (string, error) {
	opts := append(i.args(), c...)
	return run(i.path, opts...)
}

func (i IPMI) args() []string {
	options := []string{
		"-I", "lanplus",
		"-H", i.ip,
		"-U", i.username,
		"-P", i.password,
	}
	return options
}

func run(path string, opts ...string) (string, error) {
	cmd := exec.Command(path, opts...)
	var out, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &stderr
	err := cmd.Run()
	if msg := strings.TrimSpace(stderr.String()); err != nil && msg != "" {
		err = fmt.Errorf("%w: %s", err, msg)
	}
	return out.String(), err
}
