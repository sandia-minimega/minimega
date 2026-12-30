// Copyright (2012) Sandia Corporation.
// Under the terms of Contract DE-AC04-94AL85000 with Sandia Corporation,
// the U.S. Government retains certain rights in this software.

package main

import (
	"bufio"
	"encoding/gob"
	"errors"
	"fmt"
	"io"
	"io/ioutil"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/bridge"
	"github.com/sandia-minimega/minimega/v2/internal/ron"
	"github.com/sandia-minimega/minimega/v2/internal/vlans"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

var vmID *Counter // channel of new VM IDs, shared across namespaces

type VMType int

const (
	_ VMType = iota
	KVM
	CONTAINER
	ANDROID
)

type VM interface {
	GetID() int           // GetID returns the VM's per-host unique ID
	GetPID() int          // GetPID returns the VM's PID
	GetName() string      // GetName returns the VM's per-host unique name
	GetNamespace() string // GetNamespace returns the VM's namespace name
	GetHost() string      // GetHost returns the hostname that the VM is running on
	GetState() VMState
	GetType() VMType
	GetInstancePath() string
	GetUUID() string
	GetCPUs() uint64
	GetMem() uint64
	GetCoschedule() int

	GetNetwork(i int) (NetConfig, error) // GetNetwork returns the ith NetConfigs associated with the vm.
	GetNetworks() []NetConfig            // GetNetworks returns an ordered, deep copy of the NetConfigs associated with the vm.

	GetBonds() []BondConfig    // GetBonds returns an ordered, deep copy of the BondConfigs associated with the vm.
	AddBond(*BondConfig) error // AddBond creates a new bond for the VM per the provided BondConfig.
	ClearBond(string) error    // ClearBond deletes bond for the VM.

	// Lifecycle functions
	Launch() error
	Kill() error
	Start() error
	Stop() error
	Flush() error
	Recover(string, int) error

	String() string
	Info(string) (string, error)

	Screenshot(int) ([]byte, error)

	Tag(string) string          // Tag gets the value of the given tag
	SetTag(string, string)      // SetTag updates the given tag
	GetTags() map[string]string // GetTags returns a copy of the tags
	ClearTag(string)            // ClearTag deletes one or all tags

	// Conflicts checks whether the VMs have conflicting configs. Called
	// when we create a VM but before adding it to the list of VMs.
	Conflicts(VM) error

	SetCCActive(bool)
	HasCC() bool
	Connect(*ron.Server) error
	Disconnect(*ron.Server) error

	UpdateNetworks()

	// updateVLANAliases replaces the alias of each network whose alias no
	// longer resolves to its VLAN. It returns true if it replaced one.
	updateVLANAliases() bool

	// NetworkConnect updates the VM's config to reflect that it has been
	// connected to the specified VLAN and Bridge.
	NetworkConnect(int, int, string) error

	// NetworkDisconnect updates the VM's config to reflect that the specified
	// tap has been disconnected.
	NetworkDisconnect(int) error

	// Qos functions
	UpdateQos(uint, bridge.QosOption) error
	ClearQos(uint) error
	ClearAllQos() error

	ProcStats() (map[int]*ProcStats, error)

	// WriteConfig writes the VM's config to the provided writer.
	WriteConfig(io.Writer) error

	// Make a deep copy that shouldn't be used for anything but reads
	Copy() VM
}

// BaseVM provides the bare-bones for base VM functionality. It implements
// several functions from the VM interface that are relatively common. All
// newly created VM types will most likely embed this struct to reuse the base
// functionality.
type BaseVM struct {
	BaseConfig // embed

	ID        int
	Name      string
	Namespace string
	Host      string // hostname where this VM is running

	State      VMState
	LaunchTime time.Time
	Type       VMType
	ActiveCC   bool // set when CC is active

	Pid int

	// ccLock synchronizes ActiveCC. ron sets ActiveCC while it holds its
	// client lock, so the write must not wait for a VM operation.
	ccLock sync.Mutex

	// saveLock serializes "vm save" for this VM. Acquire it before lock.
	saveLock sync.Mutex
	saving   bool // "vm save" is copying the disks, see KvmVM.checkSaving

	lock sync.Mutex // synchronizes changes to this VM
	cond *sync.Cond

	kill chan bool // channel to signal the vm to shut down

	// onEnd, if set, is called with the PID of the VM when its process exits.
	// The VM lock is held.
	onEnd func(pid int)

	instancePath string
}

// Valid names for output masks for `vm info`, in preferred output order
var vmInfo = []string{
	// generic fields
	"id", "name", "state", "uptime", "type", "uuid", "cc_active", "pid",
	// network fields
	"vlan", "bridge", "tap", "mac", "ip", "ip6", "qos", "qinq", "bond",
	// more generic fields but want next to vcpus
	"memory",
	// kvm fields
	"vcpus", "disks", "snapshot", "initrd", "kernel", "cdrom", "save",
	"append", "serial-ports", "virtio-ports", "vnc_port", "usb-use-xhci",
	"tpm-socket", "bidirectional-copy-paste", "vga",
	// android fields
	"android_avd", "android_console_port", "android_adb_port", "android_serial",
	"android_grpc_port",
	// container fields
	"filesystem", "hostname", "init", "preinit", "fifo", "volume",
	"console_port",
	// more generic fields (tags can be huge so throw it at the end)
	"tags",
}

// Valid names for output masks for `vm summary`, in preferred output order
var vmInfoLite = []string{
	// generic fields
	"id", "name", "state", "type", "uuid", "cc_active",
	// network fields
	"vlan",
}

func init() {
	vmID = NewCounter()

	// for serializing VMs
	gob.Register([]VM{})
	gob.Register(&KvmVM{})
	gob.Register(&ContainerVM{})
	gob.Register(&AndroidVM{})
}

func NewVM(name, namespace string, vmType VMType, config VMConfig) (VM, error) {
	switch vmType {
	case KVM:
		return NewKVM(name, namespace, config)
	case CONTAINER:
		return NewContainer(name, namespace, config)
	case ANDROID:
		return NewAndroid(name, namespace, config)
	}

	return nil, errors.New("unknown VM type")
}

// NewBaseVM creates a new VM, copying the specified configs. After a VM is
// created, it can be Launched.
func NewBaseVM(name, namespace string, config VMConfig) (*BaseVM, error) {
	vm := new(BaseVM)

	vm.BaseConfig = config.BaseConfig.Copy() // deep-copy configured fields
	vm.ID = vmID.Next()
	if name == "" {
		vm.Name = fmt.Sprintf("vm-%d", vm.ID)
	} else {
		vm.Name = name
	}

	vm.Namespace = namespace
	vm.Host = hostname

	// generate a UUID if we don't have one
	if vm.UUID == "" {
		vm.UUID = generateUUID()
	}

	// Initialize tags, if not already
	if vm.Tags == nil {
		vm.Tags = map[string]string{}
	}

	// generate MAC addresses if any are unassigned. Don't bother checking
	// for collisions -- based on the birthday paradox, there's only a
	// 0.016% chance of collisions when running 10K VMs (one interface/VM).
	for i := range vm.Networks {
		if vm.Networks[i].MAC == "" {
			mac, err := randomMac()
			if err != nil {
				return nil, err
			}

			vm.Networks[i].MAC = mac
			vm.Networks[i].GeneratedMAC = true
		}
	}

	vm.kill = make(chan bool)

	vm.instancePath = filepath.Join(*f_base, strconv.Itoa(vm.ID))

	vm.State = VM_BUILDING
	vm.LaunchTime = time.Now()

	vm.cond = &sync.Cond{L: &vm.lock}

	// New VMs are returned pre-locked. This ensures that the first operation
	// called on a new VM is Launch.
	vm.lock.Lock()

	return vm, nil
}

// copy a BaseVM... assume that lock is held.
func (vm *BaseVM) copy() *BaseVM {
	vm2 := new(BaseVM)

	// Make copies of all fields except lock/kill
	vm2.BaseConfig = vm.BaseConfig.Copy()
	vm2.ID = vm.ID
	vm2.Name = vm.Name
	vm2.Namespace = vm.Namespace
	vm2.Host = vm.Host
	vm2.State = vm.State
	vm2.LaunchTime = vm.LaunchTime
	vm2.Type = vm.Type
	vm2.ActiveCC = vm.HasCC()
	vm2.instancePath = vm.instancePath
	vm2.Pid = vm.Pid

	return vm2
}

func (s VMType) String() string {
	switch s {
	case KVM:
		return "kvm"
	case CONTAINER:
		return "container"
	case ANDROID:
		return "android"
	default:
		return "???"
	}
}

func ParseVMType(s string) (VMType, error) {
	switch s {
	case "kvm":
		return KVM, nil
	case "container":
		return CONTAINER, nil
	case "android":
		return ANDROID, nil
	default:
		return 0, errors.New("invalid VMType")
	}
}

// findVMType tries to find a key that parses to a valid VMType. Useful for
// hunting through a command's BoolArgs.
func findVMType(args map[string]bool) (VMType, error) {
	for k := range args {
		if res, err := ParseVMType(k); err == nil {
			return res, nil
		}
	}

	return 0, errors.New("invalid VMType")
}

func (vm *BaseVM) GetID() int {
	return vm.ID
}

func (vm *BaseVM) GetName() string {
	return vm.Name
}

func (vm *BaseVM) GetNamespace() string {
	return vm.Namespace
}

func (vm *BaseVM) GetNetwork(i int) (NetConfig, error) {
	vm.lock.Lock()
	defer vm.lock.Unlock()

	return vm.getNetwork(i)
}

func (vm *BaseVM) getNetwork(i int) (NetConfig, error) {
	if i < 0 || len(vm.Networks) <= i {
		return NetConfig{}, fmt.Errorf("no such interface %v for %v", i, vm.Name)
	}

	return vm.Networks[i], nil
}

func (vm *BaseVM) GetNetworks() []NetConfig {
	vm.lock.Lock()
	defer vm.lock.Unlock()

	// Make a deep copy of the NetConfigs
	n := make([]NetConfig, len(vm.Networks))
	copy(n, vm.Networks)

	return n
}

func (vm *BaseVM) GetBonds() []BondConfig {
	vm.lock.Lock()
	defer vm.lock.Unlock()

	// Make a deep copy of the BondConfigs
	b := make([]BondConfig, len(vm.Bonds))
	copy(b, vm.Bonds)

	return b
}

func (vm *BaseVM) AddBond(bond *BondConfig) error {
	vm.lock.Lock()
	defer vm.lock.Unlock()

	return vm.newBond(bond)
}

// newBond creates bond on its bridge and records it. It assumes that the VM
// lock is held.
func (vm *BaseVM) newBond(bond *BondConfig) error {
	if err := vm.addBond(bond); err != nil {
		return err
	}

	vm.Bonds = append(vm.Bonds, *bond)

	if err := vm.writeBonds(); err != nil {
		return vm.setRecoverableErrorf("unable to write bonds: %v", err)
	}

	return nil
}

// setBonds replaces the recorded bonds without touching a bridge. On error, the
// VM keeps its old bonds. It assumes that the VM lock is held.
func (vm *BaseVM) setBonds(bonds BondConfigs) error {
	old := vm.Bonds
	vm.Bonds = bonds

	// no setErrorf: the VM is unchanged, and may have no directory
	if err := vm.writeBonds(); err != nil {
		vm.Bonds = old
		return fmt.Errorf("unable to write bonds: %v", err)
	}

	return nil
}

// bondTaps sets the bridge, VLAN, and QinQ of bond from its interfaces, and
// returns the VLAN of each tap. It assumes that the VM lock is held.
func (vm *BaseVM) bondTaps(bond *BondConfig) (map[string]int, error) {
	ifaceMap := make(map[string]int) // name --> VLAN mapping

	bond.VLAN = -1

	for _, idx := range bond.Interfaces {
		cfg, err := vm.getNetwork(idx)
		if err != nil {
			return nil, fmt.Errorf("interface %d not found for vm %s", idx, vm.Name)
		}

		if bond.Bridge == "" {
			bond.Bridge = cfg.Bridge
		} else if cfg.Bridge != bond.Bridge {
			return nil, fmt.Errorf("interfaces being bonded are not on the same bridge")
		}

		if bond.VLAN < 0 {
			bond.VLAN = cfg.VLAN
		} else if cfg.VLAN != bond.VLAN {
			log.Warn("interface %d on vm %s is not on VLAN %d -- still defaulting to %d for bond", idx, vm.Name, bond.VLAN, bond.VLAN)
		}

		bond.QinQ = bond.QinQ || cfg.QinQ
		ifaceMap[cfg.Tap] = cfg.VLAN
	}

	return ifaceMap, nil
}

func (vm *BaseVM) addBond(bond *BondConfig) error {
	ifaceMap, err := vm.bondTaps(bond)
	if err != nil {
		return err
	}
	if _, ok := ifaceMap[""]; ok {
		return fmt.Errorf("an interface of the bond has no tap, start vm %s first", vm.Name)
	}

	br, err := getExistingBridge(bond.Bridge)
	if err != nil {
		return err
	}

	// keep the generated name only on success, so each retry gets a new one
	name, err := br.AddBond(bond.Name, bond.Mode, bond.LACP, bond.Fallback, ifaceMap, bond.VLAN)
	if err != nil {
		return err
	}

	if bond.QinQ {
		if err := br.SetTapQinQ(name, bond.VLAN); err != nil {
			// "vm net bond" does not record this bond, so nothing else would delete it
			if err := br.DeleteBond(name); err != nil {
				log.Error("unable to delete bond %v: %v", name, err)
			} else {
				for _, err := range vm.restoreQinQ(br, *bond) {
					log.Error("unable to restore QinQ after deleting bond %v: %v", name, err)
				}
			}

			return err
		}
	}

	bond.Name, bond.Created = name, true

	return nil
}

// forgetBonds resets each bond whose taps a flush destroyed, so that the next
// start creates it again. It assumes that the VM lock is held.
func (vm *BaseVM) forgetBonds() {
	for i, bond := range vm.Bonds {
		if !slices.ContainsFunc(bond.Interfaces, func(idx int) bool {
			nic, err := vm.getNetwork(idx)
			return err == nil && nic.Tap != ""
		}) {
			vm.Bonds[i] = bond.config()
		}
	}
}

// restoreQinQ sets QinQ again on the taps of a bond that DeleteBond removed,
// which puts them back as normal ports. It assumes that the VM lock is held.
func (vm *BaseVM) restoreQinQ(br *bridge.Bridge, bond BondConfig) []string {
	var errs []string

	for _, idx := range bond.Interfaces {
		cfg, _ := vm.getNetwork(idx)

		if cfg.QinQ {
			if err := br.SetTapQinQ(cfg.Tap, cfg.VLAN); err != nil {
				errs = append(errs, err.Error())
			}
		}
	}

	return errs
}

func (vm *BaseVM) ClearBond(name string) error {
	vm.lock.Lock()
	defer vm.lock.Unlock()

	// iterate over bonds in reverse so the bond to be cleared can be safely
	// deleted during the iteration
	for i := len(vm.Bonds) - 1; i >= 0; i-- {
		bond := vm.Bonds[i]

		if bond.Name != name {
			continue
		}

		br, err := vm.bondBridge(bond)
		if err != nil {
			return err
		}

		if br == nil {
			return vm.setBonds(slices.Delete(slices.Clone(vm.Bonds), i, i+1))
		}

		if err := br.DeleteBond(name); err != nil {
			return err
		}

		errs := vm.restoreQinQ(br, bond)

		// Delete bond even if setting QinQ for any of the taps failed above.
		vm.Bonds = append(vm.Bonds[:i], vm.Bonds[i+1:]...)

		if err := vm.writeBonds(); err != nil {
			return vm.setRecoverableErrorf("unable to write bonds: %v", err)
		}

		if len(errs) > 0 {
			return fmt.Errorf("configuring QinQ for unbonded interfaces:\n%s", strings.Join(errs, "\n"))
		}

		return nil
	}

	return fmt.Errorf("bond %s doesn't exist on VM %s", name, vm.Name)
}

// bondBridge returns the bridge that has the bond with one of the VM's taps,
// or nil for a bond that is only recorded. It assumes that the VM lock is held.
func (vm *BaseVM) bondBridge(bond BondConfig) (*bridge.Bridge, error) {
	if bond.Bridge == "" {
		return nil, nil // a launch sets the bridge
	}

	br, err := tapBridge(bond.Bridge)
	if br == nil {
		return nil, err
	}

	for _, info := range bridges.Info() {
		if info.Name != br.Name {
			continue
		}

		for _, idx := range bond.Interfaces {
			if cfg, err := vm.getNetwork(idx); err == nil && slices.Contains(info.Bonds[bond.Name], cfg.Tap) {
				return br, nil
			}
		}
	}

	return nil, nil
}

func (vm *BaseVM) GetHost() string {
	return vm.Host
}

func (vm *BaseVM) GetUUID() string {
	return vm.UUID
}

func (vm *BaseVM) GetState() VMState {
	vm.lock.Lock()
	defer vm.lock.Unlock()

	return vm.State
}

func (vm *BaseVM) GetType() VMType {
	return vm.Type
}

func (vm *BaseVM) GetInstancePath() string {
	return vm.instancePath
}

func (vm *BaseVM) GetCPUs() uint64 {
	return vm.VCPUs
}

func (vm *BaseVM) GetMem() uint64 {
	return vm.Memory
}

func (vm *BaseVM) GetCoschedule() int {
	return int(vm.Coschedule)
}

func (vm *BaseVM) GetPID() int {
	vm.lock.Lock()
	defer vm.lock.Unlock()

	return vm.Pid
}

// Kill a VM. Blocks until the VM process has terminated, or until a container
// cannot be killed, see ContainerVM.launch.
func (vm *BaseVM) Kill() error {
	vm.lock.Lock()
	defer vm.lock.Unlock()

	if vm.State&VM_KILLABLE == 0 {
		return fmt.Errorf("invalid VM state to kill: %d %v", vm.ID, vm.State)
	}

	// Close the channel to signal to all dependent goroutines that they should
	// stop. Anyone blocking on the channel will unblock immediately.
	// http://golang.org/ref/spec#Receive_operator
	kill := vm.kill
	close(kill)

	// wait until the VM is in an unkillable state (it must have been killed)
	for vm.State&VM_KILLABLE != 0 {
		// a container that cannot be killed makes a new channel
		if vm.kill != kill {
			return errors.New(vm.Tags["error"])
		}
		vm.cond.Wait()
	}

	return nil
}

func (vm *BaseVM) Flush() error {
	namespacesDir := filepath.Join(*f_base, "namespaces")
	namespaceAliasDir := filepath.Join(namespacesDir, vm.Namespace)
	vmAlias := filepath.Join(namespaceAliasDir, vm.UUID)

	// remove just the symlink to the instance path, which doesn't exist if the
	// VM errored before launch created it
	if err := os.Remove(vmAlias); err != nil && !os.IsNotExist(err) {
		return err
	}

	// try removing the <namespace> directory, but let it fail if not empty
	os.Remove(namespaceAliasDir)

	// try removing the namespaces/ directory, but let it fail if not empty
	os.Remove(namespacesDir)

	// remove the actual instance path
	if err := os.RemoveAll(vm.instancePath); err != nil {
		return err
	}

	return nil
}

func (vm *BaseVM) Tag(t string) string {
	vm.lock.Lock()
	defer vm.lock.Unlock()

	return vm.Tags[t]
}

func (vm *BaseVM) SetTag(t, v string) {
	vm.lock.Lock()
	defer vm.lock.Unlock()

	vm.Tags[t] = v
}

func (vm *BaseVM) GetTags() map[string]string {
	vm.lock.Lock()
	defer vm.lock.Unlock()

	res := map[string]string{}
	for k, v := range vm.Tags {
		res[k] = v
	}

	return res
}

func (vm *BaseVM) ClearTag(t string) {
	vm.lock.Lock()
	defer vm.lock.Unlock()

	if t == Wildcard {
		vm.Tags = make(map[string]string)
	} else {
		delete(vm.Tags, t)
	}
}

func (vm *BaseVM) UpdateNetworks() {
	vm.lock.Lock()
	defer vm.lock.Unlock()

	for i := range vm.Networks {
		n := &vm.Networks[i]
		tap, err := bridges.FindTap(n.Tap)
		if err != nil {
			// weird...
			n.RxRate, n.TxRate = 0, 0
			continue
		}

		n.RxRate, n.TxRate = tap.BandwidthStats()

		n.IP4 = tap.IP4
		n.IP6 = tap.IP6
	}
}

func (vm *BaseVM) UpdateQos(tap uint, op bridge.QosOption) error {
	vm.lock.Lock()
	defer vm.lock.Unlock()

	if tap >= uint(len(vm.Networks)) {
		return fmt.Errorf("invalid tap index specified: %d", tap)
	}

	nc := vm.Networks[tap]

	// a disconnected interface has no bridge
	if nc.VLAN == DisconnectedVLAN {
		return fmt.Errorf("tap %s not found", nc.Tap)
	}

	br, err := getExistingBridge(nc.Bridge)
	if err != nil {
		return err
	}
	return br.UpdateQos(nc.Tap, op)
}

func (vm *BaseVM) ClearAllQos() error {
	vm.lock.Lock()
	defer vm.lock.Unlock()

	var errs []error

	for _, nc := range vm.Networks {
		if nc.VLAN == DisconnectedVLAN {
			// the next connect would restore the QoS
			bridges.RemoveKeptQos(nc.Tap)
			continue
		}

		b, err := getExistingBridge(nc.Bridge)
		if err != nil {
			log.Error("failed to get bridge %s for vm %s", nc.Bridge, vm.GetName())
			errs = append(errs, err)
			continue
		}
		err = b.RemoveQos(nc.Tap)
		if err != nil {
			log.Error("failed to remove qos from vm %s", vm.GetName())
			errs = append(errs, err)
		}
	}

	return makeErrSlice(errs)
}

func (vm *BaseVM) ClearQos(tap uint) error {
	vm.lock.Lock()
	defer vm.lock.Unlock()

	if tap >= uint(len(vm.Networks)) {
		return fmt.Errorf("invalid tap index specified: %d", tap)
	}
	nc := vm.Networks[tap]

	if nc.VLAN == DisconnectedVLAN {
		// the next connect would restore the QoS
		if bridges.RemoveKeptQos(nc.Tap) {
			return nil
		}
		return fmt.Errorf("tap %s not found", nc.Tap)
	}

	b, err := getExistingBridge(nc.Bridge)
	if err != nil {
		return err
	}

	return b.RemoveQos(nc.Tap)
}

// SetCCActive records whether a miniccc client is connected. It does not take
// the VM lock.
func (vm *BaseVM) SetCCActive(active bool) {
	vm.ccLock.Lock()
	defer vm.ccLock.Unlock()

	vm.ActiveCC = active
}

// HasCC returns true if a miniccc client is connected. It does not take the VM
// lock.
func (vm *BaseVM) HasCC() bool {
	vm.ccLock.Lock()
	defer vm.ccLock.Unlock()

	return vm.ActiveCC
}

func (vm *BaseVM) NetworkConnect(pos, vlan int, bridge string) error {
	vm.lock.Lock()
	defer vm.lock.Unlock()

	return vm.networkConnect(pos, vlan, bridge)
}

// networkConnect assumes that the VM lock is held.
func (vm *BaseVM) networkConnect(pos, vlan int, bridge string) error {
	if pos < 0 || len(vm.Networks) <= pos {
		return fmt.Errorf("no network %v, VM only has %v networks", pos, len(vm.Networks))
	}

	nic := &vm.Networks[pos]

	// special case -- if bridge is not specified, reconnect tap to the same
	// bridge if it is already on a bridge.
	if bridge == "" {
		bridge = nic.Bridge
	}
	// fallback -- connect to the default bridge.
	if bridge == "" {
		bridge = DefaultBridge
	}

	log.Info("moving network connection: %v %v %v:%v -> %v:%v", vm.ID, pos, nic.Bridge, nic.VLAN, bridge, vlan)

	// Do this before getBridge, which would recreate a bridge that is gone.
	src, err := nicBridge(nic)
	if err != nil {
		return err
	}

	// Do this before disconnecting from the old bridge in case the new one was
	// mistyped or invalid.
	dst, err := getBridge(bridge)
	if err != nil {
		return err
	}

	var bondErr error

	// Disconnect from the old bridge, if we were connected
	if src != nil {
		if err := src.RemoveTap(nic.Tap); err != nil {
			return err
		}

		bondErr = vm.leaveBonds(pos)
	}

	return errors.Join(vm.connectTap(dst, nic, vlan), bondErr)
}

// nicBridge returns the bridge that has the tap of nic, or nil if the interface
// is disconnected.
func nicBridge(nic *NetConfig) (*bridge.Bridge, error) {
	if nic.VLAN == DisconnectedVLAN {
		return nil, nil
	}

	return getExistingBridge(nic.Bridge)
}

// connectTap adds the tap of nic, which must not be on a bridge, to dst and
// records that in nic. It assumes that the VM lock is held.
func (vm *BaseVM) connectTap(dst *bridge.Bridge, nic *NetConfig, vlan int) error {
	// after an error, a retry must not remove the tap from its old bridge
	nic.Alias, nic.Bridge, nic.VLAN = "", "", DisconnectedVLAN

	if err := dst.AddTap(nic.Tap, nic.MAC, vlan, false); err != nil {
		return err
	}

	dst.SetTapOwner(nic.Tap, vm.Namespace, vm.Name)

	var err error
	if nic.QinQ {
		err = dst.SetTapQinQ(nic.Tap, vlan)
	}
	if err != nil {
		rerr := dst.RemoveTap(nic.Tap)
		if rerr == nil {
			return err
		}

		// the tap is still on dst, so record that for a retry to remove it
		err = errors.Join(err, rerr)
	}

	nic.Alias, nic.Bridge, nic.VLAN = vlanAlias(vm.Namespace, vlan), dst.Name, vlan

	return errors.Join(err, dst.RestoreQos(nic.Tap))
}

// vlanAlias returns the string that lookupVLAN resolves to vlan in the
// namespace: the alias, or the VLAN number if it has no alias.
func vlanAlias(namespace string, vlan int) string {
	alias, err := vlans.GetAlias(vlan)
	if err != nil || alias == (vlans.Alias{Value: vlans.BlacklistedVLAN}) {
		return strconv.Itoa(vlan)
	}

	if alias.Namespace != namespace {
		return alias.String()
	}

	return alias.Value
}

// leaveBonds removes the interface at pos from the VM's bonds, as RemoveTap
// does on the bridge. It assumes that the VM lock is held.
func (vm *BaseVM) leaveBonds(pos int) error {
	var bonds BondConfigs
	var changed bool

	for _, bond := range vm.Bonds {
		if bond.Contains(pos) {
			changed = true

			// the VMs of one vm net bond command share the slice
			bond = bond.Copy()
			bond.Interfaces = slices.DeleteFunc(bond.Interfaces, func(idx int) bool { return idx == pos })
			if len(bond.Interfaces) == 0 {
				continue
			}
		}

		bonds = append(bonds, bond)
	}

	if !changed {
		return nil
	}

	vm.Bonds = bonds

	if err := vm.writeBonds(); err != nil {
		return vm.setRecoverableErrorf("unable to write bonds: %v", err)
	}

	return nil
}

func (vm *BaseVM) NetworkDisconnect(pos int) error {
	vm.lock.Lock()
	defer vm.lock.Unlock()

	return vm.networkDisconnect(pos)
}

// networkDisconnect assumes that the VM lock is held.
func (vm *BaseVM) networkDisconnect(pos int) error {
	if pos < 0 || len(vm.Networks) <= pos {
		return fmt.Errorf("no network %v, VM only has %v networks", pos, len(vm.Networks))
	}

	nic := &vm.Networks[pos]

	// Don't try to disconnect an interface that is already disconnected...
	if nic.VLAN == DisconnectedVLAN {
		return nil
	}

	log.Debug("disconnect network connection: %v %v %v", vm.ID, pos, nic)

	br, err := getExistingBridge(nic.Bridge)
	if err != nil {
		return err
	}

	if err := br.RemoveTap(nic.Tap); err != nil {
		return err
	}

	nic.Alias = ""
	nic.Bridge = ""
	nic.VLAN = DisconnectedVLAN

	return vm.leaveBonds(pos)
}

// info returns information about the VM for the provided field.
func (vm *BaseVM) Info(field string) (string, error) {
	vm.lock.Lock()
	defer vm.lock.Unlock()

	var vals []string

	switch field {
	case "id":
		return strconv.Itoa(vm.ID), nil
	case "pid":
		return strconv.Itoa(vm.Pid), nil
	case "name":
		return vm.Name, nil
	case "state":
		return vm.State.String(), nil
	case "uptime":
		return time.Since(vm.LaunchTime).String(), nil
	case "type":
		return vm.Type.String(), nil
	case "vlan":
		for _, net := range vm.Networks {
			if net.VLAN == DisconnectedVLAN {
				vals = append(vals, "disconnected")
			} else {
				vals = append(vals, printVLAN(vm.Namespace, net.VLAN))
			}
		}
	case "bridge":
		for _, v := range vm.Networks {
			vals = append(vals, v.Bridge)
		}
	case "tap":
		for _, v := range vm.Networks {
			vals = append(vals, v.Tap)
		}
	case "mac":
		for _, v := range vm.Networks {
			vals = append(vals, v.MAC)
		}
	case "ip":
		for _, v := range vm.Networks {
			vals = append(vals, v.IP4)
		}
	case "ip6":
		for _, v := range vm.Networks {
			vals = append(vals, v.IP6)
		}
	case "qos":
		for idx, v := range vm.Networks {
			s := vm.QosString(v.Bridge, v.Tap, strconv.Itoa(idx))
			if s != "" {
				vals = append(vals, s)
			}
		}
	case "qinq":
		for i, n := range vm.Networks {
			if n.QinQ {
				var bonded bool

				for _, b := range vm.Bonds {
					if b.Contains(i) {
						bonded = true
						break
					}
				}

				// Don't show tap in QinQ list if it's part of a bond, since the bond it
				// is part of will show up in the list as well.
				if !bonded {
					vals = append(vals, fmt.Sprintf("%s (%d)", n.Tap, n.VLAN))
				}
			}
		}

		for _, b := range vm.Bonds {
			if b.QinQ {
				vals = append(vals, fmt.Sprintf("%s (%d)", b.Name, b.VLAN))
			}
		}
	case "bond":
		for _, b := range vm.Bonds {
			taps := make([]string, len(b.Interfaces))

			for i, idx := range b.Interfaces {
				cfg, _ := vm.getNetwork(idx)
				taps[i] = cfg.Tap
			}

			vals = append(vals, fmt.Sprintf("%s (%s)", b.Name, strings.Join(taps, " ")))
		}
	case "tags":
		return marshal(vm.Tags), nil
	case "cc_active":
		return strconv.FormatBool(vm.HasCC()), nil
	default:
		// at this point, hopefully field is part of BaseConfig
		return vm.BaseConfig.Info(field)
	}

	return "[" + strings.Join(vals, ", ") + "]", nil
}

// setState updates the vm state, and write the state to file. Assumes that the
// caller has locked the vm.
func (vm *BaseVM) setState(s VMState) {
	log.Debug("updating vm %v state: %v -> %v", vm.ID, vm.State, s)
	ended := vm.State&VM_KILLABLE != 0 && s&VM_KILLABLE == 0
	vm.State = s

	if ended && vm.onEnd != nil {
		vm.onEnd(vm.Pid)
	}

	saveFile(vm.path("state"), s.String())
}

// setErrorf logs the error, updates the vm state, and records the error in the
// vm's tags. Assumes that the caller has locked the vm. Returns the final
// error. Call it only when the VM has no process, or the caller holds the lock
// until the process exits: a VM in ERROR cannot be killed.
func (vm *BaseVM) setErrorf(format string, arg ...interface{}) error {
	err := vm.setRecoverableErrorf(format, arg...)
	vm.setState(VM_ERROR)

	return err
}

// setRecoverableErrorf logs the error and records it in the tags. The state
// stays, so that vm kill still works. Assumes that the caller has locked the vm.
func (vm *BaseVM) setRecoverableErrorf(format string, arg ...interface{}) error {
	// create the error
	err := fmt.Errorf(format, arg...)

	log.Error("vm %v: %v", vm.ID, err)
	vm.Tags["error"] = err.Error()

	return err
}

// writeTaps writes the vm's taps to disk in the vm's instance path.
func (vm *BaseVM) writeTaps() error {
	taps := []string{}
	for _, net := range vm.Networks {
		taps = append(taps, net.Tap)
	}

	f := vm.path("taps")
	if err := ioutil.WriteFile(f, []byte(strings.Join(taps, "\n")), 0666); err != nil {
		return fmt.Errorf("write instance taps file: %v", err)
	}

	return nil
}

// writeBonds writes the vm's bonds to disk in the vm's instance path.
func (vm *BaseVM) writeBonds() error {
	bonds := []string{}

	for _, bond := range vm.Bonds {
		bonds = append(bonds, bond.Name)
	}

	f := vm.path("bonds")

	if err := ioutil.WriteFile(f, []byte(strings.Join(bonds, "\n")), 0666); err != nil {
		return fmt.Errorf("write instance bonds file: %v", err)
	}

	return nil
}

func (vm *BaseVM) conflicts(vm2 *BaseVM) error {
	// Return error if two VMs have same name or UUID
	if vm.Name == vm2.Name {
		return fmt.Errorf("duplicate VM name: %s", vm.Name)
	}

	if vmNameKey(vm.Name) == vmNameKey(vm2.Name) {
		log.Warn("%v", caseConflictWarning(fmt.Sprintf("vm name %s conflicts with %s", vm2.Name, vm.Name)))
	}

	if vm.UUID == vm2.UUID {
		return fmt.Errorf("duplicate VM UUID: %s", vm.UUID)
	}

	// Warn if we see two VMs that share a MAC on the same VLAN
	for _, n := range vm.Networks {
		for _, n2 := range vm2.Networks {
			if n.MAC == n2.MAC && n.VLAN == n2.VLAN {
				log.Warn("duplicate MAC/VLAN: %v/%v for %v and %v", n.MAC, n.VLAN, vm.ID, vm2.ID)
			}
		}
	}

	return nil
}

// path joins instancePath with provided path
func (vm *BaseVM) path(s string) string {
	return filepath.Join(vm.instancePath, s)
}

// makeInstancePath creates the VM's instance directory on the first launch or if
// it is missing, and then returns true: the caller must create the alias.
// Assumes that the caller has locked the vm.
func (vm *BaseVM) makeInstancePath() (bool, error) {
	if fi, err := os.Stat(vm.instancePath); err == nil && fi.IsDir() && vm.State != VM_BUILDING {
		return false, nil
	}

	if err := os.MkdirAll(vm.instancePath, os.FileMode(0700)); err != nil {
		// setErrorf would also write the state to the missing directory
		vm.State = VM_ERROR
		return false, vm.setRecoverableErrorf("unable to create VM dir: %v", err)
	}

	// createInstancePathAlias fails if the alias exists, so remove the one of
	// the old directory
	alias := filepath.Join(*f_base, "namespaces", vm.Namespace, vm.UUID)
	if old, err := os.Readlink(alias); err == nil && old == vm.instancePath && vm.State != VM_BUILDING {
		os.Remove(alias)
	}

	return true, nil
}

// ownsFile returns true if file is inside the VM's instance directory.
func (vm *BaseVM) ownsFile(file string) bool {
	return strings.HasPrefix(filepath.Clean(file), filepath.Clean(vm.instancePath)+"/")
}

func (vm *BaseVM) createInstancePathAlias() error {
	// create the namespaces/<namespace> directory
	namespaceAliasDir := filepath.Join(*f_base, "namespaces", vm.GetNamespace())
	if err := os.MkdirAll(namespaceAliasDir, os.FileMode(0700)); err != nil {
		return fmt.Errorf("unable to create namespace dir: %v", err)
	}

	// create a symlink under namespaces/<namespace> to the instance path
	// only if it does not already exist, otherwise error
	vmAlias := filepath.Join(namespaceAliasDir, vm.GetUUID())
	if _, err := os.Stat(vmAlias); err == nil {
		// symlink already exists
		return fmt.Errorf("unable to create VM dir symlink: %v already exists", vmAlias)
	}
	if err := os.Symlink(vm.GetInstancePath(), vmAlias); err != nil {
		return fmt.Errorf("unable to create VM dir symlink: %v", err)
	}

	return nil
}

func writeVMConfig(vm VM) error {
	log.Info("writing vm config")

	// the alias of a VM's VLAN may be gone by the time it starts
	vm.updateVLANAliases()

	// cc or the VM's exit may change the tags concurrently
	vm = vm.Copy()

	name := filepath.Join(vm.GetInstancePath(), "config")
	f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0755)

	if err != nil {
		return err
	}
	defer f.Close()

	// the buffer keeps the first write error, which WriteConfig ignores
	w := bufio.NewWriter(f)
	if err := vm.WriteConfig(w); err != nil {
		return err
	}
	if err := NetConfigs(vm.GetNetworks()).writeGeneratedMACs(w); err != nil {
		return err
	}

	return w.Flush()
}

func vmNotFound(name string) error {
	return fmt.Errorf("vm not found: %v", name)
}

func vmNotRunning(name string) error {
	return fmt.Errorf("vm not running: %v", name)
}

func vmNotKVM(name string) error {
	return fmt.Errorf("vm not KVM: %v", name)
}

func isVMNotFound(err string) bool {
	return strings.HasPrefix(err, "vm not found: ")
}
