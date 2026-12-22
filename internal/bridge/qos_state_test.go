// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package bridge

import (
	"errors"
	"reflect"
	"slices"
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

	for rate, want := range map[string]string{
		"18446744073709551615mbit": "rate overflows",
		"18446744073709551gbit":    "rate overflows",
		"5mb":                      "invalid rate unit",
		"5":                        "invalid rate unit",
		"":                         "invalid rate unit",
	} {
		if err := b.UpdateQos("vm", QosOption{Rate, rate}); err == nil || err.Error() != want {
			t.Errorf("error of rate %q: %v, want %v", rate, err, want)
		}
		if got, want := b.GetQos("vm"), []QosOption{{Loss, "5"}}; !reflect.DeepEqual(got, want) {
			t.Errorf("GetQos after rate %q: %v, want %v", rate, got, want)
		}
	}
	if cmds.has("tbf") {
		t.Errorf("tc ran for a bad rate: %q", cmds.cmds)
	}
}

func TestParseRate(t *testing.T) {
	// tc refuses a rate of 0 with its own text
	for in, want := range map[string]int64{
		"0mbit": 0, "9kbit": 9000, "190mbit": 190e6, "1gbit": 1e9,
		"9223372036gbit": 9223372036e9, "9223372036854775kbit": 9223372036854775e3,
	} {
		if got, err := parseRate(in); err != nil || got != want {
			t.Errorf("parseRate(%q) = %v, %v, want %v", in, got, err, want)
		}
	}

	for _, in := range []string{
		"9223372036854776kbit", "9223372036855mbit", "9223372037gbit",
		"9223372036854775808kbit", "36893488147419103232kbit",
	} {
		if got, err := parseRate(in); err == nil || err.Error() != "rate overflows" {
			t.Errorf("parseRate(%q) = %v, %v, want an overflow", in, got, err)
		}
	}
}

func TestQosState(t *testing.T) {
	var out string
	var fail error
	b, cmds := qosBridge(t, &out, &fail)

	if err := b.UpdateQos("none", QosOption{Loss, "5"}); err == nil {
		t.Error("UpdateQos of an unknown tap did not fail")
	}
	if err := b.RemoveQos("none"); err == nil {
		t.Error("RemoveQos of an unknown tap did not fail")
	}
	if got := b.GetQos("none"); got != nil {
		t.Errorf("GetQos of an unknown tap: %v", got)
	}
	if err := b.UpdateQos("vm", QosOption{QosType(9), "5"}); err == nil {
		t.Error("UpdateQos with an unknown type did not fail")
	}
	b.taps["vm"].qos = nil
	if err := b.RemoveQos("vm"); err != nil || len(cmds.cmds) != 0 {
		t.Errorf("RemoveQos of a tap without QoS = %v, and runs %q", err, cmds.cmds)
	}

	steps := []struct {
		op   QosOption
		cmd  string
		want []QosOption
	}{
		{QosOption{Delay, "100ms"}, "delay 100ms", []QosOption{{Delay, "100ms"}}},
		{QosOption{Loss, "5"}, "loss 5", []QosOption{{Loss, "5"}, {Delay, "100ms"}}},
		{QosOption{Rate, "10mbit"}, "rate 10mbit burst 100.000kbit latency", []QosOption{{Rate, "10mbit"}}},
		{QosOption{Rate, "1gbit"}, "rate 1gbit burst 10000.000kbit latency", []QosOption{{Rate, "1gbit"}}},
		{QosOption{Loss, "7"}, "loss 7", []QosOption{{Loss, "7"}}},
		{QosOption{Rate, "99kbit"}, "rate 99kbit burst 0.990kbit latency", []QosOption{{Rate, "99kbit"}}},
		{QosOption{Delay, "9ms"}, "delay 9ms", []QosOption{{Delay, "9ms"}}},
		{QosOption{Rate, "2mbit"}, "rate 2mbit burst 20.000kbit latency", []QosOption{{Rate, "2mbit"}}},
	}
	for _, s := range steps {
		if err := b.UpdateQos("vm", s.op); err != nil {
			t.Fatal(err)
		}
		if !cmds.has(s.cmd) {
			t.Errorf("missing %q in %q", s.cmd, cmds.cmds)
		}
		if got := b.GetQos("vm"); !slices.Equal(got, s.want) {
			t.Errorf("GetQos after %v = %v, want %v", s.op, got, s.want)
		}
	}

	if err := b.RemoveQos("vm"); err != nil {
		t.Fatal(err)
	}
	if got := b.GetQos("vm"); got != nil {
		t.Errorf("GetQos after RemoveQos: %v", got)
	}
	if want := "tc qdisc del dev vm root"; !cmds.has(want) {
		t.Errorf("missing %q in %q", want, cmds.cmds)
	}
}
