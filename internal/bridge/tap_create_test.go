// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package bridge

import (
	"errors"
	"maps"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/sandia-minimega/minimega/v2/internal/testenv"
)

// bridgesWith returns a Bridges that manages brs and starts no goroutine.
func bridgesWith(brs ...*Bridge) Bridges {
	b := Bridges{bridges: map[string]*Bridge{}, captureIDs: map[string]*int{}}
	for _, br := range brs {
		b.bridges[br.Name] = br
		br.bridges = b.bridges
	}

	return b
}

// CreateTap returned the name and no error when it could not create the device.
func TestCreateTapFails(t *testing.T) {
	useFakeCommands(t)

	const name = "this_name_is_too_long"
	b := newTestBridge(ovsReaper{})

	got, err := b.CreateTap(name, "", 5)
	if err == nil || got != "" {
		t.Errorf("CreateTap(%v) = %q, %v, want no name and an error", name, got, err)
	}
	if tap, err := bridgesWith(b).FindTap(name); err == nil {
		t.Errorf("FindTap(%v) = %+v after a failed create", name, tap)
	}
}

// CreateTap returned the name and no error when a device had the name.
func TestCreateTapTakenName(t *testing.T) {
	testenv.NetNS(t)
	requireNetAdmin(t)
	useFakeCommands(t)

	const name = "mmtdup"
	cleanupLinks(t, name)

	if err := createTap(name); err != nil {
		t.Fatal(err)
	}

	b := newTestBridge(ovsReaper{})
	if got, err := b.CreateTap(name, "", 5); !errors.Is(err, errAlreadyExists) || !strings.Contains(err.Error(), name) || got != "" {
		t.Errorf("CreateTap(%v) = %q, %v, want no name and %v with the name of the tap", name, got, err, errAlreadyExists)
	}
	if !linkExists(t, name) {
		t.Error("CreateTap deleted a device that it did not make")
	}
}

// CreateContainerTap returned the name and no error when ip link add failed.
func TestCreateContainerTapFails(t *testing.T) {
	const name = "mmtnolink"

	for step, cmd := range map[string]string{
		"veth": "ip link add " + name,
		"MAC":  "ip netns exec",
		"port": "add-port test_bridge " + name,
	} {
		t.Run(step, func(t *testing.T) {
			useFakeCommands(t)

			exec := func(args []string) (string, error) {
				if strings.HasPrefix(strings.Join(args, " "), cmd) {
					return step + " is broken", errors.New("exit status 1")
				}
				return "", nil
			}
			ovsExec, processExec = exec, exec

			b := newTestBridge(ovsReaper{})

			got, err := b.CreateContainerTap(name, "ns", "00:11:22:33:44:55", 5, 0)
			if err == nil || !strings.Contains(err.Error(), step+" is broken") || got != "" {
				t.Errorf("CreateContainerTap = %q, %v, want no name and the output of the command", got, err)
			}
			if len(b.taps) != 0 {
				t.Errorf("taps after a failed create: %v", tapNames(b))
			}
		})
	}
}

// takenTapChan gives the name of a device that exists, and then mega_tap42.
func takenTapChan() chan string {
	ch := make(chan string, 2)
	ch <- "lo"
	ch <- "mega_tap42"

	return ch
}

// A device that took a name after NewBridges made it broke the create.
func TestTapNameSkipsDevice(t *testing.T) {
	// stopTap stops the capture id and returns the name of its tap
	stopTap := func(b *Bridge, id int, err error) (string, error) {
		if err != nil {
			return "", err
		}
		info, _ := b.CaptureInfo(id)
		return info.Tap, b.StopCapture(id)
	}

	for name, create := range map[string]func(*Bridge) (string, error){
		"CreateTapName": func(b *Bridge) (string, error) { return b.CreateTapName(), nil },
		"CreateHostTap": func(b *Bridge) (string, error) { return b.CreateHostTap("", 5) },
		"CreateContainerTap": func(b *Bridge) (string, error) {
			return b.CreateContainerTap("", "ns", "00:11:22:33:44:55", 5, 0)
		},
		"Capture": func(b *Bridge) (string, error) {
			id, err := b.Capture(os.DevNull)
			return stopTap(b, id, err)
		},
		"StartEdgeStream": func(b *Bridge) (string, error) {
			id, err := b.StartEdgeStream(EdgeSelector{Namespace: "exp"}, CaptureConfig{}, newFailWriter(t), MirrorTags{Namespace: "exp"})
			return stopTap(b, id, err)
		},
		"AddTunnel": func(b *Bridge) (string, error) {
			clear(b.tunnels)
			err := b.AddTunnel(TunnelGRE, "10.0.0.1", "")
			return strings.Join(slices.Collect(maps.Keys(b.tunnels)), " "), err
		},
	} {
		t.Run(name, func(t *testing.T) {
			useFakeCommands(t)
			useFakeSources(t, newFakeSource())

			oldIPv6 := disableIPv6
			t.Cleanup(func() { disableIPv6 = oldIPv6 })
			disableIPv6 = func(string) error { return nil }

			b := edgeBridge()
			b.tapChan = takenTapChan()
			if got, err := create(b); err != nil || got != "mega_tap42" {
				t.Errorf("got the tap %q, %v, want mega_tap42", got, err)
			}
		})
	}
}

// The name of a recovered tap whose device went away broke the create of a tap.
func TestTapNameSkipsRecord(t *testing.T) {
	b0, b1 := newTestBridge(&fakeReaper{}), newTestBridge(&fakeReaper{})
	b0.Name, b1.Name = "b0", "b1"
	b0.bridges = bridgesWith(b0, b1).bridges
	b0.tapChan = make(chan string, 3)

	for name, b := range map[string]*Bridge{"mmtrec0": b0, "mmtrec1": b1} {
		if err := b.RecoverTap(name, "", 5, false); err != nil {
			t.Fatal(err)
		}
		b0.tapChan <- name
	}
	b0.tapChan <- "mega_tap42"

	if got := b0.CreateTapName(); got != "mega_tap42" {
		t.Errorf("CreateTapName() = %q, want mega_tap42", got)
	}
}

// CreateTap makes a real device, so it is not in TestTapNameSkipsDevice.
func TestCreateTapSkipsDevice(t *testing.T) {
	testenv.NetNS(t)
	requireNetAdmin(t)
	useFakeCommands(t)
	cleanupLinks(t, "mega_tap42")

	b := newTestBridge(ovsReaper{})
	b.tapChan = takenTapChan()
	if got, err := b.CreateTap("", "", 5); err != nil || got != "mega_tap42" {
		t.Errorf("CreateTap() = %q, %v, want mega_tap42", got, err)
	}
}

// The tap of a disconnected interface is a device that is on no bridge. A create
// that fails leaves no device.
func TestCreateTapNoBridge(t *testing.T) {
	testenv.NetNS(t)
	requireNetAdmin(t)
	useFakeCommands(t)
	cleanupLinks(t, "mega_tap42")

	b := newTestBridge(ovsReaper{})
	bs := bridgesWith(b)
	up := upInterface

	bs.tapChan = takenTapChan()
	fail := errors.New("no such device")
	upInterface = func(string, bool) error { return fail }
	if got, err := bs.CreateTap(); !errors.Is(err, fail) || got != "" || linkExists(t, "mega_tap42") {
		t.Errorf("CreateTap() = %q, %v, want %v and no device", got, err, fail)
	}

	upInterface = up
	bs.tapChan = takenTapChan()
	got, err := bs.CreateTap()
	if err != nil || got != "mega_tap42" || !linkExists(t, got) {
		t.Fatalf("CreateTap() = %q, %v, want the device mega_tap42", got, err)
	}
	if tap, err := bs.FindTap(got); err == nil {
		t.Errorf("the tap is on the bridge %v", tap.Bridge)
	}
	if err := b.AddTap(got, "", 5, false); err != nil {
		t.Errorf("AddTap(%v) = %v", got, err)
	}

	bs.tapChan = make(chan string, 1)
	bs.tapChan <- "this_name_is_too_long"
	if got, err := bs.CreateTap(); err == nil || got != "" {
		t.Errorf("CreateTap() = %q, %v, want an error", got, err)
	}
}

// RemoveTap of a destroyed tap forgot the tap, so nothing deleted its device.
func TestRemoveTapAfterDestroy(t *testing.T) {
	useFakeCommands(t)

	r := &fakeReaper{}
	b := newTestBridge(r)
	b.taps["vm"] = &Tap{Name: "vm"}

	if err := b.DestroyTap("vm"); err != nil {
		t.Fatal(err)
	}
	if err := b.RemoveTap("vm"); err != nil {
		t.Errorf("RemoveTap of a destroyed tap: %v", err)
	}
	if err := b.ReapTaps(); err != nil {
		t.Fatal(err)
	}
	if want := [][]string{{"vm"}}; !reflect.DeepEqual(r.links, want) {
		t.Errorf("deleted devices: %v, want %v", r.links, want)
	}
	if err := b.RemoveTap("vm"); err == nil {
		t.Error("RemoveTap of an unknown tap did not fail")
	}
}

func TestHostTapErrors(t *testing.T) {
	m := useOVSModel(t, "test_bridge")
	b := newTestBridge(ovsReaper{})
	bs := bridgesWith(b)

	if _, err := b.CreateHostTap("t0", 5); err != nil {
		t.Fatal(err)
	}
	if _, err := b.CreateHostTap("t0", 6); err == nil {
		t.Error("a second host tap with the same name did not fail")
	}

	fail := errors.New("no such device")
	upInterface = func(string, bool) error { return fail }
	if got, err := b.CreateHostTap("t1", 5); !errors.Is(err, fail) || got != "" {
		t.Errorf("CreateHostTap = %q, %v, want %v", got, err, fail)
	}
	if tap, err := bs.FindTap("t1"); err == nil {
		t.Errorf("FindTap(t1) = %+v after a failed create", tap)
	}

	if err := bs.ReapTaps(); err != nil {
		t.Fatal(err)
	}
	checkTags(t, m, map[string]int{"t0": 5})
}

func TestAddTapExistingPort(t *testing.T) {
	m := useOVSModel(t, "test_bridge")
	b := newTestBridge(ovsReaper{})
	m.ports["t0"] = modelPort{tag: 3, ifaces: []string{"t0"}}

	m.fail = func(cmd []string) bool { return cmd[0] == "del-port" }
	if err := b.AddTap("t0", "", 7, false); err == nil || len(b.taps) != 0 {
		t.Errorf("AddTap = %v with taps %v, want an error and no tap", err, tapNames(b))
	}
	checkTags(t, m, map[string]int{"t0": 3})

	m.fail = nil
	if err := b.AddTap("t0", "", 7, false); err != nil {
		t.Fatal(err)
	}
	checkTags(t, m, map[string]int{"t0": 7})

	if err := b.AddTap("t0", "", 8, false); err == nil {
		t.Error("AddTap of a tap on the bridge did not fail")
	}

	// a failed RemoveTap keeps the tap
	m.fail = func(cmd []string) bool { return cmd[0] == "del-port" }
	if err := b.RemoveTap("t0"); err == nil || b.taps["t0"] == nil {
		t.Errorf("RemoveTap = %v with taps %v, want an error and t0", err, tapNames(b))
	}
}

func TestRecoverTap(t *testing.T) {
	b := newTestBridge(&fakeReaper{})
	bs := bridgesWith(b)

	for name, host := range map[string]bool{"host": true, "vm": false} {
		if err := b.RecoverTap(name, "00:11:22:33:44:55", 7, host); err != nil {
			t.Fatal(err)
		}
	}

	want := Tap{Name: "host", Bridge: b.Name, VLAN: 7, MAC: "00:11:22:33:44:55", Host: true, qosUnknown: true}
	if got := bs.HostTaps(); !reflect.DeepEqual(got, []Tap{want}) {
		t.Errorf("HostTaps() = %+v, want %+v", got, want)
	}
}

func TestSetTapQinQ(t *testing.T) {
	var fail bool
	cmds := failOVS(t, &fail, "ovs down")
	b := newTestBridge(&fakeReaper{})

	if err := b.SetTapQinQ("t0", 7); err != nil {
		t.Fatal(err)
	}
	if want := "set port t0 vlan_mode=dot1q-tunnel tag=7"; !cmds.has(want) {
		t.Errorf("missing command %q in %q", want, cmds.cmds)
	}

	fail = true
	if err := b.SetTapQinQ("t0", 7); err == nil || !strings.Contains(err.Error(), "ovs down") {
		t.Errorf("SetTapQinQ = %v, want the error of ovs-vsctl", err)
	}
}

func TestCreateContainerTap(t *testing.T) {
	cmds := useFakeCommands(t)

	const mac = "00:11:22:33:44:55"
	b := newTestBridge(ovsReaper{})
	b.tapChan = testTapChan()

	name, err := b.CreateContainerTap("", "ns", mac, 5, 1)
	if err != nil || name != "mega_tap42" {
		t.Fatalf("CreateContainerTap = %q, %v, want mega_tap42", name, err)
	}
	for _, want := range []string{
		"ip link add mega_tap42 type veth peer veth1 netns ns",
		"up interface mega_tap42 promisc=false",
		"ip netns exec ns ip link set dev veth1 address " + mac,
		"add-port test_bridge mega_tap42 tag=5",
	} {
		if !cmds.has(want) {
			t.Errorf("missing command %q in %q", want, cmds.cmds)
		}
	}
	if tap, err := bridgesWith(b).FindTap(name); err != nil || tap.MAC != mac || tap.VLAN != 5 || tap.Host {
		t.Errorf("FindTap = %+v, %v", tap, err)
	}

	n := len(cmds.cmds)
	if _, err := b.CreateContainerTap(name, "ns", mac, 5, 1); err == nil {
		t.Error("a second tap with the same name did not fail")
	}
	if len(cmds.cmds) != n {
		t.Errorf("commands for a taken name: %q", cmds.cmds[n:])
	}
}

func TestCreateTapCleansUp(t *testing.T) {
	testenv.NetNS(t)
	requireNetAdmin(t)

	const name = "mmtundo"
	cleanupLinks(t, name)

	fail := errors.New("ovs down")
	useFakeCommands(t)
	ovsExec = func([]string) (string, error) { return fail.Error(), fail }

	b := newTestBridge(ovsReaper{})
	if got, err := b.CreateTap(name, "", 5); err == nil || !strings.Contains(err.Error(), fail.Error()) || got != "" {
		t.Errorf("CreateTap = %q, %v, want %v", got, err, fail)
	}
	if linkExists(t, name) {
		t.Error("the device exists after the failed create")
	}

	// the first error counts when the clean-up fails too
	upInterface = func(name string, _ bool) error {
		if err := destroyTap(name); err != nil {
			t.Error(err)
		}
		return errors.New("up failed")
	}
	if got, err := b.CreateTap(name, "", 5); err == nil || err.Error() != "up failed" || got != "" {
		t.Errorf("CreateTap = %q, %v, want the error of the first step", got, err)
	}
}
