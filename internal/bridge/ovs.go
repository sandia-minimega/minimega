// Copyright 2016-2021 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package bridge

import (
	"bytes"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

var (
	errAlreadyExists = errors.New("already exists")
	errNoSuchPort    = errors.New("no such port")
)

// CheckOVS runs a simple openvswitch command to test whether openvswitch is
// running or not.
func CheckOVS() error {
	// _, err := ovsCmdWrapper([]string{"show"})
	_, err := ovsCmdWrapper([]string{"set", "Open_vSwitch", ".", "other_config:vlan-limit=2"})
	return err
}

// ovsAddBridge creates a new openvswitch bridge. Returns whether the bridge
// was created or not, or any error that occurred.
func ovsAddBridge(name string) (bool, error) {
	args := []string{
		"add-br",
		name,
	}

	// Linux limits interfaces to IFNAMSIZ bytes which is currently 16,
	// including the null byte. We won't return an error as this limit may not
	// affect the user but we should at least warn them that openvswitch may
	// fail unexpectedly.
	if len(name) > 15 {
		log.Warn("bridge name is longer than 15 characters.. dragons ahead")
	}

	if _, err := ovsCmdWrapper(args); err == errAlreadyExists {
		return false, nil
	} else if err != nil {
		return false, fmt.Errorf("add bridge failed: %v", err)
	}

	return true, nil
}

// ovsBridgeExists reports whether an openvswitch bridge with this name exists.
func ovsBridgeExists(name string) (bool, error) {
	out, err := exec.Command("ovs-vsctl", "br-exists", name).CombinedOutput()

	// the exit code is 2 for no such bridge, and 1 for each other error
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 2 {
		return false, nil
	} else if err != nil {
		return false, fmt.Errorf("find bridge %v failed: %w: %s", name, err, bytes.TrimSpace(out))
	}

	return true, nil
}

// ovsDelBridge deletes a openvswitch bridge. --if-exists lets a retry succeed
// when the bridge is already gone.
func ovsDelBridge(name string) error {
	args := []string{
		"--if-exists",
		"del-br",
		name,
	}

	if _, err := ovsCmdWrapper(args); err != nil {
		return fmt.Errorf("delete bridge failed: %v", err)
	}

	return nil
}

// ovsAddPort adds a port to an openvswitch bridge. If the vlan is 0, it will
// not be vlan-tagged.
func ovsAddPort(bridge, tap string, vlan int, host bool) error {
	args := []string{
		"add-port",
		bridge,
		tap,
	}

	// see note in ovsAddBridge.
	if len(tap) > 15 {
		log.Warn("tap name is longer than 15 characters.. dragons ahead")
	}

	if vlan != 0 {
		args = append(args, fmt.Sprintf("tag=%v", vlan))
	}

	if host {
		args = append(args, "--")
		args = append(args, "set")
		args = append(args, "Interface")
		args = append(args, tap)
		args = append(args, "type=internal")
	}

	if _, err := ovsCmdWrapper(args); err == errAlreadyExists {
		return err
	} else if err != nil {
		return fmt.Errorf("add port failed: %v", err)
	}

	return nil
}

// ovsInterfaceType returns the type of an interface. It is empty for a device
// that Open vSwitch did not make.
func ovsInterfaceType(name string) (string, error) {
	out, err := ovsCmdWrapper([]string{"get", "Interface", name, "type"})
	if err != nil {
		return "", fmt.Errorf("get interface type failed: %w", err)
	}

	return strings.Trim(strings.TrimSpace(out), `"`), nil
}

// PortVLANs returns the VLAN of the port of each interface in Open vSwitch, by
// interface name. The interfaces of a bond have the VLAN of the bond, and a port
// with no tag has VLAN 0.
func PortVLANs() (map[string]int, error) {
	bridgeLock.Lock()
	defer bridgeLock.Unlock()

	ifaces, err := ovsList("Interface", "_uuid", "name")
	if err != nil {
		return nil, err
	}

	ports, err := ovsList("Port", "interfaces", "tag")
	if err != nil {
		return nil, err
	}

	names := map[string]string{}
	for _, i := range ifaces {
		names[ovsString(i["_uuid"])] = ovsString(i["name"])
	}

	res := map[string]int{}
	for _, p := range ports {
		// a port with no tag has an empty set
		var vlan int
		if tag := string(p["tag"]); tag != `["set",[]]` {
			if vlan, err = strconv.Atoi(tag); err != nil {
				return nil, fmt.Errorf("unexpected tag %q of an Open vSwitch port", tag)
			}
		}

		for _, u := range ovsAtoms(p["interfaces"]) {
			if name, ok := names[u]; ok {
				res[name] = vlan
			}
		}
	}

	return res, nil
}

// ovsDelPort removes a port from an openvswitch bridge.
func ovsDelPort(bridge, tap string) error {
	args := []string{
		"del-port",
		bridge,
		tap,
	}

	if _, err := ovsCmdWrapper(args); err != nil {
		return fmt.Errorf("remove port failed: %w", err)
	}

	return nil
}

// ovsDelBondTap removes a tap from a bond port that has other taps.
func ovsDelBondTap(bond, tap string) error {
	args := []string{
		"--", "--id=@tap", "get", "Interface", tap,
		"--", "remove", "Port", bond, "interfaces", "@tap",
	}

	if _, err := ovsCmdWrapper(args); err != nil {
		return fmt.Errorf("remove tap from bond failed: %w", err)
	}

	return nil
}

// ovsSetPortQinQ sets VLAN mode to dot1q-tunnel for OVS port.
func ovsSetPortQinQ(tap string, outer int) error {
	args := []string{
		"set", "port", tap,
		"vlan_mode=dot1q-tunnel",
		fmt.Sprintf("tag=%d", outer),
	}

	if _, err := ovsCmdWrapper(args); err != nil {
		return fmt.Errorf("configuring port %v as QinQ: %v", tap, err)
	}

	return nil
}

// ovsAddMirror creates a mirror on bridge from src to dst. If src is empty,
// mirrors the entire bridge. tags say who owns the mirror. When port is set,
// its ovs-vsctl commands, which create dst, run in the same transaction.
func ovsAddMirror(bridge, src, dst string, vlans []int, tags MirrorTags, port []string) error {
	findPort := func(name, tap string) []string {
		return []string{
			"--",
			"--id=@" + name,
			"get",
			"port",
			tap,
		}
	}

	args := append(append([]string{}, port...), findPort("dst", dst)...)

	if src != "" {
		args = append(args, findPort("src", src)...)
	}

	// start to creating the mirror, final command depends on src
	args = append(args,
		"--",
		"--id=@m",
		"create",
		"mirror",
		fmt.Sprintf("name=mirror-%v", dst),
		"output-port=@dst",
	)
	if src != "" {
		// mirror all traffic to/from src port
		args = append(args,
			"select-src-port=@src",
			"select-dst-port=@src",
		)
	} else {
		// mirror all ports
		args = append(args,
			"select-all=true",
		)
	}

	if len(vlans) > 0 {
		var vs []string
		for _, v := range vlans {
			vs = append(vs, strconv.Itoa(v))
		}
		args = append(args, "select-vlan="+strings.Join(vs, ","))
	}

	args = append(args, tags.args()...)

	// add mirror to bridge
	args = append(args,
		"--",
		"add",
		"bridge",
		bridge,
		"mirrors",
		"@m",
	)

	if _, err := ovsCmdWrapper(args); err != nil {
		return fmt.Errorf("add mirror failed: %v", err)
	}

	return nil
}

func ovsDelMirror(bridge, tap string) error {
	// delete the mirror for this bridge
	args := []string{
		// get mirror ID by name, store in @m
		"--",
		"--id=@m",
		"get",
		"mirror",
		fmt.Sprintf("mirror-%v", tap),

		// remove mirror from bridge
		"--",
		"remove",
		"bridge",
		bridge,
		"mirrors",
		"@m",
	}

	if _, err := ovsCmdWrapper(args); err != nil {
		return fmt.Errorf("delete mirror failed: %v", err)
	}

	return nil
}

// ovsCmdWrapper wraps `ovs-vsctl` commands, returning stdout, or an error that
// holds the output of the failed command.
func ovsCmdWrapper(args []string) (string, error) {
	out, err := ovsExec(args)
	if err == nil {
		return out, nil
	}

	if strings.Contains(out, "already exists") {
		return "", errAlreadyExists
	} else if strings.Contains(out, "no port named") {
		return "", errNoSuchPort
	}

	return "", fmt.Errorf("ovs cmd failed: %v %v: %w", args, out, err)
}

// ovsExec runs ovs-vsctl with args and returns its stdout, and logs its stderr.
// When ovs-vsctl fails, it returns both outputs and the error. Tests replace it.
var ovsExec = func(args []string) (string, error) {
	cmd := exec.Command("ovs-vsctl", args...)
	log.Debug("running ovs cmd: %v", cmd)

	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr

	if err := cmd.Run(); err != nil {
		return stdout.String() + stderr.String(), err
	}

	if stderr.Len() > 0 {
		log.Warn("ovs-vsctl %v: %v", args, strings.TrimSpace(stderr.String()))
	}

	return stdout.String(), nil
}
