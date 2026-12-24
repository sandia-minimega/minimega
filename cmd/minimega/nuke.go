// Copyright (2012) Sandia Corporation.
// Under the terms of Contract DE-AC04-94AL85000 with Sandia Corporation,
// the U.S. Government retains certain rights in this software.

package main

import (
	"bufio"
	"bytes"
	"fmt"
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

// nukeWait is how long nuke waits for the QEMU and dnsmasq processes to end.
var nukeWait = 5 * time.Second

var nukeCLIHandlers = []minicli.Handler{
	{ // nuke
		HelpShort: "attempt to clean up after a crash",
		HelpLong: `
After a crash, the VM state on the machine can be difficult to recover from.
nuke attempts to kill all instances of QEMU, remove all taps and bridges, and
deletes the base directory (the -base flag) with all of its contents. The
default files directory (the -filepath flag) is in the base directory, so nuke
also deletes disk images and other files in it. If the base directory is a
symbolic link, nuke deletes the link and the PID files of the QEMU and dnsmasq
processes that ended. It leaves the other files in the directory.

Should be run with caution.`,
		Patterns: []string{
			"nuke",
		},
		Call: wrapSimpleCLI(cliNuke),
	},
}

// nukeNetDir has an entry for each network interface of the host.
var nukeNetDir = "/sys/class/net"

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
	dirs, err := ioutil.ReadDir(nukeNetDir)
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
	defer b.Close()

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
	if err := scanner.Err(); err != nil {
		log.Error("unable to read all of the bridges file: %v", err)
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

		log.Warn("base path %v is a symbolic link: nuke follows it to %v, removes the link and the PID files of the QEMU and dnsmasq processes that ended, and leaves the other files in that folder", base, dir)
		base = dir
	}

	entries, err := os.ReadDir(base)
	if err != nil && !os.IsNotExist(err) {
		log.Error("unable to read the base path %v: %v", base, err)
	}

	pids := make(map[string]int) // by pid file

	// read only the files that QEMU and dnsmasq write: a guest can send a file with
	// one of these names, which goes to another folder below the base path
	for _, entry := range entries {
		// a link can lead to the files of a different program
		if !entry.IsDir() {
			continue
		}

		var path string
		if _, err := strconv.Atoi(entry.Name()); err == nil {
			path = filepath.Join(base, entry.Name(), "qemu.pid")
		} else if strings.HasPrefix(entry.Name(), "dnsmasq_") {
			path = filepath.Join(base, entry.Name(), "dnsmasq.pid")
		} else {
			continue
		}

		if pid, ok := nukePIDFile(path); ok {
			pids[path] = pid
		}
	}

	// another process can get the number later, and a later nuke must not end it
	deadline := time.Now().Add(nukeWait)
	for path, pid := range pids {
		for processRuns(pid) && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}

		if processRuns(pid) {
			log.Error("process %v still runs (pid file %v)", pid, path)
		} else if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			log.Error("unable to remove pid file: %v", err)
		}
	}
}

// processRuns returns true if the process exists and is not a zombie.
func processRuns(pid int) bool {
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%v/stat", pid))

	// the state follows the name, which can have each character
	return err == nil && !bytes.HasPrefix(stat[bytes.LastIndexByte(stat, ')')+1:], []byte(" Z"))
}

// nukePIDFile signals the process that the pid file names. It returns false if the
// file gives no valid PID, or if the signal failed and the process still runs.
func nukePIDFile(path string) (int, bool) {
	d, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return 0, false
	} else if err != nil {
		log.Error("unable to read pid file: %v", err)
		return 0, false
	}

	// a kill of 0 or of a negative number ends more than one process
	pid, err := strconv.Atoi(strings.TrimSpace(string(d)))
	if err != nil || pid <= 1 {
		log.Error("invalid pid in %v: %q", path, d)
		return 0, false
	}

	log.Info("killing process: %v", pid)

	out, err := processWrapper("kill", strconv.Itoa(pid))
	if err != nil && processRuns(pid) {
		log.Error("%v: %v", err, out)
		return 0, false
	}

	return pid, true
}
