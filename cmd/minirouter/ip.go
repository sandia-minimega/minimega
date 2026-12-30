package main

import (
	"errors"
	"fmt"
	"io/ioutil"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

const (
	INTERFACE_STATS_PERIOD = time.Second

	// The dhclient AppArmor profile allows only pid files of this form, and
	// the misc/uminirouter images have no /run.
	DHCLIENT_PID = "/var/run/dhclient.minirouter-%v.pid"

	// DHCP_METRIC is the metric of a lease's default route. The routes of
	// "router <vm> gw" and bird have a lower one, so they win.
	DHCP_METRIC = "100"
)

var (
	IPs = make(map[int][]string)
)

func init() {
	minicli.Register(&minicli.Handler{
		Patterns: []string{
			"ip <add,> <index or lo> <ip>",
			"ip <flush,>",
		},
		Call: handleIP,
	})
}

func interfaceStats() {
	if *f_miniccc == "" {
		return
	}
	for {
		if err := tagInterfaceStats(); err != nil {
			log.Errorln(err)
			return
		}
		time.Sleep(INTERFACE_STATS_PERIOD)
	}
}

// tagInterfaceStats sends the byte counters of each interface to minimega.
func tagInterfaceStats() error {
	dirs, err := ioutil.ReadDir(sysClassNet)
	if err != nil {
		return err
	}

	for _, n := range dirs {
		f := n.Name()
		// the bonding module adds a file, bonding_masters
		if f == "lo" || n.Mode().IsRegular() {
			continue
		}
		rx, err := ioutil.ReadFile(filepath.Join(sysClassNet, f, "statistics/rx_bytes"))
		if err != nil {
			log.Errorln(err)
			continue
		}
		tx, err := ioutil.ReadFile(filepath.Join(sysClassNet, f, "statistics/tx_bytes"))
		if err != nil {
			log.Errorln(err)
			continue
		}
		err = tag("minirouter_"+f+"_rx_bytes", string(rx))
		if err != nil {
			log.Errorln(err)
			continue
		}
		err = tag("minirouter_"+f+"_tx_bytes", string(tx))
		if err != nil {
			log.Errorln(err)
			continue
		}
	}

	return nil
}

func handleIP(c *minicli.Command, r chan<- minicli.Responses) {
	defer func() {
		r <- nil
	}()
	if c.BoolArgs["flush"] {
		for idx, iplist := range IPs {
			for i := len(iplist) - 1; i > -1; i-- {
				log.Debug("deleting ip: %v", iplist[i])
				err := ipDel(idx, iplist[i])
				if err != nil {
					log.Errorln(err)
				}
			}
		}
	} else if c.BoolArgs["add"] {
		var idx int
		var err error
		if c.StringArgs["index"] != "lo" {
			idx, err = strconv.Atoi(c.StringArgs["index"])
			if err != nil {
				log.Errorln(err)
				return
			}
		} else {
			idx = -1
		}
		ip := c.StringArgs["ip"]
		err = ipAdd(idx, ip)
		if err != nil {
			log.Errorln(err)
			return
		}
	}

	log.Debug("IPs: %v", IPs)
}

// usesDHCP reports if any interface gets its address from DHCP.
func usesDHCP() bool {
	for _, ips := range IPs {
		if slices.Contains(ips, "dhcp") {
			return true
		}
	}
	return false
}

func ipDel(idx int, ip string) error {
	iface := "lo"
	if idx != -1 {
		// get an interface from the index
		var err error
		iface, err = findEth(idx)
		if err != nil {
			return err
		}
	}

	cmd := exec.Command("ip", "addr", "del", ip, "dev", iface)
	if ip == "dhcp" {
		// release the lease and stop only this interface's dhclient
		cmd = exec.Command("dhclient", "-r", "-pf", fmt.Sprintf(DHCLIENT_PID, iface), iface)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%v: %v", err, string(out))
	}

	IPs[idx] = slices.DeleteFunc(IPs[idx], func(v string) bool { return v == ip })
	if len(IPs[idx]) == 0 {
		delete(IPs, idx)
	}
	return nil
}

func ipAdd(idx int, ip string) error {
	iface := "lo"
	if idx != -1 {
		// get an interface from the index
		var err error
		iface, err = findEth(idx)
		if err != nil {
			return err
		}
	}

	out, err := exec.Command("ip", "link", "set", iface, "up").CombinedOutput()
	if err != nil {
		return fmt.Errorf("%v: %v", err, string(out))
	}

	if ip == "dhcp" {
		if iface == "lo" {
			return errors.New("Cannot put dhcp on Loopback interface")
		}
		if slices.Contains(IPs[idx], ip) {
			return nil // its dhclient runs until the next flush
		}
		err := exec.CommandContext(running, "dhclient", "-e", "IF_METRIC="+DHCP_METRIC, "-pf", fmt.Sprintf(DHCLIENT_PID, iface), iface).Run()
		if err != nil {
			return err
		}
	} else {
		// every commit sends all addresses: replace keeps one that is already set
		out, err = exec.Command("ip", "addr", "replace", ip, "dev", iface).CombinedOutput()
		if err != nil {
			return fmt.Errorf("%v: %v", err, string(out))
		}
	}

	if ip == "dhcp" {
		// a flush runs from the end, and the release of a lease must come
		// last: it also removes the other IPv4 addresses of the interface
		IPs[idx] = slices.Insert(IPs[idx], 0, ip)
	} else if !slices.Contains(IPs[idx], ip) {
		IPs[idx] = append(IPs[idx], ip)
	}
	return nil
}
