// Copyright 2017-2021 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package bridge

import (
	"errors"
	"fmt"
	"strconv"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// #include <unistd.h>
import "C"

var clkTck = int64(C.sysconf(C._SC_CLK_TCK))

// Qos option types
type QosType int

const (
	Rate QosType = iota
	Loss
	Delay
)

type QosOption struct {
	Type  QosType
	Value string
}

// tc parameters
type qos struct {
	Loss  string
	Delay string
	Rate  string
}

func (t *Tap) removeQos() error {
	if t.qos == nil {
		return nil
	}
	t.qos = nil
	cmd := []string{"tc", "qdisc", "del", "dev", t.Name, "root"}
	return t.qosCmd(cmd)
}

func (t *Tap) addQos(op QosOption) error {
	var next qos
	if t.qos != nil {
		next = *t.qos
	}

	switch op.Type {
	case Loss:
		next.Loss = op.Value
	case Delay:
		next.Delay = op.Value
	case Rate:
		next.Rate = op.Value
	default:
		return errors.New("unreachable")
	}

	cmd, err := qosArgs(t.Name, next)
	if err != nil {
		return err
	}

	if t.qos == nil {
		// The device can keep a qdisc that minimega has no state for, for
		// example after "vm net disconnect" or a restart. Delete it first.
		del := []string{"tc", "qdisc", "del", "dev", t.Name, "root"}
		if out, err := processWrapper(del...); err != nil {
			log.Debug("no old qdisc on %v: %v: %v", t.Name, err, out)
		}
	}

	t.qos = &next
	return t.qosCmd(cmd)
}

// qosArgs returns the tc command that applies q to the tap dev. A rate alone
// uses a tbf qdisc. Delay or loss uses one netem qdisc, which also applies the
// rate when q has one.
//
// A netem replace that omits rate keeps the rate of the netem qdisc that it
// replaces. addQos deletes the root qdisc before the first replace on a tap
// with no qos state, so an old rate cannot stay. After that, the rate is only
// removed together with the qdisc.
func qosArgs(dev string, q qos) ([]string, error) {
	if q.Rate == "" && q.Delay == "" && q.Loss == "" {
		return nil, errors.New("no qos constraints")
	}

	if q.Delay == "" && q.Loss == "" {
		return tbfArgs(dev, q.Rate)
	}

	if q.Rate != "" {
		if _, err := parseRate(q.Rate); err != nil {
			return nil, err
		}
	}

	cmd := []string{
		"tc", "qdisc", "replace", "root", "dev", dev, "netem",
	}

	if q.Delay != "" {
		cmd = append(cmd, "delay", q.Delay)
	}
	if q.Loss != "" {
		cmd = append(cmd, "loss", q.Loss)
	}
	if q.Rate != "" {
		cmd = append(cmd, "rate", q.Rate)
	}

	return cmd, nil
}

// parseRate returns the rate in bit/s for a rate such as 100kbit, 10mbit, or
// 1gbit.
func parseRate(s string) (int64, error) {
	var rate int64
	var unit string
	for i := range s {
		c := s[i]
		if c < '0' || c > '9' {
			unit = s[i:]
			break
		}
		rate = rate*10 + int64(c) - '0'
		if rate < 0 {
			return 0, errors.New("overflow")
		}
	}

	log.Debug("parsed rate: %v, unit: %v", rate, unit)

	switch unit {
	case "gbit":
		rate *= 1000
		fallthrough
	case "mbit":
		rate *= 1000
		fallthrough
	case "kbit":
		rate *= 1000
	default:
		return 0, errors.New("invalid rate unit")
	}

	return rate, nil
}

func tbfArgs(dev, r string) ([]string, error) {
	rate, err := parseRate(r)
	if err != nil {
		return nil, err
	}

	// compute minimum burst by dividing rate by HZ, convert to kbit
	burst := strconv.FormatFloat(float64(rate)/float64(clkTck)/1000.0, 'f', 3, 64) + "kbit"

	log.Debug("computed burst for rate %v (%v): %v", r, rate, burst)

	return []string{
		"tc", "qdisc", "replace", "root", "dev", dev, "tbf",
		"rate", r, "burst", burst, "latency", "20ms",
	}, nil
}

// Execute a qos command string
func (t *Tap) qosCmd(cmd []string) error {
	log.Debug("received qos command for %v: `%v`", t.Name, cmd)
	out, err := processWrapper(cmd...)
	if err != nil {
		// Clean up
		err = errors.New(out)
		t.removeQos()
	}
	return err
}

func (t *Tap) getQos() []QosOption {
	var ops []QosOption

	if t.qos.Rate != "" {
		ops = append(ops, QosOption{Rate, t.qos.Rate})
	}
	if t.qos.Loss != "" {
		ops = append(ops, QosOption{Loss, t.qos.Loss})
	}
	if t.qos.Delay != "" {
		ops = append(ops, QosOption{Delay, t.qos.Delay})
	}

	return ops
}

func (b *Bridge) RemoveQos(tap string) error {
	bridgeLock.Lock()
	defer bridgeLock.Unlock()

	log.Info("clearing qos for tap %s", tap)

	t, ok := b.taps[tap]
	if !ok {
		return fmt.Errorf("tap %s not found", tap)
	}
	return t.removeQos()
}

func (b *Bridge) UpdateQos(tap string, op QosOption) error {
	bridgeLock.Lock()
	defer bridgeLock.Unlock()

	log.Info("updating qos for tap %s", tap)

	t, ok := b.taps[tap]
	if !ok {
		return fmt.Errorf("tap %s not found", tap)
	}

	return t.addQos(op)
}

func (b *Bridge) GetQos(tap string) []QosOption {
	bridgeLock.Lock()
	defer bridgeLock.Unlock()

	t, ok := b.taps[tap]
	if !ok {
		return nil
	}
	if t.qos == nil {
		return nil
	}
	return t.getQos()
}
