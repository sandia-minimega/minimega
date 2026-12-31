// Copyright 2015-2023 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"maps"
	"net"
	"os"
	"slices"
	"strings"
	"time"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
	"github.com/sandia-minimega/minimega/v2/pkg/ranges"
	"github.com/ziutek/telnet"
)

var (
	f_config = flag.String("config", "/etc/powerbot.conf", "path to config file")
	f_PDU    = flag.Bool("pdu", false, "Force PDU only")
	config   Config
)

func usage() {
	fmt.Print(`powerbot: control a PDU.
Usage, <arg> = required, [arg] = optional:
	powerbot on <nodelist>
	powerbot off <nodelist>
	powerbot cycle <nodelist>
        powerbot status [nodelist]
        powerbot                    # equivalent to "powerbot status"
	powerbot temp <nodelist>    # IPMI only - temp sensor info
	powerbot full <nodelist>   # IPMI only - full sensor info

Node lists are in standard range format, i.e. node[1-5,8-10,15]
`)
	log.Fatal("invalid arguments")
}

// Implement your PDU however you like, just so long as
// it acts like this
type PDU interface {
	On(map[string]string) error
	Off(map[string]string) error
	Cycle(map[string]string) error
	Status(map[string]string) error
}

// This maps the Device.pdutype variable to a function
// The signature is func(host, port, username, password string)
var PDUtypes = map[string]func(string, string, string, string) (PDU, error){
	"tripplite":  NewTrippLitePDU,
	"servertech": NewServerTechPDU,
}

// dialLimit is how long powerbot waits to connect to a PDU. Tests shorten it.
var dialLimit = 30 * time.Second

func dialPDU(host, port string) (*telnet.Conn, error) {
	return telnet.DialTimeout("tcp", net.JoinHostPort(strings.Trim(host, "[]"), port), dialLimit)
}

// One device as read from the config file
type Device struct {
	name     string
	host     string
	port     string
	pdutype  string
	username string
	password string
	outlets  map[string]string // map hostname -> outlet name
}

// IPMI configuration as read from the config file
type IPMIData struct {
	ip       string
	node     string
	password string
	username string
}

// This gets read from the config file
type Config struct {
	nodes    []string
	devices  map[string]Device
	ipmiPath string
	ipmis    map[string]IPMIData // hostname -> IPMIData
	prefix   string              // node name prefix, e.g. "ccc" for "ccc[1-100]"
}

// Parse the config file and store it in the global config
func readConfig(filename string) (Config, error) {
	var ret Config
	ret.devices = make(map[string]Device)
	ret.ipmis = make(map[string]IPMIData)
	ret.ipmiPath = "ipmitool"

	f, err := os.Open(filename)
	if err != nil {
		return ret, err
	}
	defer f.Close()
	b := bufio.NewScanner(f)
	// errors report the line number, not the line: node lines carry IPMI
	// passwords, and main sends errors to log.Fatal (stderr/syslog)
	for lineno := 1; b.Scan(); lineno++ {
		fields := strings.Fields(b.Text())
		if len(fields) == 0 || strings.HasPrefix(fields[0], "#") {
			continue
		}
		switch fields[0] {
		case "prefix":
			if len(fields) != 2 {
				return ret, errors.New("must specify a prefix")
			}
			ret.prefix = fields[1]
		case "device":
			if len(fields) != 7 {
				log.Error("%v: line %d is ignored: device requires <name> <type> <host> <port> <username> <password>, got %d fields", filename, lineno, len(fields))
				continue
			}
			var d Device
			d.name = fields[1]
			d.pdutype = fields[2]
			d.host = fields[3]
			d.port = fields[4]
			d.username = fields[5]
			d.password = fields[6]
			d.outlets = make(map[string]string)
			ret.devices[d.name] = d
		case "ipmi":
			if len(fields) != 2 {
				return ret, fmt.Errorf("line %d: ipmi requires a path, got %d fields", lineno, len(fields))
			}
			ret.ipmiPath = fields[1]
		case "node":
			ln := len(fields)
			if ln != 4 && ln != 7 {
				return ret, fmt.Errorf("line %d: node requires <name> <pdu> <outlet> [<ip> <user> <password>], got %d fields", lineno, ln)
			}
			nodename := fields[1]
			dev := fields[2]
			outlet := fields[3]
			if _, ok := ret.devices[dev]; ok {
				ret.devices[dev].outlets[nodename] = outlet
			}
			ret.nodes = append(ret.nodes, nodename)
			// IPMI Data
			if ln == 7 {
				var ipmi IPMIData
				ipmi.ip = fields[4]
				ipmi.username = fields[5]
				ipmi.password = fields[6]
				ipmi.node = nodename
				ret.ipmis[nodename] = ipmi
			}
		case "loglevel":
			if len(fields) > 1 {
				ll, err := log.ParseLevel(fields[1])
				if err != nil {
					return ret, fmt.Errorf("bad loglevel: %v", err)
				}
				log.AddSyslog("local", "", "powerbot", ll)
			} else {
				log.Error("%v: line %d is ignored: loglevel requires a level", filename, lineno)
			}
		default:
			log.Error("%v: line %d is ignored: unknown keyword", filename, lineno)
		}
	}
	return ret, b.Err()
}

func main() {
	var err error
	var command string
	var nodes string

	// Get flags and arguments
	flag.Parse()
	args := flag.Args()
	log.Init()
	log.AddSyslog("local", "", "powerbot", log.INFO)

	switch len(args) {
	case 0:
		command = "status"
	case 1:
		// Either "powerbot status", or a list of nodes for status
		command = "status"
		if args[0] != "status" {
			nodes = args[0]
		}
	case 2:
		// First argument is a command: "on", "off", etc.
		// second arg is node list
		command, nodes = args[0], args[1]
		if nodes == "" && command != "status" {
			usage()
		}
	default:
		usage()
	}

	switch command {
	case "on", "off", "cycle", "status", "temp", "info":
	case "full":
		command = "info"
	default:
		usage()
	}

	// Parse configuration file
	config, err = readConfig(*f_config)
	if err != nil {
		log.Fatal("%v", err.Error())
	}

	// Prepare the list of nodes
	var nodeList []string
	if nodes != "" {
		ranger, _ := ranges.NewRange(config.prefix, 0, 1000000)
		nodeList, err = ranger.SplitRange(nodes)
		if err != nil {
			log.Fatal("%v", err.Error())
		}
	} else {
		nodeList = config.nodes
	}

	// Try IPMI first, unless we opt out
	remainingNodes := nodeList
	var ipmiErrs map[string]error
	if *f_PDU == false {
		remainingNodes, ipmiErrs = useIPMI(nodeList, command)
	}

	// Stop if we are done, otherwise continue with PDUs
	if len(remainingNodes) == 0 {
		return
	}
	// Find a list of what devices and ports are affected
	// by the command
	devs, skipped := findOutletsAndDevs(remainingNodes)
	reason := "no PDU outlet"
	if command == "temp" || command == "info" {
		fmt.Println("Invalid PDU command; Remaining nodes skipped.")
		devs, skipped = nil, remainingNodes
		reason = "a PDU has no sensors"
	}
	failed := len(skipped) > 0
	for _, n := range skipped {
		if err := ipmiErrs[n]; err != nil {
			log.Error("%v: %v, and IPMI failed: %v", n, reason, err)
		} else if *f_PDU {
			log.Error("%v: %v", n, reason)
		} else {
			log.Error("%v: %v, and no IPMI data", n, reason)
		}
	}
	log.Info("Attempting PDU commands...")

	// For each device affected, perform the command
	for _, name := range slices.Sorted(maps.Keys(devs)) {
		dev := devs[name]
		log.Info("Performing powerbot %v on %v:%v:%v with type %v", command, dev.name, dev.host, dev.port, dev.pdutype)
		newPDU, ok := PDUtypes[dev.pdutype]
		if !ok {
			log.Error("%v: unknown PDU type %q", name, dev.pdutype)
			failed = true
			continue
		}
		pdu, err := newPDU(dev.host, dev.port, dev.username, dev.password)
		if err != nil {
			log.Error("%v: %v", name, err)
			failed = true
			continue
		}

		switch command {
		case "on":
			err = pdu.On(dev.outlets)
		case "off":
			err = pdu.Off(dev.outlets)
		case "cycle":
			err = pdu.Cycle(dev.outlets)
		case "status":
			err = pdu.Status(dev.outlets)
		}
		if err != nil {
			log.Error("%v: %v", name, err)
			failed = true
		}
	}

	if failed {
		os.Exit(1)
	}
}

// Takes a range specification like ccc[1-4,6,8-10], converts
// it to a list of node names (ccc1 ccc2 and so on), then makes
// a collection of Devices which contain only those corresponding
// outlets in their outlet list. It also returns the nodes that have
// no outlet.
// This makes it handy because you'll generally be calling On(),
// Off(), etc. a device at a time.
func findOutletsAndDevs(nodes []string) (map[string]Device, []string) {
	ret := make(map[string]Device)
	var skipped []string

	// This is really gross but you won't have a ton of devices anyway
	// so it should be pretty fast.
	// For each of the specified nodes...
	for _, n := range nodes {
		found := false
		// Check in each device...
		for _, d := range config.devices {
			// If that node is connected to this device...
			if o, ok := d.outlets[n]; ok {
				found = true
				if _, ok := ret[d.name]; ok {
					// either add the outlet to an
					// existing return device...
					ret[d.name].outlets[n] = o
				} else {
					// or create a new device to
					// return, and add the outlet
					tmp := Device{name: d.name, host: d.host, port: d.port, pdutype: d.pdutype, username: d.username, password: d.password}
					tmp.outlets = make(map[string]string)
					tmp.outlets[n] = o
					ret[tmp.name] = tmp
				}
			}
		}
		if !found {
			skipped = append(skipped, n)
		}
	}
	return ret, skipped
}

// This will create a proper node list and execute
// IPMI commands on each. It returns the nodes that are left for the PDUs, and
// the error of each node where IPMI failed.
func useIPMI(s []string, c string) ([]string, map[string]error) {
	ipmis := config.ipmis
	var ret []string
	errs := make(map[string]error)
	log.Info("Attempting IPMI commands...")

	for _, n := range s {
		var err error
		ipmiData, ok := ipmis[n]
		if !ok {
			ret = append(ret, n)
			log.Debug("No data for %s, skipping...", n)
			continue
		}
		ipmi := NewIPMI(ipmiData.ip, ipmiData.node, ipmiData.password, config.ipmiPath, ipmiData.username)
		switch c {
		case "on":
			err = ipmi.On()
		case "off":
			err = ipmi.Off()
		case "cycle":
			err = ipmi.Cycle()
		case "status":
			err = ipmi.Status()
		case "temp":
			err = ipmi.Temp()
		case "info":
			err = ipmi.Info()
		}
		if err != nil {
			ret = append(ret, n)
			errs[n] = err
			log.Info("Failed to use IPMI for %s, adding to PDU list, if available:", n)
			log.Info("%v", err.Error())
		}
	}
	return ret, errs
}
