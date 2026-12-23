// Copyright 2016-2023 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package recovery

import (
	"errors"
	"fmt"
	"io"
	"io/ioutil"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// procDir is the proc file system that processes reads. Tests replace it.
var procDir = "/proc"

type QemuProcess struct {
	PID  int
	UUID string
	VMID string
}

type MinimegaQemuKVM struct {
	QemuProcess

	Namespace string
	State     string
}

// RecoverVMs attempts to read through and recover each VM linked in the
// namespaces directory. It searches for the QEMU process of each VM. A VM in
// ERROR or QUIT whose QEMU runs is returned as PAUSED.
//
// RecoverVMs skips a path under the namespaces directory that it cannot read,
// a link to a folder that has no VM ID, a VM whose state file it cannot read,
// and a VM in BUILDING, RUNNING, or PAUSED whose QEMU process has another VM ID.
// It logs each one and returns the other VMs. It returns an error only when it
// cannot read the namespaces directory itself or the list of QEMU processes.
func RecoverVMs(root string) (map[string][]MinimegaQemuKVM, error) {
	nsDir := filepath.Join(root, "namespaces")

	_, err := os.Stat(nsDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		} else {
			return nil, fmt.Errorf("inspecting minimega namespaces: %w", err)
		}
	}

	procs, err := processes()
	if err != nil {
		return nil, fmt.Errorf("discovering QEMU processes: %w", err)
	}

	// the link of each VM is resolved below, so its ID is relative to this path
	base := root
	if resolved, err := filepath.EvalSymlinks(root); err != nil {
		log.Warn("cannot resolve the links of %s: %v", root, err)
	} else {
		base = resolved
	}

	// namespace --> slice of minimega KVMs
	vms := make(map[string][]MinimegaQemuKVM)

	err = filepath.Walk(nsDir, func(path string, info os.FileInfo, err error) error {
		// if path is <root>/namespaces/foobar/<uuid>, then rel is foobar/<uuid>
		rel, _ := filepath.Rel(nsDir, path)

		if err != nil {
			// an error on the namespaces folder itself stops the walk
			if path != nsDir {
				log.Error("cannot read %s in namespaces: %v -- skipping", rel, err)
				err = nil
			}

			return err
		}

		if info.IsDir() {
			return nil
		}
		// details[0] is namespace, details[1] is vm uuid
		details := strings.Split(rel, "/")
		if len(details) < 2 {
			log.Warn("%s in namespaces is not in a namespace folder -- skipping", rel)
			return nil
		}

		link, err := filepath.EvalSymlinks(path)
		if err != nil {
			log.Warn("vm %s in namespace %s doesn't have a valid ID -- skipping", details[1], details[0])
			return nil
		}

		vmid, err := filepath.Rel(base, link)
		if err == nil {
			_, err = strconv.Atoi(vmid)
		}
		if err != nil {
			log.Error("vm %s in namespace %s has the folder %s, which has no VM ID -- skipping", details[1], details[0], link)
			return nil
		}

		vm := MinimegaQemuKVM{
			QemuProcess: QemuProcess{
				VMID: vmid,
				UUID: details[1],
			},
			Namespace: details[0],
		}

		body, err := ioutil.ReadFile(filepath.Join(link, "state"))
		if err == nil {
			vm.State = strings.TrimSpace(string(body))
		} else if errors.Is(err, os.ErrNotExist) {
			vm.State = "BUILDING"
		} else {
			log.Error("vm %s in namespace %s has a state file that cannot be read: %v -- skipping", vm.UUID, vm.Namespace, err)
			return nil
		}

		if vm.State == "BUILDING" || vm.State == "RUNNING" || vm.State == "PAUSED" {
			if proc, ok := procs[vm.UUID]; ok {
				if proc.VMID == vm.VMID {
					vm.PID = proc.PID
				} else {
					log.Error("vm %s in namespace %s has ID %s, but its QEMU process %d has ID %s -- skipping", vm.UUID, vm.Namespace, vm.VMID, proc.PID, proc.VMID)
					return nil
				}
			} else {
				vm.State = "QUIT"
			}
		} else if proc, ok := procs[vm.UUID]; ok && proc.VMID == vm.VMID && (vm.State == "ERROR" || vm.State == "QUIT") {
			// an older minimega set ERROR while QEMU ran, and one that ended
			// during a relaunch left the old state
			log.Warn("vm %s in namespace %s has the state %s, but its QEMU process %d runs -- recovering it as PAUSED", vm.UUID, vm.Namespace, vm.State, proc.PID)
			vm.PID = proc.PID
			vm.State = "PAUSED"
		}

		vms[vm.Namespace] = append(vms[vm.Namespace], vm)
		return nil
	})

	if err != nil {
		return nil, fmt.Errorf("recovering vms: %w", err)
	}

	return vms, nil
}

// processes finds all the `qemu-system-*` processes running and determines
// which ones are related to minimega by looking at the process arguments for
// specific -name and -uuid options.
func processes() (map[string]QemuProcess, error) {
	return processesIn(procDir)
}

// processesIn is processes with the proc file system at proc.
func processesIn(proc string) (map[string]QemuProcess, error) {
	d, err := os.Open(proc)
	if err != nil {
		return nil, err
	}

	defer d.Close()

	procs := make(map[string]QemuProcess)

	for {
		names, err := d.Readdirnames(10)
		if err == io.EOF {
			break
		}

		if err != nil {
			return nil, err
		}

		for _, name := range names {
			// We only care if the name starts with a numeric
			if name[0] < '0' || name[0] > '9' {
				continue
			}

			// From this point forward, any errors we just ignore, because
			// it might simply be that the process doesn't exist anymore.
			pid, err := strconv.ParseInt(name, 10, 0)
			if err != nil {
				continue
			}

			dir := filepath.Join(proc, name)

			body, err := ioutil.ReadFile(filepath.Join(dir, "stat"))
			if err != nil {
				continue
			}

			if strings.HasPrefix(statName(string(body)), "qemu-system-") {
				body, err := ioutil.ReadFile(filepath.Join(dir, "cmdline"))
				if err != nil {
					continue
				}

				name, uuid := cmdlineIDs(string(body))
				if name != "" && uuid != "" {
					procs[uuid] = QemuProcess{PID: int(pid), UUID: uuid, VMID: name}
				}
			}
		}
	}

	return procs, nil
}

// statName returns the command name in the text of /proc/<pid>/stat: the
// text between the first "(" and the next ")". When the text has no "(", the
// name starts at the start of the text.
func statName(stat string) string {
	start := strings.IndexRune(stat, '(') + 1
	end := strings.IndexRune(stat[start:], ')')
	if end < 0 {
		return ""
	}

	return stat[start : start+end]
}

// cmdlineIDs returns the values of the -name and -uuid options in the text
// of /proc/<pid>/cmdline, where NUL bytes separate the arguments.
func cmdlineIDs(cmdline string) (name, uuid string) {
	args := strings.Split(cmdline, "\x00")

	// the last argument has no value after it
	for i := len(args) - 2; i >= 0; i-- {
		switch args[i] {
		case "-name":
			name = args[i+1]
		case "-uuid":
			uuid = args[i+1]
		}

		if name != "" && uuid != "" {
			break
		}
	}

	return name, uuid
}
