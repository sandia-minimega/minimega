// Copyright (2012) Sandia Corporation.
// Under the terms of Contract DE-AC04-94AL85000 with Sandia Corporation,
// the U.S. Government retains certain rights in this software.

package main

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"io/ioutil"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

type dnsmasqServer struct {
	Addr            string
	MinRange        string
	MaxRange        string
	Path            string
	Hostdir         string
	DHCPdir         string
	DHCPoptsdir     string
	DHCPhosts       map[string]string // map MAC to IP address
	Hostnames       map[string]string // map IP to hostname
	DHCPopts        []string          // DHCP options
	UpstreamServers []string          // upstream DNS servers to use

	proc *os.Process // dnsmasq child process that minimega started
}

var (
	dnsmasqServers map[int]*dnsmasqServer
	dnsmasqID      = NewCounter()

	// dnsmasqLock guards dnsmasqServers: held by the CLI handlers and by the
	// waiter goroutines that remove exited servers.
	dnsmasqLock sync.Mutex

	// dnsmasqSignal sends a signal to a dnsmasq process. Tests replace it.
	dnsmasqSignal = func(p *os.Process, s os.Signal) error { return p.Signal(s) }

	// dnsmasqStartTimeout is how long a start waits for the PID file, which
	// dnsmasq writes once it has read its options and opened its sockets.
	dnsmasqStartTimeout = time.Second
)

var dnsmasqCLIHandlers = []minicli.Handler{
	{ // dnsmasq
		HelpShort: "start a dhcp/dns server on a specified ip",
		HelpLong: `
Start a dhcp/dns server on a specified IP with a specified range. For example,
to start a DHCP server on IP 10.0.0.1 serving the range 10.0.0.2 -
10.0.254.254:

	dnsmasq start 10.0.0.1 10.0.0.2 10.0.254.254

To start only a from a config file:

	dnsmasq start /path/to/config

To list running dnsmasq servers, invoke dnsmasq with no arguments. To kill a
running dnsmasq server, specify its ID from the list of running servers. For
example, to kill dnsmasq server 2:

	dnsmasq kill 2

To kill all running dnsmasq servers, pass all as the ID:

	dnsmasq kill all

dnsmasq will provide DNS service from the host, as well as from /etc/hosts. You
can specify an additional config file for dnsmasq by providing a file as an
additional argument.

	dnsmasq start 10.0.0.1 10.0.0.2 10.0.254.254 /tmp/dnsmasq-extra.conf

NOTE: If specifying an additional config file, you must provide the full path
to the file.`,
		Patterns: []string{
			"dnsmasq",
			"dnsmasq start <listen address> <low dhcp range> <high dhcp range> [config]",
			"dnsmasq start <config>",
			"dnsmasq kill <id or all>",
		},
		Call: wrapSimpleCLI(cliDnsmasq),
	},
	{
		HelpShort: "configure dhcp/dns options",
		HelpLong: `
Configuration options for running dnsmasq instances. Define a static IP
allocation, specify a hostname->IP mapping for DNS, configure upstream DNS
servers (useful when forwarding/NAT is enabled), or set DHCP options.

To list all existing static IP allocations on the first running dnsmasq
server, do the following:

	dnsmasq configure 0 ip

To set up a static IP allocation for a VM with the MAC address
00:11:22:33:44:55:

	dnsmasq configure 0 ip 00:11:22:33:44:55 172.17.0.50

When you change static IP allocations or DHCP options, minimega sends SIGHUP to
dnsmasq. dnsmasq then reads its DHCP files again and drops the old entries.

To see DNS entries:

	dnsmasq configure 0 dns

To add a DNS entry:

	dnsmasq configure 0 dns 172.17.0.50 example.com

To see upstream DNS servers:

	dnsmasq configure 0 upstream

To add an upstream DNS server:

	dnsmasq configure 0 upstream server 1.1.1.1

To see a list of all DHCP options:

	dnsmasq configure 0 options

To add a DHCP option:

	dnsmasq configure 0 options option:dns-server,172.17.0.254
`,
		Patterns: []string{
			"dnsmasq configure <ID> <ip,>",
			"dnsmasq configure <ID> <ip,> <mac address> <ip>",
			"dnsmasq configure <ID> <dns,>",
			"dnsmasq configure <ID> <dns,> <ip> <hostname>",
			"dnsmasq configure <ID> <dns,> <upstream,>",
			"dnsmasq configure <ID> <dns,> <upstream,> server <ip>",
			"dnsmasq configure <ID> <options,>",
			"dnsmasq configure <ID> <options,> <optionstring>",
		},
		Call: wrapSimpleCLI(cliDnsmasqConfigure),
	},
}

func init() {
	dnsmasqServers = make(map[int]*dnsmasqServer)
}

func dnsmasqUpstreamInfo(c *minicli.Command, resp *minicli.Response) {
	// print info about upstream servers
	resp.Header = []string{"id", "upstream server"}
	resp.Tabular = [][]string{}

	if c.StringArgs["ID"] == Wildcard {
		for id, v := range dnsmasqServers {
			for _, upstream := range v.UpstreamServers {
				resp.Tabular = append(resp.Tabular, []string{strconv.Itoa(id), upstream})
			}
		}
	} else {
		// cliDnsmasqConfigure checked the ID
		id, _ := strconv.Atoi(c.StringArgs["ID"])
		for _, upstream := range dnsmasqServers[id].UpstreamServers {
			resp.Tabular = append(resp.Tabular, []string{strconv.Itoa(id), upstream})
		}
	}
}

func dnsmasqHostInfo(c *minicli.Command, resp *minicli.Response) {
	// print info about the mapping
	resp.Header = []string{"id", "mac", "ip"}
	resp.Tabular = [][]string{}
	if c.StringArgs["ID"] == Wildcard {
		for id, v := range dnsmasqServers {
			for mac, ip := range v.DHCPhosts {
				resp.Tabular = append(resp.Tabular, []string{strconv.Itoa(id), mac, ip})
			}
		}
	} else {
		// cliDnsmasqConfigure checked the ID
		id, _ := strconv.Atoi(c.StringArgs["ID"])
		for mac, ip := range dnsmasqServers[id].DHCPhosts {
			resp.Tabular = append(resp.Tabular, []string{strconv.Itoa(id), mac, ip})
		}
	}
}

func dnsmasqDNSInfo(c *minicli.Command, resp *minicli.Response) {
	// print info
	resp.Header = []string{"id", "ip", "hostname"}
	resp.Tabular = [][]string{}
	if c.StringArgs["ID"] == Wildcard {
		for id, v := range dnsmasqServers {
			for ip, host := range v.Hostnames {
				resp.Tabular = append(resp.Tabular, []string{strconv.Itoa(id), ip, host})
			}
		}
	} else {
		// cliDnsmasqConfigure checked the ID
		id, _ := strconv.Atoi(c.StringArgs["ID"])
		for ip, host := range dnsmasqServers[id].Hostnames {
			resp.Tabular = append(resp.Tabular, []string{strconv.Itoa(id), ip, host})
		}
	}
}

func dnsmasqDHCPOptionInfo(c *minicli.Command, resp *minicli.Response) {
	resp.Header = []string{"id", "option"}
	resp.Tabular = [][]string{}
	if c.StringArgs["ID"] == Wildcard {
		for id, v := range dnsmasqServers {
			for _, ent := range v.DHCPopts {
				resp.Tabular = append(resp.Tabular, []string{strconv.Itoa(id), ent})
			}
		}
	} else {
		// cliDnsmasqConfigure checked the ID
		id, _ := strconv.Atoi(c.StringArgs["ID"])
		for _, ent := range dnsmasqServers[id].DHCPopts {
			resp.Tabular = append(resp.Tabular, []string{strconv.Itoa(id), ent})
		}
	}
}

func (d *dnsmasqServer) writeUpstreamServersFile() error {
	// Generate the new file contents
	var upstreamfile string
	for _, upstream := range d.UpstreamServers {
		upstreamfile = upstreamfile + fmt.Sprintf("nameserver %s\n", upstream)
	}

	// ioutil.WriteFile to save it
	return ioutil.WriteFile(filepath.Join(d.Path, "resolv.conf"), []byte(upstreamfile), 0644)
}

func (d *dnsmasqServer) writeHostFile() error {
	// Generate the new file contents
	var hostsfile string
	for ip, host := range d.Hostnames {
		hostsfile = hostsfile + fmt.Sprintf("%s	%s\n", ip, host)
	}

	// ioutil.WriteFile to save it
	return ioutil.WriteFile(filepath.Join(d.Hostdir, "hosts"), []byte(hostsfile), 0755)
}

// addUpstreamServer adds an upstream DNS server, unless the write fails.
func (d *dnsmasqServer) addUpstreamServer(ip string) error {
	old := d.UpstreamServers
	d.UpstreamServers = append(d.UpstreamServers, ip)

	err := d.writeUpstreamServersFile()
	if err != nil {
		d.UpstreamServers = old
	}

	return err
}

// addHostname sets the hostname of an IP, unless the write fails.
func (d *dnsmasqServer) addHostname(ip, hostname string) error {
	old, ok := d.Hostnames[ip]
	d.Hostnames[ip] = hostname

	err := d.writeHostFile()
	if err != nil {
		if ok {
			d.Hostnames[ip] = old
		} else {
			delete(d.Hostnames, ip)
		}
	}

	return err
}

func (d *dnsmasqServer) writeDHCPhosts() {
	// Generate the contents
	var contents string
	for mac, ip := range d.DHCPhosts {
		contents = contents + fmt.Sprintf("%s,%s\n", mac, ip)
	}

	if err := ioutil.WriteFile(filepath.Join(d.DHCPdir, "dhcp"), []byte(contents), 0755); err != nil {
		log.Error("write dnsmasq dhcp hosts: %v", err)
		return
	}

	d.reload()
}

func (d *dnsmasqServer) writeDHCPopts() {
	// Generate the contents
	var contents string
	for _, opt := range d.DHCPopts {
		contents = contents + fmt.Sprintf("%s\n", opt)
	}

	if err := ioutil.WriteFile(filepath.Join(d.DHCPoptsdir, "dhcp-options"), []byte(contents), 0755); err != nil {
		log.Error("write dnsmasq dhcp options: %v", err)
		return
	}

	d.reload()
}

func cliDnsmasqConfigure(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	dnsmasqLock.Lock()
	defer dnsmasqLock.Unlock()

	argID := c.StringArgs["ID"]
	id, err := strconv.Atoi(argID)
	if argID != Wildcard && err != nil {
		return errors.New("invalid dnsmasq ID")
	} else if err == nil {
		// Make sure we have a dnsmasq instance with that ID
		if _, ok := dnsmasqServers[id]; !ok {
			return errors.New("invalid dnsmasq ID")
		}
	}

	if c.BoolArgs["ip"] {
		mac := c.StringArgs["mac"]
		ip := c.StringArgs["ip"]

		// They either want info, or they want to configure an IP
		if mac != "" && ip != "" {
			// Configure a mac->ip mapping
			if argID == Wildcard {
				for _, v := range dnsmasqServers {
					v.DHCPhosts[mac] = ip
					v.writeDHCPhosts()
				}
			} else {
				dnsmasqServers[id].DHCPhosts[mac] = ip
				dnsmasqServers[id].writeDHCPhosts()
			}
		} else {
			dnsmasqHostInfo(c, resp)
		}

		return nil
	} else if c.BoolArgs["dns"] {
		if c.BoolArgs["upstream"] {
			ip := c.StringArgs["ip"]

			if ip == "" {
				dnsmasqUpstreamInfo(c, resp)
			} else {
				if argID == Wildcard {
					var errs []error
					for _, v := range dnsmasqServers {
						errs = append(errs, v.addUpstreamServer(ip))
					}

					return makeErrSlice(errs)
				} else {
					return dnsmasqServers[id].addUpstreamServer(ip)
				}
			}

			return nil
		}

		hostname := c.StringArgs["hostname"]
		ip := c.StringArgs["ip"]

		if hostname != "" && ip != "" {
			// Configure an ip->hostname mapping
			if argID == Wildcard {
				var errs []error
				for _, v := range dnsmasqServers {
					errs = append(errs, v.addHostname(ip, hostname))
				}

				return makeErrSlice(errs)
			} else {
				return dnsmasqServers[id].addHostname(ip, hostname)
			}
		} else {
			dnsmasqDNSInfo(c, resp)
		}

		return nil
	} else if c.BoolArgs["options"] {
		optionstring := c.StringArgs["optionstring"]

		if optionstring != "" {
			if argID == Wildcard {
				for _, v := range dnsmasqServers {
					v.DHCPopts = append(v.DHCPopts, optionstring)
					v.writeDHCPopts()
				}
			} else {
				dnsmasqServers[id].DHCPopts = append(dnsmasqServers[id].DHCPopts, optionstring)
				dnsmasqServers[id].writeDHCPopts()
			}
		} else {
			dnsmasqDHCPOptionInfo(c, resp)
		}

		return nil
	}

	return unreachable()
}

func cliDnsmasq(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	dnsmasqLock.Lock()
	defer dnsmasqLock.Unlock()

	if c.StringArgs["id"] == Wildcard {
		// Must be "kill all"
		return dnsmasqKillAll()
	} else if c.StringArgs["id"] != "" {
		// Must be "kill <id>"
		id, err := strconv.Atoi(c.StringArgs["id"])
		if err != nil {
			return err
		}

		return dnsmasqKill(id)
	} else if c.StringArgs["listen"] != "" || c.StringArgs["config"] != "" {
		// Must be "start"
		// We don't need to differentiate between the two start commands
		// because dnsmasqStart expects the zero string value when values
		// are not specified.
		return dnsmasqStart(
			c.StringArgs["listen"],
			c.StringArgs["low"],
			c.StringArgs["high"],
			c.StringArgs["config"])
	}

	// Must be "list"
	resp.Header = []string{"id", "address", "min", "max", "path", "pid"}
	resp.Tabular = [][]string{}
	for id, s := range dnsmasqServers {
		pid := dnsmasqPID(id)
		resp.Tabular = append(resp.Tabular, []string{
			strconv.Itoa(id),
			s.Addr,
			s.MinRange,
			s.MaxRange,
			s.Path,
			strconv.Itoa(pid)})
	}

	return nil
}

func dnsmasqKillAll() error {
	errs := []error{}

	for c, _ := range dnsmasqServers {
		errs = append(errs, dnsmasqKill(c))
	}

	return makeErrSlice(errs)
}

func dnsmasqKill(id int) error {
	d, ok := dnsmasqServers[id]
	if !ok {
		return fmt.Errorf("invalid id")
	}

	log.Infoln("killing dnsmasq server:", d.proc.Pid)

	// os.Process sends nothing once Wait has reaped the child, whose PID the OS
	// can reuse
	if err := d.proc.Signal(syscall.SIGTERM); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return err
	}

	return nil
}

func dnsmasqStart(ip, min, max, config string) (err error) {
	path, err := dnsmasqPath()
	defer func() {
		if err != nil {
			os.RemoveAll(path)
		}
	}()
	if err != nil {
		return err
	}

	d := &dnsmasqServer{
		Addr:     ip,
		MinRange: min,
		MaxRange: max,
		Path:     path,
	}

	d.DHCPhosts = make(map[string]string)
	d.Hostnames = make(map[string]string)
	d.DHCPopts = []string{}

	d.Hostdir = filepath.Join(path, "hostdir")
	d.DHCPdir = filepath.Join(path, "dhcpdir")
	d.DHCPoptsdir = filepath.Join(path, "dhcpoptsdir")

	if err := os.MkdirAll(d.Hostdir, 0755); err != nil {
		return err
	}

	if err := os.MkdirAll(d.DHCPdir, 0755); err != nil {
		return err
	}

	if err := os.MkdirAll(d.DHCPoptsdir, 0755); err != nil {
		return err
	}

	p, err := process("dnsmasq")
	if err != nil {
		return err
	}

	var sOut bytes.Buffer
	var sErr bytes.Buffer

	cmd := &exec.Cmd{
		Path: p,
		Args: []string{
			p,
			"--keep-in-foreground",
			"--user=root",
			fmt.Sprintf("--dhcp-hostsdir=%v", d.DHCPdir),
			fmt.Sprintf("--dhcp-optsdir=%v", d.DHCPoptsdir),
			fmt.Sprintf("--hostsdir=%v", d.Hostdir),
			fmt.Sprintf("--pid-file=%v/dnsmasq.pid", d.Path),
			fmt.Sprintf("--resolv-file=%v/resolv.conf", d.Path),
		},
		Env:    nil,
		Dir:    "",
		Stdout: &sOut,
		Stderr: &sErr,
	}

	if ip != "" {
		cmd.Args = append(cmd.Args, "--except-interface")
		cmd.Args = append(cmd.Args, "lo")
		cmd.Args = append(cmd.Args, "--listen-address")
		cmd.Args = append(cmd.Args, ip)
		cmd.Args = append(cmd.Args, "--bind-interfaces")
		cmd.Args = append(cmd.Args, "--dhcp-range")
		cmd.Args = append(cmd.Args, fmt.Sprintf("%v,%v", min, max))
		cmd.Args = append(cmd.Args, fmt.Sprintf("--dhcp-leasefile=%v/dnsmasq.leases", d.Path))
		cmd.Args = append(cmd.Args, "--dhcp-lease-max=4294967295")
	}

	if config != "" {
		cmd.Args = append(cmd.Args, fmt.Sprintf("--conf-file=%v", config))
	}

	log.Debug("starting dnsmasq server with command: %v", cmd)

	if err := cmd.Start(); err != nil {
		return err
	}

	// --keep-in-foreground stops dnsmasq from forking, so this child process
	// is also the process that writes the PID file.
	d.proc = cmd.Process

	id := dnsmasqID.Next()
	dnsmasqServers[id] = d

	exited := make(chan struct{})

	// wait on the server to finish or be killed
	go func() {
		if err := cmd.Wait(); err != nil {
			log.Error("dnsmasq: %v %v", err, sErr.String())
		}
		close(exited)

		// remove it from the list of dnsmasq servers
		dnsmasqLock.Lock()
		delete(dnsmasqServers, id)
		dnsmasqLock.Unlock()

		// and clean up the directory
		if err := os.RemoveAll(d.Path); err != nil {
			log.Error("removing dnsmasq directory: %v", err)
		}

		log.Info("dnsmasq server %v quit", id)
	}()

	timeout := time.After(dnsmasqStartTimeout)
	for {
		select {
		case <-exited:
			delete(dnsmasqServers, id)
			return fmt.Errorf("dnsmasq: %v: %v", cmd.ProcessState, strings.TrimSpace(sErr.String()))
		case <-timeout:
			log.Warn("dnsmasq server %v has no PID file after %v", id, dnsmasqStartTimeout)
			return nil
		case <-time.After(5 * time.Millisecond):
			if _, err := os.Stat(filepath.Join(d.Path, "dnsmasq.pid")); err == nil {
				return nil
			}
		}
	}
}

func dnsmasqPath() (string, error) {
	path, err := ioutil.TempDir(*f_base, "dnsmasq_")
	if err != nil {
		return "", err
	}
	log.Infoln("created dnsmasq server path: ", path)
	return path, os.Chmod(path, 0755)
}

func dnsmasqPID(id int) int {
	c, ok := dnsmasqServers[id]
	if !ok {
		return -1
	}

	val, err := readDnsmasqPID(c.Path)
	if err != nil {
		log.Error("%v", err)
		return -1
	}

	return val
}

// readDnsmasqPID reads the PID file that dnsmasq writes in path. A PID of 1 or
// less is an error: kill(2) sends a signal to init, to the process group, or
// to all processes for these values.
func readDnsmasqPID(path string) (int, error) {
	buf, err := ioutil.ReadFile(filepath.Join(path, "dnsmasq.pid"))
	if err != nil {
		return -1, fmt.Errorf("read dnsmasq pidfile: %w", err)
	}

	val, err := strconv.Atoi(strings.TrimSpace(string(buf)))
	if err != nil {
		return -1, fmt.Errorf("parse dnsmasq pid: %w", err)
	}

	if val <= 1 {
		return -1, fmt.Errorf("invalid dnsmasq pid: %v", val)
	}

	return val, nil
}

// reload sends SIGHUP to the dnsmasq process so that it reads the DHCP host
// and option files again. dnsmasq reads new and changed files in these
// directories by itself, but it keeps the entries that were changed or
// removed until it gets SIGHUP. Errors are logged and not returned because
// the file write, which is the change that the user asked for, succeeded.
//
// SIGHUP ends a process that has no handler for it. reload sends it only when
// the PID file exists, which shows that dnsmasq installed its handler, and
// when the PID file names the child process that minimega started.
func (d *dnsmasqServer) reload() {
	pid, err := readDnsmasqPID(d.Path)
	if errors.Is(err, fs.ErrNotExist) {
		// dnsmasq writes its PID file before it reads these files for the
		// first time, so a dnsmasq that is starting reads the new file.
		log.Debug("dnsmasq in %v has no PID file yet, skipping reload", d.Path)
		return
	} else if err != nil {
		log.Warn("cannot reload dnsmasq in %v: %v", d.Path, err)
		return
	}

	if pid != d.proc.Pid {
		log.Warn("cannot reload dnsmasq in %v: pid file has %v, minimega started %v", d.Path, pid, d.proc.Pid)
		return
	}

	// os.Process sends nothing after Wait reaped the child, whose PID the OS
	// can give to another process.
	log.Debug("reloading dnsmasq pid %v", pid)
	if err := dnsmasqSignal(d.proc, syscall.SIGHUP); errors.Is(err, os.ErrProcessDone) {
		log.Debug("dnsmasq pid %v exited, skipping reload", pid)
	} else if err != nil {
		log.Warn("cannot reload dnsmasq pid %v: %v", pid, err)
	}
}
