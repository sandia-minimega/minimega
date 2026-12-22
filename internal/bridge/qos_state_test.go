// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package bridge

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

// qosBridge returns a bridge with the tap vm, and the commands that it runs.
// tc fails with *out and *err when *err is set.
func qosBridge(t *testing.T, out *string, err *error) (*Bridge, *fakeCommands) {
	t.Helper()

	f := useFakeCommands(t)
	processExec = func(args []string) (string, error) {
		f.add(strings.Join(args, " "))
		if *err != nil {
			return *out, *err
		}
		return "", nil
	}

	b := newTestBridge(&fakeReaper{})
	b.taps["vm"] = &Tap{Name: "vm"}

	return b, f
}

// The error was empty when tc printed nothing, for example when it is missing.
func TestUpdateQosError(t *testing.T) {
	for name, tc := range map[string]struct {
		out   string
		want  string
		exact bool
	}{
		"output":    {"RTNETLINK answers: No such file", "RTNETLINK answers: No such file", true},
		"no output": {"", "exit status 2", false},
	} {
		t.Run(name, func(t *testing.T) {
			fail := errors.New("exit status 2")
			b, _ := qosBridge(t, &tc.out, &fail)

			err := b.UpdateQos("vm", QosOption{Loss, "5"})
			if err == nil {
				t.Fatal("UpdateQos did not fail")
			}
			if got := err.Error(); !strings.Contains(got, tc.want) || tc.exact && got != tc.want {
				t.Errorf("UpdateQos error %q, want %q", got, tc.want)
			}
			if got := b.GetQos("vm"); got != nil {
				t.Errorf("GetQos after a failed tc: %v, want none", got)
			}
		})
	}
}

// A rate that the parser refuses replaced the stored QoS, and tc did not run.
func TestUpdateQosBadRate(t *testing.T) {
	var out string
	var fail error
	b, cmds := qosBridge(t, &out, &fail)

	if err := b.UpdateQos("vm", QosOption{Loss, "5"}); err != nil {
		t.Fatal(err)
	}

	for _, rate := range []string{"18446744073709551615mbit", "5mb", "5", ""} {
		if err := b.UpdateQos("vm", QosOption{Rate, rate}); err == nil {
			t.Errorf("rate %q did not fail", rate)
		}
		if got, want := b.GetQos("vm"), []QosOption{{Loss, "5"}}; !reflect.DeepEqual(got, want) {
			t.Errorf("GetQos after rate %q: %v, want %v", rate, got, want)
		}
	}
	if cmds.has("tbf") {
		t.Errorf("tc ran for a bad rate: %q", cmds.cmds)
	}
}
