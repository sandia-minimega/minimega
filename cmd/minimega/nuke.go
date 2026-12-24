// Copyright (2012) Sandia Corporation.
// Under the terms of Contract DE-AC04-94AL85000 with Sandia Corporation,
// the U.S. Government retains certain rights in this software.

package main

import (
	"bufio"
	"io/ioutil"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/bridge"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

var nukeCLIHandlers = []minicli.Handler{
	{ // nuke
		HelpShort: "attempt to clean up after a crash",
		HelpLong: `
After a crash, the VM state on the machine can be difficult to recover from.
nuke attempts to kill all instances of QEMU, remove all taps and bridges, and
removes the temporary minimega state on the harddisk.

Should be run with caution.`,
		Patterns: []string{
			"nuke",
		},
		Call: wrapSimpleCLI(cliNuke),
	},
}

// clean up after an especially bad crash
// currently this will:
//
//		kill all qemu instances
//		kill all taps
//	 	kill all containers
//		remove everything inside of info.BasePath (careful, that's dangerous)
//	  exit
func cliNuke(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	// nuke any state we have
	if err := DestroyNamespace(Wildcard); err != nil {
		log.Error("unable to destroy all namespaces: %v", err)
	}

	// destroy the defunct taps that remain on the managed bridges
	reapTaps()

	// nuke any container related items
	containerNuke()

	// walk the minimega root tree and do certain actions such as
	// kill qemu pids, remove taps, and remove the bridge
	nukeProcesses(*f_base)

	// allow udev to sync
	time.Sleep(time.Second * 1)

	// remove mirrors and capture ports that a crashed minimega left
	if err := bridge.CleanStaleMirrors(); err != nil {
		log.Error("unable to remove stale capture mirrors: %v", err)
	}

	// remove bridges that have preExist == false
	nukeBridges()

	// remove all live mega_tap names
	var tapNames []string
	dirs, err := ioutil.ReadDir("/sys/class/net")
	if err != nil {
		log.Errorln(err)
	} else {
		for _, n := range dirs {
			if strings.Contains(n.Name(), "mega_tap") {
				tapNames = append(tapNames, n.Name())
			}
		}
	}
	nukeTaps(tapNames)

	// clean up the base path
	log.Info("cleaning up base path: %v", *f_base)
	err = os.RemoveAll(*f_base)
	if err != nil {
		log.Errorln(err)
	}

	Shutdown("nuked")
	return unreachable()
}

// nukeTaps removes a list of tap devices
func nukeTaps(taps []string) {
	for _, t := range taps {
		if err := bridge.DestroyTap(t); err != nil {
			log.Error("%v -- %v", t, err)
		}
	}
}

// return names of bridges as shown in f_base/bridges. Optionally include
// bridges that existed before minimega was launched
func nukeBridgeNames(preExist bool) []string {
	var ret []string

	b, err := os.Open(filepath.Join(*f_base, "bridges"))
	if os.IsNotExist(err) {
		return nil
	} else if err != nil {
		log.Errorln(err)
		return nil
	}

	scanner := bufio.NewScanner(b)
	// skip the first line
	scanner.Scan()
	for scanner.Scan() {
		f := strings.Fields(scanner.Text())
		log.Debugln(f)
		if len(f) <= 2 {
			continue
		}
		if (f[1] == "true" && preExist) || f[1] == "false" {
			ret = append(ret, f[0])
		}
	}
	log.Debug("nukeBridgeNames got: %v", ret)
	return ret
}

func nukeBridges() {
	for _, b := range nukeBridgeNames(false) {
		if err := bridge.DestroyBridge(b); err != nil {
			log.Error("%v -- %v", b, err)
		}
	}
}

// nukeProcesses kills the QEMU and dnsmasq processes that have a pid file below
// the base folder. A base folder that is a symbolic link is followed.
func nukeProcesses(base string) {
	// with a slash at the end, Lstat follows the link
	if fi, err := os.Lstat(filepath.Clean(base)); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		dir, err := filepath.EvalSymlinks(base)
		if err != nil {
			log.Error("unable to follow the base path %v: %v", base, err)
			return
		}

		log.Warn("base path %v is a symbolic link: nuke follows it to %v, removes the link, and leaves the files in that folder", base, dir)
		base = dir
	}

	entries, err := os.ReadDir(base)
	if err != nil && !os.IsNotExist(err) {
		log.Error("unable to read the base path %v: %v", base, err)
	}

	// read only the files that QEMU and dnsmasq write: a guest can send a file with
	// one of these names, which goes to another folder below the base path
	for _, entry := range entries {
		name := entry.Name()
		if _, err := strconv.Atoi(name); err == nil {
			nukePIDFile(filepath.Join(base, name, "qemu.pid"))
		} else if strings.HasPrefix(name, "dnsmasq_") {
			nukePIDFile(filepath.Join(base, name, "dnsmasq.pid"))
		}
	}
}

// nukePIDFile kills the process that the pid file names.
func nukePIDFile(path string) {
	d, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return
	} else if err != nil {
		log.Error("unable to read pid file: %v", err)
		return
	}

	// a kill of 0 or of a negative number ends more than one process
	pid, err := strconv.Atoi(strings.TrimSpace(string(d)))
	if err != nil || pid <= 1 {
		log.Error("invalid pid in %v: %q", path, d)
		return
	}

	log.Info("killing process: %v", pid)

	out, err := processWrapper("kill", strconv.Itoa(pid))
	if err != nil && !strings.Contains(err.Error(), "No such process") {
		log.Error("%v: %v", err, out)
	}
}
