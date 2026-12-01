// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"testing"

	"github.com/sandia-minimega/minimega/v2/internal/bridge"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
)

func TestCLIParseQos(t *testing.T) {
	cases := []struct {
		in   string
		want bridge.QosOption
		err  string
	}{
		{in: "qos add foo 0 rate 1 mbit", want: bridge.QosOption{Type: bridge.Rate, Value: "1mbit"}},
		{in: "qos add foo 0 rate 500 kbit", want: bridge.QosOption{Type: bridge.Rate, Value: "500kbit"}},
		{in: "qos add foo 0 rate 0 mbit", err: "rate must be greater than 0"},
		{in: "qos add foo 0 rate 0 gbit", err: "rate must be greater than 0"},
		{in: "qos add foo 0 rate -1 mbit", err: "invalid rate: `-1`"},
		{in: "qos add foo 0 loss 5", want: bridge.QosOption{Type: bridge.Loss, Value: "5"}},
		{in: "qos add foo 0 loss 100", err: "invalid loss: `100`"},
		{in: "qos add foo 0 delay 100", want: bridge.QosOption{Type: bridge.Delay, Value: "100ms"}},
	}

	for _, c := range cases {
		cmd, err := minicli.Compile(c.in)
		if err != nil {
			t.Fatalf("%q: %v", c.in, err)
		}

		got, err := cliParseQos(cmd)
		if c.err != "" {
			if err == nil || err.Error() != c.err {
				t.Errorf("%q: error = %v, want %q", c.in, err, c.err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%q: %v", c.in, err)
			continue
		}
		if got != c.want {
			t.Errorf("%q = %+v, want %+v", c.in, got, c.want)
		}
	}
}
