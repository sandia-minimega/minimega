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

// useFixedClkTck sets the clock tick rate so that the tbf burst is stable.
func useFixedClkTck(t *testing.T) {
	t.Helper()
	old := clkTck
	t.Cleanup(func() { clkTck = old })
	clkTck = 100
}

// recordQosCmds replaces processExec with a function that records each
// command and returns the error that fail returns for it.
func recordQosCmds(t *testing.T, fail func(cmd string) error) *[]string {
	t.Helper()
	old := processExec
	t.Cleanup(func() { processExec = old })

	var cmds []string
	processExec = func(args []string) (string, error) {
		cmd := strings.Join(args, " ")
		cmds = append(cmds, cmd)
		if fail != nil {
			if err := fail(cmd); err != nil {
				return "tc failed", err
			}
		}
		return "", nil
	}

	return &cmds
}

func TestQosArgs(t *testing.T) {
	useFixedClkTck(t)

	const netem = "tc qdisc replace root dev mega_tap0 netem"

	cases := []struct {
		name string
		q    qos
		want string
		err  bool
	}{
		{name: "rate only", q: qos{Rate: "1mbit"},
			want: "tc qdisc replace root dev mega_tap0 tbf rate 1mbit burst 10.000kbit latency 20ms"},
		{name: "rate only kbit", q: qos{Rate: "500kbit"},
			want: "tc qdisc replace root dev mega_tap0 tbf rate 500kbit burst 5.000kbit latency 20ms"},
		{name: "rate only gbit", q: qos{Rate: "1gbit"},
			want: "tc qdisc replace root dev mega_tap0 tbf rate 1gbit burst 10000.000kbit latency 20ms"},
		{name: "delay only", q: qos{Delay: "100ms"}, want: netem + " delay 100ms"},
		{name: "loss only", q: qos{Loss: "5"}, want: netem + " loss 5"},
		{name: "delay and loss", q: qos{Delay: "100ms", Loss: "5"}, want: netem + " delay 100ms loss 5"},
		{name: "rate and delay", q: qos{Rate: "1mbit", Delay: "100ms"}, want: netem + " delay 100ms rate 1mbit"},
		{name: "rate and loss", q: qos{Rate: "1mbit", Loss: "0.50"}, want: netem + " loss 0.50 rate 1mbit"},
		{name: "all three", q: qos{Rate: "2mbit", Delay: "200ms", Loss: "5"},
			want: netem + " delay 200ms loss 5 rate 2mbit"},
		{name: "empty", q: qos{}, err: true},
		{name: "bad rate unit", q: qos{Rate: "1mb"}, err: true},
		{name: "bad rate unit with delay", q: qos{Rate: "1mb", Delay: "100ms"}, err: true},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := qosArgs("mega_tap0", c.q)
			if c.err {
				if err == nil {
					t.Fatalf("qosArgs(%+v) = %q, want error", c.q, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("qosArgs(%+v): %v", c.q, err)
			}
			if s := strings.Join(got, " "); s != c.want {
				t.Errorf("qosArgs(%+v)\n got %q\nwant %q", c.q, s, c.want)
			}
		})
	}
}

// TestTapQos applies qos options one at a time, as "qos add" does, and checks
// the tc command and the stored constraints after each step.
func TestTapQos(t *testing.T) {
	const (
		netem = "tc qdisc replace root dev mega_tap0 netem"
		del   = "tc qdisc del dev mega_tap0 root"
	)

	type step struct {
		op      *QosOption // nil removes the qos
		del     bool       // the step first deletes an old root qdisc
		wantCmd string     // empty when no command runs
		want    []QosOption
	}

	cases := []struct {
		name  string
		steps []step
	}{
		{
			name: "rate then delay",
			steps: []step{
				{op: &QosOption{Rate, "1mbit"}, del: true,
					wantCmd: "tc qdisc replace root dev mega_tap0 tbf rate 1mbit burst 10.000kbit latency 20ms",
					want:    []QosOption{{Rate, "1mbit"}}},
				{op: &QosOption{Delay, "100ms"},
					wantCmd: netem + " delay 100ms rate 1mbit",
					want:    []QosOption{{Rate, "1mbit"}, {Delay, "100ms"}}},
				{wantCmd: del},
			},
		},
		{
			name: "loss, delay, then rate",
			steps: []step{
				{op: &QosOption{Loss, "5"}, del: true, wantCmd: netem + " loss 5",
					want: []QosOption{{Loss, "5"}}},
				{op: &QosOption{Delay, "100ms"}, wantCmd: netem + " delay 100ms loss 5",
					want: []QosOption{{Loss, "5"}, {Delay, "100ms"}}},
				{op: &QosOption{Rate, "1mbit"}, wantCmd: netem + " delay 100ms loss 5 rate 1mbit",
					want: []QosOption{{Rate, "1mbit"}, {Loss, "5"}, {Delay, "100ms"}}},
				{op: &QosOption{Delay, "200ms"}, wantCmd: netem + " delay 200ms loss 5 rate 1mbit",
					want: []QosOption{{Rate, "1mbit"}, {Loss, "5"}, {Delay, "200ms"}}},
				{op: &QosOption{Rate, "2mbit"}, wantCmd: netem + " delay 200ms loss 5 rate 2mbit",
					want: []QosOption{{Rate, "2mbit"}, {Loss, "5"}, {Delay, "200ms"}}},
				{op: &QosOption{Loss, "0.50"}, wantCmd: netem + " delay 200ms loss 0.50 rate 2mbit",
					want: []QosOption{{Rate, "2mbit"}, {Loss, "0.50"}, {Delay, "200ms"}}},
				{wantCmd: del},
			},
		},
		{
			name: "rate then loss",
			steps: []step{
				{op: &QosOption{Rate, "1mbit"}, del: true,
					wantCmd: "tc qdisc replace root dev mega_tap0 tbf rate 1mbit burst 10.000kbit latency 20ms",
					want:    []QosOption{{Rate, "1mbit"}}},
				{op: &QosOption{Loss, "5"}, wantCmd: netem + " loss 5 rate 1mbit",
					want: []QosOption{{Rate, "1mbit"}, {Loss, "5"}}},
				{wantCmd: del},
			},
		},
		{
			name: "remove without qos",
			steps: []step{
				{},
			},
		},
		{
			name: "add after remove",
			steps: []step{
				{op: &QosOption{Delay, "100ms"}, del: true, wantCmd: netem + " delay 100ms",
					want: []QosOption{{Delay, "100ms"}}},
				{wantCmd: del},
				{op: &QosOption{Rate, "1mbit"}, del: true,
					wantCmd: "tc qdisc replace root dev mega_tap0 tbf rate 1mbit burst 10.000kbit latency 20ms",
					want:    []QosOption{{Rate, "1mbit"}}},
			},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			useFixedClkTck(t)
			cmds := recordQosCmds(t, nil)
			tap := &Tap{Name: "mega_tap0"}

			for i, s := range c.steps {
				before := len(*cmds)

				var err error
				if s.op != nil {
					err = tap.addQos(*s.op)
				} else {
					err = tap.removeQos()
				}
				if err != nil {
					t.Fatalf("step %d: %v", i, err)
				}

				var want []string
				if s.del {
					want = append(want, del)
				}
				if s.wantCmd != "" {
					want = append(want, s.wantCmd)
				}
				if ran := (*cmds)[before:]; !slices.Equal(ran, want) {
					t.Errorf("step %d commands\n got %q\nwant %q", i, ran, want)
				}

				var got []QosOption
				if tap.qos != nil {
					got = tap.getQos()
				}
				if !reflect.DeepEqual(got, s.want) {
					t.Errorf("step %d qos = %v, want %v", i, got, s.want)
				}
			}
		})
	}
}

// TestTapQosFailure checks that a failed tc command clears the qdisc and every
// stored constraint.
func TestTapQosFailure(t *testing.T) {
	useFixedClkTck(t)
	cmds := recordQosCmds(t, func(cmd string) error {
		if strings.Contains(cmd, " rate ") && strings.Contains(cmd, " netem ") {
			return errors.New("exit status 2")
		}
		return nil
	})
	tap := &Tap{Name: "mega_tap0"}

	if err := tap.addQos(QosOption{Delay, "100ms"}); err != nil {
		t.Fatal(err)
	}
	err := tap.addQos(QosOption{Rate, "1mbit"})
	if err == nil || err.Error() != "tc failed" {
		t.Fatalf("addQos error = %v, want tc failed", err)
	}
	if tap.qos != nil {
		t.Errorf("qos after failure = %+v, want nil", *tap.qos)
	}

	want := []string{
		"tc qdisc del dev mega_tap0 root",
		"tc qdisc replace root dev mega_tap0 netem delay 100ms",
		"tc qdisc replace root dev mega_tap0 netem delay 100ms rate 1mbit",
		"tc qdisc del dev mega_tap0 root",
	}
	if !reflect.DeepEqual(*cmds, want) {
		t.Errorf("commands\n got %q\nwant %q", *cmds, want)
	}
}

// TestTapQosInvalidRate checks that a rate that tc cannot use leaves the
// constraints and the qdisc unchanged.
func TestTapQosInvalidRate(t *testing.T) {
	useFixedClkTck(t)
	cmds := recordQosCmds(t, nil)
	tap := &Tap{Name: "mega_tap0"}

	if err := tap.addQos(QosOption{Delay, "100ms"}); err != nil {
		t.Fatal(err)
	}
	if err := tap.addQos(QosOption{Rate, "1mb"}); err == nil {
		t.Fatal("addQos with rate 1mb succeeded")
	}
	if got, want := tap.getQos(), []QosOption{{Delay, "100ms"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("qos = %v, want %v", got, want)
	}
	want := []string{
		"tc qdisc del dev mega_tap0 root",
		"tc qdisc replace root dev mega_tap0 netem delay 100ms",
	}
	if !slices.Equal(*cmds, want) {
		t.Errorf("commands\n got %q\nwant %q", *cmds, want)
	}
}

// TestTapQosDeletesOldQdisc checks that the first qos on a tap with no qos
// state deletes the root qdisc before the replace. The device can keep a
// netem qdisc from an earlier tap struct, and a netem replace without rate
// keeps its rate. A failed delete, as for a tap with no qdisc, does not stop
// the replace.
func TestTapQosDeletesOldQdisc(t *testing.T) {
	const (
		del     = "tc qdisc del dev mega_tap0 root"
		loss    = "tc qdisc replace root dev mega_tap0 netem loss 5"
		lossDel = "tc qdisc replace root dev mega_tap0 netem delay 50ms loss 5"
	)

	cmds := recordQosCmds(t, func(cmd string) error {
		if cmd == del {
			return errors.New("exit status 2")
		}
		return nil
	})
	tap := &Tap{Name: "mega_tap0"}

	if err := tap.addQos(QosOption{Loss, "5"}); err != nil {
		t.Fatalf("first add: %v", err)
	}
	if err := tap.addQos(QosOption{Delay, "50ms"}); err != nil {
		t.Fatalf("second add: %v", err)
	}
	if got, want := tap.getQos(), []QosOption{{Loss, "5"}, {Delay, "50ms"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("qos = %v, want %v", got, want)
	}
	if want := []string{del, loss, lossDel}; !slices.Equal(*cmds, want) {
		t.Errorf("commands\n got %q\nwant %q", *cmds, want)
	}
}
