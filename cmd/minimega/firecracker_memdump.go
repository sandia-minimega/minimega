// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"time"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
	"golang.org/x/sys/unix"
)

// Guest memory layout of Firecracker v1.17 on x86_64, from
// src/vmm/src/arch/x86_64/layout.rs.
const (
	// MMIO32_MEM_START
	fcMMIO32Start = 3 << 30

	// MMIO32_MEM_SIZE
	fcMMIO32Size = 1 << 30

	// MMIO64_MEM_START
	fcMMIO64Start = 256 << 30

	// MMIO64_MEM_SIZE
	fcMMIO64Size = 256 << 30

	// PAST_64BITS_MMIO_SIZE, the memory past the 64-bit MMIO gap
	fcPast64Size = 512 << 30
)

// Tests replace fcMemDumpArch.
var fcMemDumpArch = runtime.GOARCH

// Tests replace fcMemDumpSnapshot.
var fcMemDumpSnapshot = func(ctx context.Context, c *fcClient, statePath, memPath string) error {
	return c.CreateSnapshot(ctx, statePath, memPath)
}

var fcMemDumps = &fcExportRegistry{m: map[int]*fcExport{}}

// fcMemDumpInfo is the content of the JSON file next to a raw memory dump.
type fcMemDumpInfo struct {
	Format             string      `json:"format"`
	Arch               string      `json:"arch"`
	FirecrackerVersion string      `json:"firecracker_version"`
	VCPUs              uint64      `json:"vcpus"`
	MemoryMiB          uint64      `json:"memory_mib"`
	Regions            []memRegion `json:"regions"`
}

// fcMemDump is a memory dump whose snapshot has been written.
type fcMemDump struct {
	job     *fcExport
	mem     string
	regions []memRegion
	info    fcMemDumpInfo
}

// fcMemoryRegions returns the guest memory regions on x86_64, as
// arch_memory_regions of Firecracker v1.17 computes them. Offset is where each
// region starts in the snapshot memory file, which holds the regions back to
// back. The layout is the same with or without the PCI transport, and has no
// hotplug region because minimega does not enable memory hotplug.
func fcMemoryRegions(memMiB uint64) ([]memRegion, error) {
	const limit = fcMMIO32Start + (fcMMIO64Start - fcMMIO32Start - fcMMIO32Size) + fcPast64Size

	if memMiB == 0 {
		return nil, errors.New("memory size is 0")
	}
	if memMiB > limit>>20 {
		return nil, fmt.Errorf("firecracker memory dumps support at most %d MiB of memory", limit>>20)
	}

	var regions []memRegion
	var off uint64

	add := func(start, size uint64) {
		regions = append(regions, memRegion{Start: start, Size: size, Offset: off})
		off += size
	}

	size := memMiB << 20

	low := min(size, fcMMIO32Start)
	add(0, low)
	size -= low

	if size > 0 {
		mid := min(size, fcMMIO64Start-(fcMMIO32Start+fcMMIO32Size))
		add(fcMMIO32Start+fcMMIO32Size, mid)
		size -= mid
	}

	if size > 0 {
		add(fcMMIO64Start+fcMMIO64Size, size)
	}

	return regions, nil
}

// One minute, plus 30 seconds per GiB.
func fcMemDumpTimeout(memMiB uint64) time.Duration {
	return time.Minute + time.Duration(memMiB)*30*time.Second/1024
}

// MemoryDump starts a dump of the guest memory to dst, in elf or raw format.
// It pauses a running VM while Firecracker writes a full snapshot, then
// resumes it. dst is written in the background.
func (vm *FirecrackerVM) MemoryDump(dst, format string) error {
	if format != "elf" && format != "raw" {
		return fmt.Errorf("invalid memory dump format: %v", format)
	}

	// HasClient takes a ron lock, so call it without vm.lock.
	vm.lock.Lock()
	cc, uuid := vm.cc, vm.UUID
	vm.lock.Unlock()

	if s, ok := cc.(interface{ HasClient(string) bool }); ok && s.HasClient(uuid) {
		log.Warn("vm %v: memory dump resets the guest's vsock connections, so cc commands, file transfers, and tunnels in progress will fail", vm.ID)
	}

	vm.lock.Lock()
	d, err := vm.startMemoryDump(dst, format)
	vm.lock.Unlock()
	if err != nil {
		return err
	}

	go fcFinishMemoryDump(d)

	return nil
}

// LOCK: Assumes vm.lock is held.
func (vm *FirecrackerVM) startMemoryDump(dst, format string) (*fcMemDump, error) {
	switch vm.State {
	case VM_RUNNING, VM_PAUSED:
	default:
		return nil, fmt.Errorf("vm %v is %v: vm memory-dump needs a running or paused vm", vm.Name, vm.State)
	}
	if vm.client == nil {
		return nil, vmNotRunning(vm.Name)
	}
	if fcMemDumpArch != "amd64" {
		return nil, fmt.Errorf("firecracker memory dumps need an x86_64 host, not %v", fcMemDumpArch)
	}

	regions, err := fcMemoryRegions(vm.Memory)
	if err != nil {
		return nil, err
	}

	job := &fcExport{
		ID:        vm.ID,
		Name:      vm.Name,
		Namespace: vm.Namespace,
		Dst:       dst,
		Format:    format,
		status:    fcExportActive,
	}

	info := fcMemDumpInfo{
		Format:    format,
		Arch:      "x86_64",
		VCPUs:     vm.VCPUs,
		MemoryMiB: vm.Memory,
		Regions:   regions,
	}

	prev, err := fcMemDumps.start(job)
	if err != nil {
		return nil, fmt.Errorf("vm %v already has a memory dump in progress", vm.Name)
	}

	if format == "raw" {
		v, err := vm.client.GetVersion()
		if err != nil {
			fcMemDumps.restore(job, prev)
			return nil, fmt.Errorf("unable to get firecracker version: %v", err)
		}
		info.FirecrackerVersion = v
	}

	mem, err := vm.snapshotMemory()
	if err != nil {
		fcMemDumps.restore(job, prev)
		return nil, err
	}

	return &fcMemDump{job: job, mem: mem, regions: regions, info: info}, nil
}

// snapshotMemory returns the path of the memory file, which it moves into the
// instance directory.
//
// LOCK: Assumes vm.lock is held.
func (vm *FirecrackerVM) snapshotMemory() (string, error) {
	vm.exportSeq++
	dst := filepath.Join(fcInstanceDir(vm.ID), fmt.Sprintf("memdump-%d.mem", vm.exportSeq))

	statePath, memPath := "/out/dump.state", "/out/dump.mem"
	hostMem := vm.jail.HostPath(memPath)
	defer os.Remove(vm.jail.HostPath(statePath))

	running := vm.State == VM_RUNNING

	var start time.Time
	if running {
		if err := vm.client.PatchVMState("Paused"); err != nil {
			return "", fmt.Errorf("unable to pause: %v", err)
		}
		start = time.Now()
	}

	ctx, cancel := context.WithTimeout(context.Background(), fcMemDumpTimeout(vm.Memory))
	err := fcMemDumpSnapshot(ctx, vm.client, statePath, memPath)
	cancel()

	if running {
		if err2 := vm.client.PatchVMState("Resumed"); err2 != nil {
			os.Remove(hostMem)
			return "", vm.setErrorf("unable to resume: %v", err2)
		}
		log.Info("vm %v: memory dump paused the VM for %v", vm.ID, time.Since(start))
	}

	if err != nil {
		os.Remove(hostMem)
		return "", fmt.Errorf("unable to create snapshot: %v", err)
	}

	if err := fcMemDumpMove(hostMem, dst, nil); err != nil {
		os.Remove(hostMem)
		return "", fmt.Errorf("unable to move memory file: %v", err)
	}

	return dst, nil
}

func fcMemDumpMove(src, dst string, progress func(float64)) error {
	err := os.Rename(src, dst)
	if err == nil {
		if progress != nil {
			progress(100)
		}
		return nil
	}
	if !errors.Is(err, unix.EXDEV) {
		return err
	}

	if err := fcSparseCopyProgress(src, dst, progress); err != nil {
		os.Remove(dst)
		return err
	}

	return os.Remove(src)
}

func fcFinishMemoryDump(d *fcMemDump) {
	err := fcWriteMemoryDump(d)

	if err2 := os.Remove(d.mem); err2 != nil && !errors.Is(err2, os.ErrNotExist) {
		log.Error("vm %v: remove memory file: %v", d.job.ID, err2)
	}

	if err != nil {
		log.Error("vm %v: memory dump to %v failed: %v", d.job.ID, d.job.Dst, err)
		d.job.finish(fcExportFailed)
		return
	}

	log.Info("vm %v: wrote memory dump to %v", d.job.ID, d.job.Dst)
	d.job.finish(fcExportCompleted)
}

// fcWriteMemoryDump writes either an ELF core file, or the memory file itself
// plus a JSON file with the region map.
func fcWriteMemoryDump(d *fcMemDump) error {
	fcLaunchSem.Acquire()
	defer fcLaunchSem.Release()

	var total uint64
	for _, r := range d.regions {
		total += r.Size
	}

	fi, err := os.Stat(d.mem)
	if err != nil {
		return err
	}
	if uint64(fi.Size()) != total {
		return fmt.Errorf("memory file is %d bytes, but a %d MiB VM should have %d", fi.Size(), d.info.MemoryMiB, total)
	}

	dst := d.job.Dst
	suffix := ".tmp-" + fcRandomSuffix()
	tmp := dst + suffix

	tmps := []string{tmp}
	fail := func(err error) error {
		for _, p := range tmps {
			os.Remove(p)
		}
		return err
	}

	renames := [][2]string{{tmp, dst}}

	if d.job.Format == "raw" {
		if err := fcMemDumpMove(d.mem, tmp, d.job.progress); err != nil {
			return fail(err)
		}

		// The VMM wrote the memory file as the VM uid.
		if err := fcChown(tmp, os.Geteuid(), os.Getegid()); err != nil {
			return fail(err)
		}

		data, err := json.MarshalIndent(d.info, "", "    ")
		if err != nil {
			return fail(err)
		}

		jsonTmp := dst + ".json" + suffix
		tmps = append(tmps, jsonTmp)
		if err := os.WriteFile(jsonTmp, append(data, '\n'), 0666); err != nil {
			return fail(err)
		}
		renames = append(renames, [2]string{jsonTmp, dst + ".json"})
	} else if err := fcMemDumpELF(d.mem, tmp, d.regions, d.job.progress); err != nil {
		return fail(err)
	}

	if err := os.Chmod(tmp, fcOutputMode()); err != nil {
		return fail(err)
	}

	for _, r := range renames {
		if _, err := os.Lstat(r[1]); err == nil {
			return fail(fmt.Errorf("%v already exists", r[1]))
		}
	}
	for _, r := range renames {
		if err := os.Rename(r[0], r[1]); err != nil {
			return fail(err)
		}
	}

	return nil
}

func fcMemDumpELF(src, dst string, regions []memRegion, progress func(float64)) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}

	if err := writeELFCore(out, in, regions, progress); err != nil {
		out.Close()
		return fmt.Errorf("write %v: %v", dst, err)
	}

	return out.Close()
}
