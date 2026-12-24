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

	// DHCLIENT_PID is the pid file of the dhclient of an interface. The AppArmor
	// profile of dhclient allows only names of this form, and the images of
	// misc/uminirouter have no /run.
	DHCLIENT_PID = "/var/run/dhclient.minirouter-%v.pid"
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
		// release the lease and end the dhclient of this interface only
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
		err := exec.Command("dhclient", "-pf", fmt.Sprintf(DHCLIENT_PID, iface), iface).Run()
		if err != nil {
			return err
		}
	} else {
		// each commit has all addresses: replace keeps one that the interface has
		out, err = exec.Command("ip", "addr", "replace", ip, "dev", iface).CombinedOutput()
		if err != nil {
			return fmt.Errorf("%v: %v", err, string(out))
		}
	}

	if ip == "dhcp" {
		// a flush runs from the end: the release of a lease removes the other
		// IPv4 addresses of the interface too, so it must come last
		IPs[idx] = slices.Insert(IPs[idx], 0, ip)
	} else if !slices.Contains(IPs[idx], ip) {
		IPs[idx] = append(IPs[idx], ip)
	}
	return nil
}
