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
