// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"text/tabwriter"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/bridge"
	"github.com/sandia-minimega/minimega/v2/internal/ron"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

const (
	MinVsockCID = 3
	MaxVsockCID = 1<<32 - 2

	fcSocketTimeout = 10 * time.Second

	fcVsockUDS = "/v.sock"

	// fcCCPort is miniccc's default -port.
	fcCCPort = 9002

	fcTailBytes = 4096
)

// Tests replace these.
var (
	fcCheckHost      = fcCheckHostDefault
	fcPrepareDiskFn  = fcPrepareDisk
	fcReleaseDiskFn  = fcReleaseDisk
	fcApplyInjectsFn = fcApplyInjects
	fcCreateNetns    = bridge.NewNetns
	fcCloseNetns     = (*bridge.Netns).Close
	fcCreateTap      = fcCreateTapDefault
	fcDestroyTap     = fcDestroyTapDefault
	fcJailerCommand  = fcJailerShimCommand
	fcStartVMMFn     = (*FirecrackerVM).startVMM
	fcProcDir        = "/proc"
)

// fcCCServer lets tests replace the ron server.
type fcCCServer interface {
	RegisterVM(ron.VM)
	UnregisterVM(ron.VM)
	ListenUnixBound(path, uuid string, uid int) error
	CloseUnix(path string) error
}

var _ fcCCServer = (*ron.Server)(nil)

type fcTapAdd struct {
	br   *bridge.Bridge
	done chan error
}

// fcTapAdds holds the bridge port adds in progress, by tap, until
// fcWaitTapAdd collects them.
var fcTapAdds = struct {
	sync.Mutex
	m map[string]fcTapAdd
}{m: map[string]fcTapAdd{}}

type FirecrackerConfig struct {
	// Set the Firecracker binary to use, either a path or the name of a
	// binary in PATH.
	//
	// Note: this configuration only applies to Firecracker-based VMs.
	//
	// Default: "firecracker"
	FirecrackerPath string `config:"firecracker-path" path:"false"`

	// Set the Firecracker jailer binary to use, either a path or the name of
	// a binary in PATH. The jailer and Firecracker must be the same version.
	//
	// Note: this configuration only applies to Firecracker-based VMs.
	//
	// Default: "jailer"
	JailerPath string `config:"firecracker-jailer-path" path:"false"`

	// Enable or disable PCI for the VM's devices (Firecracker's --enable-pci
	// flag). With PCI a VM can have 31 devices instead of 17, but the guest
	// kernel must support PCI.
	//
	// Note: this configuration only applies to Firecracker-based VMs.
	//
	// Default: false
	FirecrackerPCI bool `config:"firecracker-pci"`

	// Enable or disable the virtio entropy device, which gives the guest
	// kernel a source of random numbers.
	//
	// Note: this configuration only applies to Firecracker-based VMs.
	//
	// Default: true
	FirecrackerEntropy bool `config:"firecracker-entropy"`

	// Set the guest CID (context ID) of the VM's vsock device, from 3 to
	// 4294967294. Each VM has its own vsock device, so VMs can share a CID.
	//
	// Note: this configuration only applies to Firecracker-based VMs.
	//
	// Default: 3
	VsockCID uint64 `config:"firecracker-vsock-cid" validate:"validVsockCID"`

	// Restore the VM from a Firecracker snapshot instead of booting it. The
	// value is the filename that was given to vm save, relative to the files
	// directory unless absolute. vm launch loads the snapshot and vm start
	// resumes the VM.
	//
	// Use the same config as the saved VM (<filename>.json has its vcpus,
	// memory, and devices), but replace each writable disk with the copy
	// that vm save wrote: <filename>.hdd for disk 0, and <filename>.hdd<N>
	// for disk N. Leave firecracker-scratch as is, because the scratch disk
	// is restored from <filename>.scratch on its own. For example, for a VM
	// with one writable disk that was saved with "vm save foo bar":
	//
	// 	vm config disk bar.hdd
	// 	vm config firecracker-restore bar
	//
	// Keep vm config kernel set, because after a guest reboot vm start boots
	// the disk with that kernel instead of loading the snapshot again. NIC
	// MACs come from the snapshot unless firecracker-clone is set.
	//
	// A snapshot only loads on the same kind of host (CPU model and host
	// kernel) and with a Firecracker version that reads its snapshot format,
	// which usually changes between Firecracker releases.
	//
	// A restored guest has broken TCP connections, and its clock is behind
	// until something like NTP sets it. VMs restored from the same snapshot
	// also share MACs, IPs, and memory contents, as does the source VM if it
	// is resumed, so do not run two of them on the same VLAN. Use
	// firecracker-clone to give each VM its own MACs and hostname.
	//
	// Note: this configuration only applies to Firecracker-based VMs.
	FirecrackerSnapshotPath string `config:"firecracker-restore" path:"false"`

	// Give a VM restored with firecracker-restore its own identity, so that
	// many VMs can be launched from one snapshot.
	//
	// A clone launches with its NICs disconnected. Once it is started and
	// miniccc connects, minimega uses cc to set the configured MACs and the
	// hostname (the first 63 bytes of the VM name) in the guest, and then
	// connects the NICs to their VLANs. If the guest runs udhcpc, minimega
	// also starts one per NIC, which runs until it has a lease for the new MAC.
	//
	// The clone_identity tag shows the result: pending, ok, or an error. On
	// an error the NICs stay disconnected and vm save refuses the VM, but vm
	// kill and vm start boot it from disk with its NICs connected.
	//
	// Clones need backchannel enabled, miniccc in the guest, and a VM name of
	// 64 bytes or less.
	//
	// Note: this configuration only applies to Firecracker-based VMs.
	//
	// Default: false
	FirecrackerClone bool `config:"firecracker-clone"`

	// Add an empty, unformatted scratch disk as the VM's last disk. The value
	// is its size in bytes, or with a K, M, G, or T suffix (powers of 1024),
	// such as 64M or 1G. The size must be a multiple of 512 bytes. The disk
	// is a sparse file, so it only uses the space that the guest writes, and
	// vm reset-disk empties it again. Unset or 0 means no scratch disk.
	//
	// Note: this configuration only applies to Firecracker-based VMs.
	FirecrackerScratch string `config:"firecracker-scratch" validate:"validFCScratch"`

	// Files to inject into the first disk at launch, handler is not generated
	// by vmconfiger.
	Injects FCInjects `config:"firecracker-inject"`
}

type FirecrackerVM struct {
	*BaseVM           // embed
	KVMConfig         // embed; kernel, initrd, append, and disks
	FirecrackerConfig // embed

	// Host resources that the first launch creates and flush removes.
	// errorDir is set while the instance path is the stand-in directory from
	// createErrorDir.
	dirReady  bool
	errorDir  bool
	aliased   bool
	disks     []fcDisk
	stale     []fcDisk // disks that vm reset-disk could not release
	injected  bool
	kernel    fcCachedFile
	initrd    fcCachedFile
	netns     *bridge.Netns
	mtus      []int
	exportSeq int
	snapGroup string   // key of the VM's snapshot group, if any
	snapACLs  []string // snapshot files with an ACL entry for the VM uid

	// restoring is the snapshot that the current launch is loading. Once
	// restored is set, later launches boot from disk.
	restoring *fcRestore
	restored  bool

	// clone is the identity that a restored clone still waits for, or nil.
	clone *fcClone

	// State of the current VMM. loaded is set while the VMM holds a snapshot
	// that vm start has not resumed yet.
	fcBin   string
	jail    fcJail
	console *fcConsole
	vmmLog  *fcConsole
	vmm     *fcProcess
	client  *fcClient
	loaded  bool
	gen     int // bumped on every launch and flush

	times fcLaunchTimes // of the last launch

	// cc is the ron server from Connect, and ccPath the cc listener of the
	// current jail, or empty.
	cc     fcCCServer
	ccPath string
}

// fcProcess is a jailer process, which execs into the VMM.
type fcProcess struct {
	cmd    *exec.Cmd
	killed atomic.Bool
	exited chan struct{} // closed when the process exits
	done   chan struct{} // closed after the exit is handled

	state *os.ProcessState
	err   error
}

type fcCachedFile struct {
	key, path string
}

var _ VM = (*FirecrackerVM)(nil)

func (old FirecrackerConfig) Copy() FirecrackerConfig {
	res := old

	if old.Injects != nil {
		res.Injects = make(FCInjects, len(old.Injects))
		copy(res.Injects, old.Injects)
	}

	return res
}

func (vm *FirecrackerConfig) String() string {
	var o bytes.Buffer
	w := new(tabwriter.Writer)
	w.Init(&o, 5, 0, 1, ' ', 0)
	fmt.Fprintln(&o, "Firecracker configuration:")
	fmt.Fprintf(w, "Firecracker Path:\t%v\n", vm.FirecrackerPath)
	fmt.Fprintf(w, "Jailer Path:\t%v\n", vm.JailerPath)
	fmt.Fprintf(w, "PCI:\t%v\n", vm.FirecrackerPCI)
	fmt.Fprintf(w, "Entropy:\t%v\n", vm.FirecrackerEntropy)
	fmt.Fprintf(w, "Vsock CID:\t%v\n", vm.VsockCID)
	fmt.Fprintf(w, "Restore:\t%v\n", vm.FirecrackerSnapshotPath)
	fmt.Fprintf(w, "Clone:\t%v\n", vm.FirecrackerClone)
	fmt.Fprintf(w, "Scratch:\t%v\n", vm.FirecrackerScratch)
	fmt.Fprintf(w, "Injects:\t%v\n", vm.Injects)
	w.Flush()
	fmt.Fprintln(&o)
	return o.String()
}

func validVsockCID(_ VMConfig, cid uint64) error {
	if cid < MinVsockCID || cid > MaxVsockCID {
		return fmt.Errorf("firecracker-vsock-cid must be in range %d-%d", MinVsockCID, MaxVsockCID)
	}

	return nil
}

func NewFirecracker(name, namespace string, config VMConfig) (*FirecrackerVM, error) {
	vm := new(FirecrackerVM)

	var err error
	vm.BaseVM, err = NewBaseVM(name, namespace, config)
	if err != nil {
		return nil, err
	}

	vm.Type = FIRECRACKER

	vm.KVMConfig = config.KVMConfig.Copy()
	vm.FirecrackerConfig = config.FirecrackerConfig.Copy()

	return vm, nil
}

func (vm *FirecrackerVM) Copy() VM {
	vm.lock.Lock()
	defer vm.lock.Unlock()

	return vm.copyNoLock()
}

func (vm *FirecrackerVM) copyNoLock() VM {
	vm2 := new(FirecrackerVM)

	*vm2 = *vm

	vm2.BaseVM = vm.BaseVM.copy()
	vm2.KVMConfig = vm.KVMConfig.Copy()
	vm2.FirecrackerConfig = vm.FirecrackerConfig.Copy()
	vm2.disks = append([]fcDisk(nil), vm.disks...)
	vm2.mtus = append([]int(nil), vm.mtus...)
	vm2.snapACLs = append([]string(nil), vm.snapACLs...)
	if vm.clone != nil {
		vm2.clone = vm.clone.copy()
	}

	return vm2
}

// fcInstanceDir is the directory that <base>/<ID> links to.
func fcInstanceDir(vmID int) string {
	return filepath.Join(fcResolve(*f_firecrackerDir), "vm", strconv.Itoa(vmID))
}

// fcCheckHostDefault returns the paths of the Firecracker and jailer binaries.
func fcCheckHostDefault(fcPath, jailerPath string) (string, string, error) {
	fc, jailer, err := fcCheckBinaries(fcPath, jailerPath)
	if err != nil {
		return "", "", err
	}

	if p := fcCheckDir(*f_firecrackerDir).Problems(); len(p) > 0 {
		return "", "", fmt.Errorf("firecracker directory: %v", strings.Join(p, "; "))
	}

	if err := fcEnsureParentCgroup(); err != nil {
		return "", "", err
	}

	return fc.Path, jailer.Path, nil
}

// fcCreateTapDefault creates the links for a NIC in ns and starts adding the
// host end to the bridge, except on DisconnectedVLAN. The add can block on the
// OVS batcher, so launch collects it with fcWaitTapAdd after the network stage.
func fcCreateTapDefault(nic NetConfig, ns *bridge.Netns, index, uid int) (string, int, error) {
	br, err := getBridge(nic.Bridge)
	if err != nil {
		return "", 0, fmt.Errorf("unable to get bridge %v: %v", nic.Bridge, err)
	}

	tap, mtu, err := br.CreateNetnsLinks(ns, nic.MAC, nic.VLAN, index, uid)
	if err != nil {
		return "", 0, err
	}
	if nic.VLAN == DisconnectedVLAN {
		return tap, mtu, nil
	}

	fcStartTapAdd(br, tap, nic)

	return tap, mtu, nil
}

func fcStartTapAdd(br *bridge.Bridge, tap string, nic NetConfig) {
	add := fcTapAdd{br: br, done: make(chan error, 1)}
	fcTapAdds.Lock()
	fcTapAdds.m[tap] = add
	fcTapAdds.Unlock()

	go func() { add.done <- br.AddNetnsTap(tap, nic.MAC, nic.VLAN) }()
}

// fcWaitTapAdd returns nil if no add was started for tap. After a successful
// add it records the VM as the owner of the tap, so that namespace captures
// include it.
func fcWaitTapAdd(tap, namespace, vm string) error {
	fcTapAdds.Lock()
	add, ok := fcTapAdds.m[tap]
	delete(fcTapAdds.m, tap)
	fcTapAdds.Unlock()

	if !ok {
		return nil
	}

	if err := <-add.done; err != nil {
		return err
	}
	add.br.SetTapOwner(tap, namespace, vm)

	return nil
}

func fcDestroyTapDefault(nic NetConfig) error {
	if nic.VLAN == DisconnectedVLAN {
		return bridge.DeleteLink(nic.Tap)
	}

	br, err := getBridge(nic.Bridge)
	if err != nil {
		return err
	}

	return br.DestroyNetnsTap(nic.Tap)
}

func fcCacheBootFile(src string, vmID int) (fcCachedFile, error) {
	key, path, err := fcCache.get(src, "raw", vmID)
	if err != nil {
		return fcCachedFile{}, err
	}

	// The VMM reads the hard link in the jail as the VM uid.
	if err := os.Chmod(path, 0444); err != nil {
		fcCache.removeUser(key, vmID)
		return fcCachedFile{}, err
	}

	return fcCachedFile{key: key, path: path}, nil
}

func (vm *FirecrackerVM) Launch() error {
	defer vm.lock.Unlock()

	return vm.launch(true)
}

func (vm *FirecrackerVM) launchTimes() fcLaunchTimes {
	vm.lock.Lock()
	defer vm.lock.Unlock()

	return vm.times
}

// launch only changes the VM state on an error. The caller should hold the
// VM's lock.
func (vm *FirecrackerVM) launch(first bool) error {
	st := fcGetStages()

	var t fcLaunchTimes
	defer func() {
		vm.times = t
		log.Debug("vm %v launch times: %v", vm.ID, t)
	}()

	if first {
		start := time.Now()
		st.inflight.acquire()
		t.Admit = time.Since(start)
		defer st.inflight.release()
	}

	log.Info("launching vm: %v", vm.ID)

	if !vm.dirReady {
		if err := vm.createInstanceDir(); err != nil {
			// The VM needs an instance path to enter ERROR and be flushed.
			if err2 := vm.createErrorDir(); err2 != nil {
				vm.State = VM_ERROR
				return fmt.Errorf("unable to create VM dir: %v", err)
			}
			if err2 := vm.aliasInstancePath(); err2 != nil {
				log.Error("vm %v: createInstancePathAlias: %v", vm.ID, err2)
			}
			return vm.setErrorf("unable to create VM dir: %v", err)
		}

		if err := vm.aliasInstancePath(); err != nil {
			return vm.setErrorf("createInstancePathAlias: %v", err)
		}

		vm.dirReady = true
	}

	mustWrite(vm.path("name"), vm.Name)

	cfg := VMConfig{BaseConfig: vm.BaseConfig, KVMConfig: vm.KVMConfig, FirecrackerConfig: vm.FirecrackerConfig}

	warnings, err := fcValidateConfig(vm.Name, cfg)
	for _, w := range warnings {
		log.Warn("%v", w)
	}
	if err != nil {
		return vm.setErrorf("%v", err)
	}
	if len(vm.Injects) > 0 && len(vm.Disks) == 0 {
		return vm.setErrorf("vm config firecracker-inject needs a disk")
	}

	fcBin, jailerBin, err := fcCheckHost(vm.FirecrackerPath, vm.JailerPath)
	if err != nil {
		return vm.setErrorf("%v", err)
	}
	vm.fcBin = fcBin

	if vm.FirecrackerSnapshotPath != "" && !vm.restored {
		r, err := vm.checkRestore(cfg, fcBin)
		if err != nil {
			return vm.setErrorf("%v", err)
		}

		vm.restoring = r
		defer func() {
			r.release()
			vm.restoring = nil
		}()

		if vm.FirecrackerClone {
			vm.holdClone(r.macs)
		}
	} else if c := vm.clone; c != nil {
		// A relaunch boots from disk, so the guest gets the configured MACs.
		vm.clone = nil
		vm.releaseClone(c)
	}

	if fcIsBeaconName(vm.Name) {
		log.Info(fcBeaconMessage)
	}

	if err := vm.prepare(st, &t); err != nil {
		return vm.setErrorf("%v", err)
	}

	err = st.vmm.run(&t.VMM, func() error {
		return fcStartVMMFn(vm, cfg, fcBin, jailerBin)
	})
	if err != nil {
		return vm.setErrorf("%v", err)
	}

	if vm.restoring != nil {
		log.Info("vm %v: loaded snapshot %v, resume with vm start", vm.ID, vm.restoring.prefix)
		vm.restored = true
	}

	return nil
}

func (vm *FirecrackerVM) createInstanceDir() error {
	dir := fcInstanceDir(vm.ID)
	if err := os.MkdirAll(dir, os.FileMode(0700)); err != nil {
		return err
	}
	if err := fcMarkInstanceDir(dir); err != nil {
		return err
	}

	if err := os.MkdirAll(filepath.Dir(vm.instancePath), os.FileMode(0700)); err != nil {
		return err
	}

	return vm.linkInstancePath(dir)
}

// linkInstancePath replaces a stale link or the directory from createErrorDir.
// Anything else is an error, since a directory could hold the files of a VM
// from an earlier run.
func (vm *FirecrackerVM) linkInstancePath(dir string) error {
	err := os.Symlink(dir, vm.instancePath)
	if !errors.Is(err, os.ErrExist) {
		return err
	}

	if vm.errorDir {
		for _, name := range []string{"state", "config", fcMarkerFile} {
			if err := os.Remove(vm.path(name)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	} else if !fcStaleLink(vm.instancePath, dir) {
		return err
	}

	if err := os.Remove(vm.instancePath); err != nil {
		return err
	}
	vm.errorDir = false

	return os.Symlink(dir, vm.instancePath)
}

// fcStaleLink returns true if path is a link to dir or a dangling link.
func fcStaleLink(path, dir string) bool {
	if fi, err := os.Lstat(path); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		return false
	}

	target, err := os.Stat(path)
	if err != nil {
		return errors.Is(err, os.ErrNotExist)
	}

	want, err := os.Stat(dir)
	return err == nil && os.SameFile(target, want)
}

// createErrorDir creates a plain directory at the instance path, for a VM
// whose instance directory could not be created.
func (vm *FirecrackerVM) createErrorDir() error {
	if fi, err := os.Stat(vm.instancePath); err == nil && fi.IsDir() {
		return nil
	}

	if err := os.MkdirAll(filepath.Dir(vm.instancePath), os.FileMode(0700)); err != nil {
		return err
	}
	if err := os.Mkdir(vm.instancePath, os.FileMode(0700)); err != nil {
		return err
	}
	vm.errorDir = true

	return fcMarkInstanceDir(vm.instancePath)
}

func (vm *FirecrackerVM) aliasInstancePath() error {
	if vm.aliased {
		return nil
	}

	if err := vm.createInstancePathAlias(); err != nil {
		return err
	}
	vm.aliased = true

	return nil
}

// prepare creates whatever is still missing of the disks, boot files, netns,
// and taps. Flush removes them.
func (vm *FirecrackerVM) prepare(st *fcLaunchStages, t *fcLaunchTimes) error {
	if err := st.disk.runIf(!vm.filesReady(), &t.Disk, vm.prepareFiles); err != nil {
		return err
	}

	var created []int
	err := st.network.runIf(!vm.networkReady(), &t.Network, func() (err error) {
		created, err = vm.createLinks()
		return err
	})

	start := time.Now()
	if err2 := vm.addTaps(created); err == nil {
		err = err2
	}
	t.Bridge = time.Since(start)
	if err != nil {
		return err
	}

	if len(vm.Networks) > 0 {
		if err := vm.writeTaps(); err != nil {
			return fmt.Errorf("unable to write taps: %v", err)
		}
	}

	return nil
}

// filesReady returns true if prepareFiles has nothing left to do.
func (vm *FirecrackerVM) filesReady() bool {
	want := len(vm.Disks)
	if size, err := fcParseSize(vm.FirecrackerScratch); err != nil {
		return false
	} else if size > 0 {
		want++
	}

	switch {
	case len(vm.disks) < want, vm.kernel.key == "", vm.InitrdPath != "" && vm.initrd.key == "":
		return false
	case !vm.injected && vm.Snapshot && len(vm.Injects) > 0:
		return false
	}

	return true
}

// networkReady returns true if createLinks has nothing left to do.
func (vm *FirecrackerVM) networkReady() bool {
	if vm.netns == nil {
		return false
	}

	for _, nic := range vm.Networks {
		if nic.Tap == "" {
			return false
		}
	}

	return true
}

func (vm *FirecrackerVM) prepareFiles() error {
	if err := vm.prepareDisks(); err != nil {
		return err
	}

	if vm.kernel.key == "" {
		f, err := fcCacheBootFile(vm.KernelPath, vm.ID)
		if err != nil {
			return fmt.Errorf("unable to cache kernel: %v", err)
		}
		vm.kernel = f
	}

	if vm.InitrdPath != "" && vm.initrd.key == "" {
		f, err := fcCacheBootFile(vm.InitrdPath, vm.ID)
		if err != nil {
			return fmt.Errorf("unable to cache initrd: %v", err)
		}
		vm.initrd = f
	}

	return nil
}

// createLinks returns the indexes of the NICs that it gave a tap.
func (vm *FirecrackerVM) createLinks() ([]int, error) {
	if vm.netns == nil {
		ns, err := fcCreateNetns()
		if err != nil {
			return nil, err
		}
		vm.netns = ns
	}

	if len(vm.mtus) != len(vm.Networks) {
		vm.mtus = make([]int, len(vm.Networks))
	}

	uid := fcVMUID(vm.ID)

	var created []int
	for i := range vm.Networks {
		nic := &vm.Networks[i]
		if nic.Tap != "" {
			continue
		}

		tap, mtu, err := fcCreateTap(*nic, vm.netns, i, uid)
		if err != nil {
			return created, fmt.Errorf("unable to create tap %v: %v", i, err)
		}

		nic.Tap = tap
		vm.mtus[i] = mtu
		created = append(created, i)
	}

	return created, nil
}

// addTaps waits for the bridge port adds of the NICs from createLinks. If an
// add fails, the bridge deletes the links, so the NIC is left without a tap.
func (vm *FirecrackerVM) addTaps(created []int) error {
	var errs []error
	for _, i := range created {
		nic := &vm.Networks[i]
		if err := fcWaitTapAdd(nic.Tap, vm.Namespace, vm.Name); err != nil {
			errs = append(errs, fmt.Errorf("unable to create tap %v: %v", i, err))
			nic.Tap = ""
		}
	}

	return errors.Join(errs...)
}

func (vm *FirecrackerVM) prepareDisks() error {
	dir := fcInstanceDir(vm.ID)
	uid := fcVMUID(vm.ID)

	for i := len(vm.disks); i < len(vm.Disks); i++ {
		d, err := fcPrepareDiskFn(dir, i, vm.Disks[i], vm.Snapshot, vm.ID, uid)
		if err != nil {
			return fmt.Errorf("unable to prepare disk %v: %v", i, err)
		}
		vm.disks = append(vm.disks, d)
	}

	size, err := fcParseSize(vm.FirecrackerScratch)
	if err != nil {
		return fmt.Errorf("firecracker-scratch: %v", err)
	}
	if size > 0 && len(vm.disks) == len(vm.Disks) {
		var d fcDisk
		if vm.restoring != nil && vm.restoring.scratch != "" {
			d, err = fcRestoreScratch(dir, vm.restoring.scratch, uid)
		} else {
			d, err = fcPrepareScratch(dir, size, uid)
		}
		if err != nil {
			return err
		}
		vm.disks = append(vm.disks, d)
	}

	if !vm.injected && vm.Snapshot && len(vm.Injects) > 0 {
		fcLaunchSem.Acquire()
		err := fcApplyInjectsFn(vm.disks[0].HostPath, vm.Injects)
		fcLaunchSem.Release()
		if err != nil {
			return err
		}
		vm.injected = true
	}

	return nil
}

// startVMM replaces the current VMM with a new one in a new jail.
func (vm *FirecrackerVM) startVMM(cfg VMConfig, fcBin, jailerBin string) error {
	vm.stopVMM()
	vm.stopConsole()
	vm.stopCCListener()
	vm.loaded = false

	vm.gen++
	gen := vm.gen

	dir := fcInstanceDir(vm.ID)
	uid := fcVMUID(vm.ID)

	devices, _, _ := fcDeviceCount(cfg)
	bootArgs, rootIndex, err := fcBootArgs(vm.Append, len(vm.Disks), devices, vm.FirecrackerPCI)
	if err != nil {
		return err
	}

	gid := uid
	if r := vm.restoring; r != nil {
		if gid, err = vm.grantSnapshotRead(r); err != nil {
			return err
		}
	}

	j := newFCJail(vm.ID, fcBin)
	j.GID = gid
	vm.jail = j

	if err := fcCheckSocketPath(j.HostPath("/api.sock")); err != nil {
		return err
	}
	if vm.Backchannel {
		if err := fcCheckSocketPath(j.CCSocket()); err != nil {
			return err
		}
	}

	if err := j.Prepare(); err != nil {
		return err
	}

	fail := func(err error) error {
		vm.stopConsole()
		vm.stopCCListener()
		if err2 := j.Destroy(); err2 != nil {
			log.Error("vm %v: remove jail: %v", vm.ID, err2)
		}
		return err
	}

	for i, d := range vm.disks {
		if _, err := j.Link(d.HostPath, "/"+fcDriveID(i, d)); err != nil {
			return fail(err)
		}
	}

	if _, err := j.Link(vm.kernel.path, "/vmlinux"); err != nil {
		return fail(err)
	}
	if vm.initrd.path != "" {
		if _, err := j.Link(vm.initrd.path, "/initrd"); err != nil {
			return fail(err)
		}
	}

	if r := vm.restoring; r != nil {
		for _, l := range [][2]string{{r.state, fcRestoreState}, {r.mem, fcRestoreMem}} {
			if _, err := j.Link(l[0], l[1]); err != nil {
				return fail(err)
			}
		}
		r.release()
	}

	logFIFO := j.HostPath("/firecracker.log")
	if err := fcMakeConsoleFIFO(logFIFO, uid); err != nil {
		return fail(err)
	}
	if vm.vmmLog == nil {
		vm.vmmLog = &fcConsole{Label: "firecracker log"}
	}
	if err := vm.vmmLog.Start(logFIFO, filepath.Join(dir, "firecracker.log"), fcLogMaxBytes); err != nil {
		return fail(fmt.Errorf("unable to start firecracker log reader: %v", err))
	}

	fifo := j.HostPath("/console.fifo")
	if err := fcMakeConsoleFIFO(fifo, uid); err != nil {
		return fail(err)
	}
	if vm.console == nil {
		vm.console = &fcConsole{}
	}
	if err := vm.console.Start(fifo, filepath.Join(dir, "console.log"), fcConsoleMaxBytes); err != nil {
		return fail(fmt.Errorf("unable to start console reader: %v", err))
	}

	if err := vm.startCCListener(j); err != nil {
		return fail(err)
	}

	jailerLog, err := os.OpenFile(filepath.Join(dir, "jailer.log"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return fail(fmt.Errorf("unable to create jailer log: %v", err))
	}

	// The jailer opens the netns through the fd that minimega holds.
	args := fcJailerArgs(j, fcBin, vm.netns.Path(), hostCgroupVersion, vm.FirecrackerPCI)
	log.Debug("vm %v jailer args: %q", vm.ID, args)

	cmd := fcJailerCommand(jailerBin, args)
	cmd.Stdout = jailerLog
	cmd.Stderr = jailerLog

	err = cmd.Start()
	jailerLog.Close()
	if err != nil {
		return fail(fmt.Errorf("unable to start jailer: %v", err))
	}

	vm.Pid = cmd.Process.Pid
	log.Debug("vm %v has pid %v", vm.ID, vm.Pid)

	if err := fcResetOOMScore(vm.Pid); err != nil {
		log.Warn("vm %v: unable to reset oom_score_adj: %v", vm.ID, err)
	}

	p := &fcProcess{
		cmd:    cmd,
		exited: make(chan struct{}),
		done:   make(chan struct{}),
	}
	vm.vmm = p
	vm.waitForExit(p, gen)

	c := newFCClient(j.HostPath("/api.sock"))

	ctx, cancel := context.WithTimeout(context.Background(), fcSocketTimeout)
	go func() {
		select {
		case <-p.exited:
			cancel()
		case <-ctx.Done():
		}
	}()
	err = c.WaitForSocket(ctx)
	cancel()

	if err != nil {
		select {
		case <-p.exited:
			_, msg := vm.classifyExit(p)
			if msg == "" {
				msg = fmt.Sprintf("firecracker exited with %v", p.state)
			}
			return fmt.Errorf("firecracker exited before its API socket was ready: %v", msg)
		default:
		}

		vm.stopVMM()
		return err
	}

	if vm.restoring != nil {
		err = vm.configureRestore(c, vm.restoring)
	} else {
		err = vm.configure(c, bootArgs, rootIndex)
	}
	if err != nil {
		vm.stopVMM()
		return err
	}

	vm.client = c
	vm.loaded = vm.restoring != nil
	vm.waitToKill(p, vm.kill)

	return nil
}

func (vm *FirecrackerVM) configure(c *fcClient, bootArgs string, rootIndex int) error {
	if err := c.PutLogger("/firecracker.log", "Info"); err != nil {
		return err
	}

	if err := c.PutMachineConfig(int(vm.VCPUs), int(vm.Memory)); err != nil {
		return err
	}

	initrd := ""
	if vm.initrd.path != "" {
		initrd = "/initrd"
	}
	if err := c.PutBootSource("/vmlinux", initrd, bootArgs); err != nil {
		return err
	}

	for i, d := range vm.disks {
		id := fcDriveID(i, d)
		if err := c.PutDrive(id, "/"+id, i == rootIndex && !d.Scratch, d.ReadOnly, d.CacheType); err != nil {
			return err
		}
	}

	for i, nic := range vm.Networks {
		if err := c.PutNetworkInterface(fmt.Sprintf("eth%d", i), fmt.Sprintf("fc%d", i), nic.MAC, vm.mtus[i]); err != nil {
			return err
		}
	}

	if vm.Backchannel {
		if err := c.PutVsock(uint32(vm.VsockCID), fcVsockUDS); err != nil {
			return err
		}
	}

	if vm.FirecrackerEntropy {
		if err := c.PutEntropy(); err != nil {
			return err
		}
	}

	return c.PutSerial("/console.fifo")
}

// fcResetOOMScore keeps a VMM from inheriting minimega's oom_score_adj.
func fcResetOOMScore(pid int) error {
	f, err := os.OpenFile(filepath.Join(fcProcDir, strconv.Itoa(pid), "oom_score_adj"), os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		return err
	}

	if _, err := f.WriteString("0"); err != nil {
		f.Close()
		return err
	}

	return f.Close()
}

// CCSocket returns the host path of the cc listener in the jail. When the
// guest dials vsock CID 2 on port fcCCPort, the VMM connects to this socket.
func (j fcJail) CCSocket() string {
	return j.HostPath(fmt.Sprintf("%v_%d", fcVsockUDS, fcCCPort))
}

// startCCListener creates the cc listener in jail j, unless one exists. The
// VM's uid owns the socket, so only this VM's VMM can connect to it.
//
// LOCK: Assumes vm.lock is held. ListenUnixBound takes only the ron listener
// lock and never calls back into the VM, so it is safe under vm.lock.
func (vm *FirecrackerVM) startCCListener(j fcJail) error {
	if !vm.Backchannel || vm.cc == nil || vm.ccPath != "" {
		return nil
	}

	p := j.CCSocket()
	if err := vm.cc.ListenUnixBound(p, vm.UUID, j.UID); err != nil {
		return fmt.Errorf("unable to create cc listener: %v", err)
	}
	vm.ccPath = p

	return nil
}

// stopCCListener closes the cc listener of the current jail and the cc
// connections on it.
//
// LOCK: Assumes vm.lock is held. CloseUnix takes only the ron listener and
// accept locks and never calls back into the VM, so it is safe under vm.lock.
func (vm *FirecrackerVM) stopCCListener() {
	if vm.ccPath == "" {
		return
	}

	if err := vm.cc.CloseUnix(vm.ccPath); err != nil {
		log.Error("vm %v: close cc listener: %v", vm.ID, err)
	}
	vm.ccPath = ""
}

// stopVMM kills the VMM and waits for it to exit. The caller holds vm.lock,
// so the exit handler runs after the caller releases it.
func (vm *FirecrackerVM) stopVMM() {
	p := vm.vmm
	if p == nil {
		return
	}

	select {
	case <-p.exited:
		return
	default:
	}

	p.killed.Store(true)
	if err := p.cmd.Process.Kill(); err != nil {
		log.Debug("vm %v: kill: %v", vm.ID, err)
	}
	<-p.exited
}

func (vm *FirecrackerVM) stopConsole() {
	if vm.console != nil {
		vm.console.Stop()
	}
	if vm.vmmLog != nil {
		vm.vmmLog.Stop()
	}
}

func (vm *FirecrackerVM) classifyExit(p *fcProcess) (VMState, string) {
	dir := fcInstanceDir(vm.ID)

	fcLog, _ := fcTail(filepath.Join(dir, "firecracker.log"), fcTailBytes)
	if len(bytes.TrimSpace(fcLog)) == 0 {
		fcLog, _ = fcTail(filepath.Join(dir, "jailer.log"), fcTailBytes)
	}

	return fcClassifyExit(p.state, p.err, p.killed.Load(), vm.console.Tail(), fcLog)
}

// waitForExit cleans up after p exits and sets the VM state, unless a later
// launch or a flush has replaced p.
func (vm *FirecrackerVM) waitForExit(p *fcProcess, gen int) {
	go func() {
		defer close(p.done)

		p.err = p.cmd.Wait()
		p.state = p.cmd.ProcessState
		close(p.exited)

		vm.lock.Lock()
		defer vm.lock.Unlock()

		if vm.gen != gen {
			return
		}

		vm.stopConsole()

		state, msg := vm.classifyExit(p)

		vm.stopCCListener()
		if err := vm.jail.Destroy(); err != nil {
			log.Error("vm %v: remove jail: %v", vm.ID, err)
		}
		vm.client = nil

		if state == VM_ERROR {
			vm.setErrorf("%v", msg)
		} else if vm.State != VM_ERROR {
			vm.setState(VM_QUIT)
		}
	}()
}

// waitToKill kills p when kill closes, and signals vm.cond after the exit is
// handled.
func (vm *FirecrackerVM) waitToKill(p *fcProcess, kill chan bool) {
	go func() {
		defer vm.cond.Signal()

		select {
		case <-p.done:
			log.Info("VM %v exited", vm.ID)
		case <-kill:
			log.Info("Killing VM %v", vm.ID)
			p.killed.Store(true)
			if err := p.cmd.Process.Kill(); err != nil {
				log.Debug("vm %v: kill: %v", vm.ID, err)
			}
			<-p.done
		}
	}()
}

func (vm *FirecrackerVM) Recover(string, int) error {
	defer vm.lock.Unlock()

	return errors.New("recovery is not supported for firecracker VMs")
}

// fcStartSem limits concurrent InstanceStart requests to
// -firecracker-start-parallel. Without it, the last requests of a large "vm
// start all" time out.
var fcStartSem = fcSemaphore{size: fcStartParallel}

// fcStartTimeout is longer than the API timeout, because InstanceStart
// competes for host CPU with the guests that are already booting.
var fcStartTimeout = 60 * time.Second

func fcInstanceStart(c *fcClient) error {
	fcStartSem.Acquire()
	defer fcStartSem.Release()

	ctx, cancel := context.WithTimeout(context.Background(), fcStartTimeout)
	defer cancel()

	return c.ActionContext(ctx, "InstanceStart")
}

func (vm *FirecrackerVM) Start() error {
	vm.lock.Lock()
	defer vm.lock.Unlock()

	switch vm.State {
	case VM_RUNNING:
		return nil
	case VM_PAUSED:
		log.Info("resuming VM: %v", vm.ID)
		if err := vm.client.PatchVMState("Resumed"); err != nil {
			return vm.setErrorf("unable to resume: %v", err)
		}

		vm.setState(VM_RUNNING)
		return nil
	case VM_QUIT, VM_ERROR:
		log.Info("relaunching VM: %v", vm.ID)

		// Create a new channel since we closed the other one to indicate that
		// the VM should quit.
		vm.kill = make(chan bool)

		// launch handles setting the VM to error state
		if err := vm.launch(false); err != nil {
			return err
		}
	}

	if vm.client == nil {
		return vm.setErrorf("unable to start: no firecracker VMM")
	}

	// A loaded snapshot is paused and needs a resume. InstanceStart only boots.
	if vm.loaded {
		log.Info("resuming restored VM: %v", vm.ID)
		if err := vm.client.PatchVMState("Resumed"); err != nil {
			vm.stopVMM()
			return vm.setErrorf("unable to resume: %v", err)
		}

		vm.loaded = false
		vm.setState(VM_RUNNING)
		vm.startCloneIdentity()
		return nil
	}

	log.Info("starting VM: %v", vm.ID)
	if err := fcInstanceStart(vm.client); err != nil {
		vm.stopVMM()
		return vm.setErrorf("unable to start: %v", err)
	}

	vm.setState(VM_RUNNING)

	return nil
}

func (vm *FirecrackerVM) Stop() error {
	vm.lock.Lock()
	defer vm.lock.Unlock()

	if vm.State != VM_RUNNING {
		return vmNotRunning(vm.Name)
	}

	log.Info("stopping VM: %v", vm.ID)
	if err := vm.client.PatchVMState("Paused"); err != nil {
		return vm.setErrorf("unable to pause: %v", err)
	}

	vm.setState(VM_PAUSED)

	return nil
}

// Flush removes the jail, the disks, the taps, the netns, and the instance
// directory. It logs errors and continues.
func (vm *FirecrackerVM) Flush() error {
	vm.lock.Lock()
	defer vm.lock.Unlock()

	vm.gen++
	vm.stopVMM()
	vm.stopConsole()
	vm.stopCCListener()
	vm.client = nil

	if vm.jail.ID != "" {
		if err := vm.jail.Destroy(); err != nil {
			log.Error("vm %v: remove jail: %v", vm.ID, err)
		}
	}

	for i, d := range append(vm.disks, vm.stale...) {
		if err := fcReleaseDiskFn(&d); err != nil {
			log.Error("vm %v: release disk %v: %v", vm.ID, i, err)
		}
	}
	vm.disks, vm.stale = nil, nil

	vm.revokeSnapshotRead()

	for _, f := range []fcCachedFile{vm.kernel, vm.initrd} {
		if f.key != "" {
			fcCache.removeUser(f.key, vm.ID)
		}
	}
	vm.kernel, vm.initrd = fcCachedFile{}, fcCachedFile{}

	for _, nic := range vm.Networks {
		if nic.Tap == "" {
			continue
		}

		if err := fcDestroyTap(nic); err != nil {
			log.Error("leaked tap %v: %v", nic.Tap, err)
		}
	}

	if vm.netns != nil {
		if err := fcCloseNetns(vm.netns); err != nil {
			log.Error("vm %v: close netns: %v", vm.ID, err)
		}
		vm.netns = nil
	}

	// A failed launch can leave the directory behind with dirReady false.
	if err := os.RemoveAll(fcInstanceDir(vm.ID)); err != nil {
		log.Error("vm %v: remove instance directory: %v", vm.ID, err)
	}
	vm.dirReady, vm.errorDir, vm.aliased = false, false, false

	fcExports.remove(vm.ID)
	fcSaves.remove(vm.ID)

	return vm.BaseVM.Flush()
}

func (vm *FirecrackerVM) String() string {
	return fmt.Sprintf("%s:%d:firecracker", hostname, vm.ID)
}

func (vm *FirecrackerVM) Info(field string) (string, error) {
	if v, err := vm.BaseVM.Info(field); err == nil {
		return v, nil
	}

	vm.lock.Lock()
	defer vm.lock.Unlock()

	if field == "console" {
		return vm.path("console.log"), nil
	}

	if v, err := vm.FirecrackerConfig.Info(field); err == nil {
		return v, nil
	}

	return vm.KVMConfig.Info(field)
}

func (vm *FirecrackerVM) Conflicts(vm2 VM) error {
	switch vm2 := vm2.(type) {
	case *FirecrackerVM:
		if err := vm.conflictsDisks(vm2.Disks, vm2.Snapshot); err != nil {
			return err
		}
		return vm.BaseVM.conflicts(vm2.BaseVM)
	case *KvmVM:
		if err := vm.conflictsDisks(vm2.Disks, vm2.Snapshot); err != nil {
			return err
		}
		return vm.BaseVM.conflicts(vm2.BaseVM)
	case *ContainerVM:
		return vm.BaseVM.conflicts(vm2.BaseVM)
	case *AndroidVM:
		if err := vm.conflictsDisks(vm2.Disks, vm2.Snapshot); err != nil {
			return err
		}
		return vm.BaseVM.conflicts(vm2.BaseVM)
	}

	return errors.New("unknown VM type")
}

func fcWritesDisk(snapshot bool, d DiskConfig) bool {
	return !snapshot && !d.ReadOnly
}

// conflictsDisks returns an error if vm and a VM with these disks share an
// image that either of them writes to.
func (vm *FirecrackerVM) conflictsDisks(disks DiskConfigs, snapshot bool) error {
	for _, d := range vm.Disks {
		for _, d2 := range disks {
			if d.Path == d2.Path && (fcWritesDisk(vm.Snapshot, d) || fcWritesDisk(snapshot, d2)) {
				return fmt.Errorf("disk conflict with firecracker vm %v: %v", vm.Name, d)
			}
		}
	}

	return nil
}

func (vm *FirecrackerVM) Screenshot(size int) ([]byte, error) {
	return nil, errors.New("screenshots are not supported for firecracker VMs")
}

func (vm *FirecrackerVM) Connect(cc *ron.Server) error {
	return vm.connectCC(cc)
}

func (vm *FirecrackerVM) Disconnect(cc *ron.Server) error {
	return vm.disconnectCC(cc)
}

// connectCC also creates the cc listener for the first boot, because the
// namespace only calls Connect after Start. A relaunch creates it before
// boot.
func (vm *FirecrackerVM) connectCC(cc fcCCServer) error {
	if !vm.Backchannel {
		return nil
	}

	vm.lock.Lock()
	known := vm.cc == cc
	vm.lock.Unlock()

	// RegisterVM takes the ron client lock, which comes before vm.lock.
	if !known {
		cc.RegisterVM(vm)
	}

	vm.lock.Lock()
	defer vm.lock.Unlock()

	vm.cc = cc
	if vm.client == nil {
		return nil
	}

	return vm.startCCListener(vm.jail)
}

func (vm *FirecrackerVM) disconnectCC(cc fcCCServer) error {
	if !vm.Backchannel {
		return nil
	}

	vm.lock.Lock()
	vm.stopCCListener()
	vm.cc = nil
	vm.lock.Unlock()

	cc.UnregisterVM(vm)

	return nil
}

func (vm *FirecrackerVM) ProcStats() (map[int]*ProcStats, error) {
	if vm.Pid <= 0 {
		return nil, errors.New("firecracker VM has no PID")
	}

	p, err := GetProcStats(vm.Pid)
	if err != nil {
		return nil, err
	}

	return map[int]*ProcStats{vm.Pid: p}, nil
}

func (vm *FirecrackerVM) WriteConfig(w io.Writer) error {
	if err := vm.BaseConfig.WriteConfig(w); err != nil {
		return err
	}

	if err := vm.KVMConfig.WriteConfig(w); err != nil {
		return err
	}

	return vm.FirecrackerConfig.WriteConfig(w)
}
