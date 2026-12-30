// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"

	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// Tests replace kvmQMPRaw.
var kvmQMPRaw = func(vm *KvmVM, input string) (string, error) {
	return vm.q.Raw(input)
}

var memdumpCLIHandlers = []minicli.Handler{
	{ // vm memory-dump
		HelpShort: "write the guest memory of a VM to a file",
		HelpLong: `
Write the guest memory of a running or paused KVM or Firecracker VM to a file:

	vm memory-dump foo foo.elf

The default format is elf: an ELF core file with one PT_LOAD segment for each
range of guest physical memory, which memory analysis tools read the same way
for both VM types.

The raw format is only for Firecracker VMs. It writes the memory file of a
Firecracker snapshot, which holds the guest memory regions back to back, plus
<file>.json with the guest physical address, size, and file offset of each
region:

	vm memory-dump foo foo.mem raw

Relative paths are relative to the files directory (-filepath). Parent
directories are created as needed, and the file must not already exist.

The command returns once the dump has started. Run vm memory-dump with no
arguments to see the status (active, completed, or failed) and percent
complete of each dump.

For a KVM VM, minimega sends the QMP command dump-guest-memory, and QEMU stops
the guest until the file is written.

For a Firecracker VM, minimega pauses a running VM while Firecracker writes
the memory to a snapshot file, then resumes it. The pause grows with the
memory size of the VM, and minimega logs how long it was. An elf dump is then
copied out of the snapshot, so for a short time it needs disk space for two
copies of the guest memory. A Firecracker VM can only run one memory dump at a
time.

The Firecracker snapshot also resets the guest's vsock connections, so any cc
commands, file transfers, and tunnels in progress will fail. miniccc
reconnects on its own.`,
		Patterns: []string{
			"vm memory-dump",
			"vm memory-dump <vm name> <file> [elf,raw]",
		},
		Call:    wrapVMTargetCLI(cliVMMemoryDump),
		Suggest: wrapVMSuggest(VM_RUNNING|VM_PAUSED, false),
	},
}

type memoryDumper interface {
	MemoryDump(dst, format string) error
}

func cliVMMemoryDump(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	target, ok := c.StringArgs["vm"]
	if !ok {
		rows, err := memoryDumpRows(ns)
		if err != nil {
			return err
		}

		resp.Header = append([]string(nil), fcExportHeader...)
		resp.Tabular = rows
		return nil
	}

	found := ns.FindVM(target)
	if found == nil {
		return vmNotFound(target)
	}

	var dumper memoryDumper
	switch vm := found.(type) {
	case *KvmVM:
		dumper = vm
	case *FirecrackerVM:
		dumper = vm
	default:
		return fmt.Errorf("vm memory-dump is not supported for %v VMs", found.GetType())
	}

	format := "elf"
	if c.BoolArgs["raw"] {
		format = "raw"
	}

	dst := c.StringArgs["file"]
	if !filepath.IsAbs(dst) {
		dst = filepath.Join(*f_iomBase, dst)
	}

	paths := []string{dst}
	if format == "raw" {
		paths = append(paths, dst+".json")
	}
	for _, p := range paths {
		if _, err := os.Lstat(p); err == nil {
			return fmt.Errorf("%v already exists", p)
		} else if !os.IsNotExist(err) {
			return err
		}
	}

	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		return err
	}

	log.Info("dumping memory of VM %v to %v as %v", found.GetID(), dst, format)

	return dumper.MemoryDump(dst, format)
}

func memoryDumpRows(ns *Namespace) ([][]string, error) {
	type row struct {
		id   int
		cols []string
	}

	var rows []row

	for _, r := range fcMemDumps.table(ns.Name) {
		id, err := strconv.Atoi(r[0])
		if err != nil {
			continue
		}

		// Forget the dumps of VMs that were flushed.
		if _, ok := ns.FindVM(r[0]).(*FirecrackerVM); !ok {
			fcMemDumps.remove(id)
			continue
		}

		rows = append(rows, row{id: id, cols: r})
	}

	for _, vm := range ns.FindKvmVMs() {
		if vm.GetState()&(VM_RUNNING|VM_PAUSED) == 0 {
			continue
		}

		status, complete, err := vm.QueryDump()
		if err != nil {
			log.Warn("vm %v: unable to get memory dump status: %v", vm.GetID(), err)
			continue
		}
		if status == "" {
			continue
		}

		rows = append(rows, row{
			id: vm.GetID(),
			cols: []string{
				strconv.Itoa(vm.GetID()),
				vm.GetName(),
				status,
				fmt.Sprintf("%.2f", complete),
			},
		})
	}

	sort.Slice(rows, func(i, j int) bool { return rows[i].id < rows[j].id })

	var res [][]string
	for _, r := range rows {
		res = append(res, r.cols)
	}

	return res, nil
}

// MemoryDump starts a dump of the guest memory to dst with the QMP command
// dump-guest-memory. QEMU writes the dump in the background, and QueryDump
// reports its progress.
func (vm *KvmVM) MemoryDump(dst, format string) error {
	if format != "elf" {
		return errors.New("raw memory dumps are supported only for firecracker VMs")
	}

	vm.lock.Lock()
	defer vm.lock.Unlock()

	if vm.State&(VM_RUNNING|VM_PAUSED) == 0 {
		return fmt.Errorf("vm %v is %v: vm memory-dump needs a running or paused vm", vm.Name, vm.State)
	}

	cmd, err := json.Marshal(map[string]any{
		"execute": "dump-guest-memory",
		"arguments": map[string]any{
			"paging":   false,
			"protocol": "file:" + dst,
			"detach":   true,
			"format":   "elf",
		},
	})
	if err != nil {
		return err
	}

	if _, err := kvmQMPRaw(vm, string(cmd)); err != nil {
		return fmt.Errorf("dump-guest-memory: %v", err)
	}

	return nil
}

// QueryDump returns the status and the percent complete of the latest
// dump-guest-memory of the VM. The status is empty when the VM has no dump.
func (vm *KvmVM) QueryDump() (string, float64, error) {
	vm.lock.Lock()
	out, err := kvmQMPRaw(vm, `{"execute": "query-dump"}`)
	vm.lock.Unlock()
	if err != nil {
		return "", 0, fmt.Errorf("query-dump: %v", err)
	}

	var r struct {
		Return struct {
			Status    string  `json:"status"`
			Completed float64 `json:"completed"`
			Total     float64 `json:"total"`
		} `json:"return"`
	}
	if err := json.Unmarshal([]byte(out), &r); err != nil {
		return "", 0, fmt.Errorf("query-dump: %v", err)
	}

	switch s := r.Return.Status; s {
	case "", "none":
		return "", 0, nil
	case "completed":
		return s, 100, nil
	case "active":
		if r.Return.Total > 0 {
			return s, r.Return.Completed * 100 / r.Return.Total, nil
		}
		return s, 0, nil
	default:
		return s, 0, nil
	}
}
