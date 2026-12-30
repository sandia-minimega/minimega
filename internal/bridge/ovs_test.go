// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package bridge

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// exitStatus is an ovsExec error with an exit status, like *exec.ExitError.
type exitStatus int

func (e exitStatus) Error() string { return fmt.Sprintf("exit status %d", int(e)) }
func (e exitStatus) ExitCode() int { return int(e) }

// ovsReply is the output and the error of one fake ovs-vsctl command.
type ovsReply struct {
	out string
	err error
}

// fakeOVSReplies makes ovsExec answer each command from replies, by the first
// argument, and records the commands. Other commands succeed.
func fakeOVSReplies(t *testing.T, replies map[string]ovsReply) *fakeCommands {
	t.Helper()

	f := useFakeCommands(t)
	ovsExec = func(args []string) (string, error) {
		f.add(strings.Join(args, " "))

		r := replies[args[0]]
		return r.out, r.err
	}

	return f
}

// setupFailed is the reply of Open vSwitch 3.6 and later when the transaction
// committed but ovs-vswitchd failed to set up the interface.
func setupFailed(iface string) ovsReply {
	return ovsReply{"ovs-vsctl: Error detected while setting up '" + iface + "': could not open network device " + iface + " (No such device).  See ovs-vswitchd log for details.\n", exitStatus(65)}
}

func TestOVSAddBridge(t *testing.T) {
	failed := ovsReply{"ovs-vsctl: cannot create a bridge named mega_bridge because a bridge named mega_bridge already exists\n", exitStatus(1)}

	for _, tc := range []struct {
		name    string
		replies map[string]ovsReply
		created bool
		wantErr string
		cmds    []string
	}{
		{
			name:    "new bridge",
			created: true,
			cmds:    []string{"add-br mega_bridge"},
		},
		{
			name:    "bridge exists",
			replies: map[string]ovsReply{"add-br": failed},
			cmds:    []string{"add-br mega_bridge", "br-exists mega_bridge"},
		},
		{
			name: "port has the name",
			replies: map[string]ovsReply{
				"add-br":    {"ovs-vsctl: cannot create a bridge named mega_bridge because a port named mega_bridge already exists on bridge phenix\n", exitStatus(1)},
				"br-exists": {"", exitStatus(2)},
			},
			wantErr: "a port named mega_bridge already exists on bridge phenix",
			cmds:    []string{"add-br mega_bridge", "br-exists mega_bridge"},
		},
		{
			name: "br-exists fails",
			replies: map[string]ovsReply{
				"add-br":    failed,
				"br-exists": {"ovs-vsctl: unix:/var/run/openvswitch/db.sock: database connection failed\n", exitStatus(1)},
			},
			wantErr: "add bridge failed",
			cmds:    []string{"add-br mega_bridge", "br-exists mega_bridge"},
		},
		{
			name: "other error",
			replies: map[string]ovsReply{
				"add-br":    {"ovs-vsctl: database connection failed\n", exitStatus(1)},
				"br-exists": {"", exitStatus(2)},
			},
			wantErr: "database connection failed",
			cmds:    []string{"add-br mega_bridge", "br-exists mega_bridge"},
		},
		{
			name:    "interface setup fails after commit",
			replies: map[string]ovsReply{"add-br": setupFailed("mega_bridge")},
			wantErr: "Error detected while setting up 'mega_bridge'",
			cmds:    []string{"add-br mega_bridge"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := fakeOVSReplies(t, tc.replies)

			created, err := ovsAddBridge("mega_bridge")
			if tc.wantErr == "" && err != nil {
				t.Fatalf("got error %v", err)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("got error %v, want an error with %q", err, tc.wantErr)
			}
			if created != tc.created {
				t.Errorf("got created %v, want %v", created, tc.created)
			}
			if !reflect.DeepEqual(f.cmds, tc.cmds) {
				t.Errorf("got commands %q, want %q", f.cmds, tc.cmds)
			}
		})
	}
}

func TestOVSBridgeExists(t *testing.T) {
	for _, tc := range []struct {
		err    error
		exists bool
		fails  bool
	}{
		{err: nil, exists: true},
		{err: exitStatus(2)},
		{err: exitStatus(1), fails: true},
		{err: errors.New("exec: \"ovs-vsctl\": executable file not found in $PATH"), fails: true},
	} {
		t.Run(fmt.Sprint(tc.err), func(t *testing.T) {
			fakeOVSReplies(t, map[string]ovsReply{"br-exists": {"", tc.err}})

			exists, err := ovsBridgeExists("mega_bridge")
			if (err != nil) != tc.fails {
				t.Fatalf("got error %v, want an error %v", err, tc.fails)
			}
			if exists != tc.exists {
				t.Errorf("got exists %v, want %v", exists, tc.exists)
			}
		})
	}
}

func TestOVSAddPort(t *testing.T) {
	conflict := ovsReply{"ovs-vsctl: cannot create a port named mega_tap1 because a port named mega_tap1 already exists on bridge mega_bridge\n", exitStatus(1)}

	for _, tc := range []struct {
		name    string
		replies map[string]ovsReply
		exists  bool
		wantErr string
		cmds    []string
	}{
		{
			name: "new port",
			cmds: []string{"add-port mega_bridge mega_tap1 tag=101 -- set Interface mega_tap1 type=internal"},
		},
		{
			name: "port on this bridge",
			replies: map[string]ovsReply{
				"add-port":   conflict,
				"port-to-br": {"mega_bridge\n", nil},
			},
			exists: true,
			cmds:   []string{"add-port mega_bridge mega_tap1 tag=101 -- set Interface mega_tap1 type=internal", "port-to-br mega_tap1"},
		},
		{
			name: "port on another bridge",
			replies: map[string]ovsReply{
				"add-port":   {"ovs-vsctl: cannot create a port named mega_tap1 because a port named mega_tap1 already exists on bridge phenix\n", exitStatus(1)},
				"port-to-br": {"phenix\n", nil},
			},
			wantErr: "already exists on bridge phenix",
			cmds:    []string{"add-port mega_bridge mega_tap1 tag=101 -- set Interface mega_tap1 type=internal", "port-to-br mega_tap1"},
		},
		{
			name: "other error",
			replies: map[string]ovsReply{
				"add-port":   {"ovs-vsctl: no bridge named mega_bridge\n", exitStatus(1)},
				"port-to-br": {"ovs-vsctl: no port named mega_tap1\n", exitStatus(1)},
			},
			wantErr: "no bridge named mega_bridge",
			cmds:    []string{"add-port mega_bridge mega_tap1 tag=101 -- set Interface mega_tap1 type=internal", "port-to-br mega_tap1"},
		},
		{
			name: "interface setup fails after commit",
			replies: map[string]ovsReply{
				"add-port":   setupFailed("mega_tap1"),
				"port-to-br": {"mega_bridge\n", nil},
			},
			wantErr: "Error detected while setting up 'mega_tap1'",
			cmds:    []string{"add-port mega_bridge mega_tap1 tag=101 -- set Interface mega_tap1 type=internal"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := fakeOVSReplies(t, tc.replies)

			err := ovsAddPort("mega_bridge", "mega_tap1", 101, true)
			if tc.exists != (err == errAlreadyExists) {
				t.Fatalf("got error %v, want errAlreadyExists %v", err, tc.exists)
			}
			if tc.wantErr == "" && !tc.exists && err != nil {
				t.Fatalf("got error %v", err)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("got error %v, want an error with %q", err, tc.wantErr)
			}
			if !reflect.DeepEqual(f.cmds, tc.cmds) {
				t.Errorf("got commands %q, want %q", f.cmds, tc.cmds)
			}
		})
	}
}

// TestAddTapOnBridge checks that addTap adds a port again when the port is
// already on the bridge, and that it does not delete a port on another bridge.
func TestAddTapOnBridge(t *testing.T) {
	for _, tc := range []struct {
		bridge string
		fails  bool
		cmds   []string
	}{
		{
			bridge: "test_bridge",
			cmds: []string{
				"add-port test_bridge mega_tap1 tag=101",
				"port-to-br mega_tap1",
				"--if-exists del-port test_bridge mega_tap1",
				"add-port test_bridge mega_tap1 tag=101",
			},
		},
		{
			bridge: "phenix",
			fails:  true,
			cmds: []string{
				"add-port test_bridge mega_tap1 tag=101",
				"port-to-br mega_tap1",
			},
		},
	} {
		t.Run(tc.bridge, func(t *testing.T) {
			f := useFakeCommands(t)

			adds := 0
			ovsExec = func(args []string) (string, error) {
				f.add(strings.Join(args, " "))

				switch args[0] {
				case "add-port":
					if adds++; adds == 1 {
						return "ovs-vsctl: cannot create a port named mega_tap1 because a port named mega_tap1 already exists on bridge " + tc.bridge + "\n", exitStatus(1)
					}
				case "port-to-br":
					return tc.bridge + "\n", nil
				}

				return "", nil
			}

			b := testBridge()
			err := b.addTap("mega_tap1", "00:00:00:00:00:01", 101, false)
			if (err != nil) != tc.fails {
				t.Fatalf("got error %v, want an error %v", err, tc.fails)
			}
			if _, ok := b.taps["mega_tap1"]; ok == tc.fails {
				t.Errorf("got tap on bridge %v, want %v", ok, !tc.fails)
			}
			if !reflect.DeepEqual(f.cmds, tc.cmds) {
				t.Errorf("got commands %q, want %q", f.cmds, tc.cmds)
			}
		})
	}
}

// TestOVSCmdWrapperKeepsOutput checks that an error keeps the command and the
// output of ovs-vsctl for all error text.
func TestOVSCmdWrapperKeepsOutput(t *testing.T) {
	for _, out := range []string{
		"ovs-vsctl: no port named mega_tap1\n",
		"ovs-vsctl: cannot create a port named mega_tap1 because a port named mega_tap1 already exists on bridge phenix\n",
	} {
		fakeOVSReplies(t, map[string]ovsReply{"get": {out, exitStatus(1)}})

		_, err := ovsCmdWrapper([]string{"get", "port", "mega_tap1"})
		if err == nil || !strings.Contains(err.Error(), "get port mega_tap1") || !strings.Contains(err.Error(), strings.TrimSpace(out)) {
			t.Errorf("got error %v, want the command and %q", err, out)
		}
	}
}

func TestListSystemPorts(t *testing.T) {
	// A host tap, a tunnel, and a bridge have no type system, also when the
	// port has the name of a VM tap. mega_tap5 and mega_tap6 are in a bond.
	cmds := fakeOVSDB(t, map[string]string{
		"Port": `{"data":[["mega_tap0"],["mega_tap1"],["mega_tap2"],["mega_tap3"],["mega_tap4"],["mega_bridge"],["mega_bond0"],["eth1"]],"headings":["name"]}`,
		"Interface": `{"data":[["mega_tap0",""],["mega_tap1","internal"],["mega_tap2","vxlan"],["mega_tap3","gre"],["mega_tap4","system"],` +
			`["mega_bridge","internal"],["mega_tap5",""],["mega_tap6",""],["eth1",""]],"headings":["name","type"]}`,
	}, 0)

	got, err := ListSystemPorts()
	if want := []string{"mega_tap0", "mega_tap4", "eth1"}; err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("ListSystemPorts() = %q, %v, want %q", got, err, want)
	}
	if want := []string{
		"ovs-vsctl --format=json --columns=name list Port",
		"ovs-vsctl --format=json --columns=name,type list Interface",
	}; !reflect.DeepEqual(cmds.cmds, want) {
		t.Errorf("commands = %q, want %q", cmds.cmds, want)
	}

	// A host without Open vSwitch.
	fakeOVSReplies(t, map[string]ovsReply{"--format=json": {"", errors.New("executable file not found in $PATH")}})
	if got, err := ListSystemPorts(); err == nil {
		t.Errorf("ListSystemPorts() without ovs-vsctl = %q, want an error", got)
	}
}

func TestDeletePorts(t *testing.T) {
	cmds := fakeOVSReplies(t, nil)

	if err := DeletePorts(nil); err != nil || len(cmds.cmds) != 0 {
		t.Errorf("DeletePorts(nil) = %v with the commands %q, want none", err, cmds.cmds)
	}

	if err := DeletePorts([]string{"mega_tap0", "mega_tap7"}); err != nil {
		t.Errorf("DeletePorts() = %v", err)
	}
	if want := []string{"-- --if-exists del-port mega_tap0 -- --if-exists del-port mega_tap7"}; !reflect.DeepEqual(cmds.cmds, want) {
		t.Errorf("commands = %q, want one transaction %q", cmds.cmds, want)
	}

	// A long list is more than one transaction, and a failed one does not stop
	// the others.
	cmds = fakeOVSReplies(t, map[string]ovsReply{"--": {"database is down\n", exitStatus(1)}})
	var ports []string
	for i := range 6000 {
		ports = append(ports, fmt.Sprintf("mega_tap%d", i))
	}
	if err := DeletePorts(ports); err == nil || !strings.Contains(err.Error(), "database is down") || strings.Contains(err.Error(), "mega_tap") {
		t.Errorf("DeletePorts() with a failure = %.200v, want a short error", err)
	}

	var got []string
	for _, c := range cmds.cmds {
		if len(c) > ovsBatchArgBytes+100 {
			t.Errorf("transaction of %d bytes, want at most about %d", len(c), ovsBatchArgBytes)
		}
		for _, f := range strings.Fields(c) {
			if strings.HasPrefix(f, "mega_tap") {
				got = append(got, f)
			}
		}
	}
	if len(cmds.cmds) < 2 || !reflect.DeepEqual(got, ports) {
		t.Errorf("%d transactions removed %d ports, want more than one and %d ports", len(cmds.cmds), len(got), len(ports))
	}
}
