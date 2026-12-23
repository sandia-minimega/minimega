// Copyright 2017-2021 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package bridge

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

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

// keptQos has the QoS of the taps that left a bridge, by tap name. RestoreQos
// takes it, because Open vSwitch deletes the qdisc of a device that it adds to a
// bridge. bridgeLock protects it.
var keptQos = map[string]*qos{}

func (t *Tap) removeQos() error {
	if t.qos == nil && !t.qosUnknown {
		return nil
	}
	cmd := []string{"tc", "qdisc", "del", "dev", t.Name, "root"}
	if err := t.qosCmd(cmd); err != nil && !isNoQdisc(err) {
		return err
	}
	t.qos, t.qosUnknown = nil, false
	return nil
}

// isNoQdisc returns true when tc reports that the device does not exist or
// that it has no qdisc to delete.
func isNoQdisc(err error) bool {
	for _, s := range []string{
		"Cannot find device",
		"No such device",
		"Cannot delete qdisc with handle of zero",
		"No such file or directory",
	} {
		if strings.Contains(err.Error(), s) {
			return true
		}
	}
	return false
}

func (t *Tap) addQos(op QosOption) error {
	if op.Type == Rate {
		if _, err := parseRate(op.Value); err != nil {
			return err
		}
	}

	old := t.qos
	t.qos = &qos{}
	if old != nil {
		*t.qos = *old
	}

	// Rate and Loss/Delay are mutually exclusive... warn if we previously had
	// a rate qos and are replacing it with loss/delay (or vice versa).
	switch op.Type {
	case Loss, Delay:
		if t.qos.Rate != "" {
			log.Warn("replacing rate qos with loss/delay on %v", t.Name)
			t.qos.Rate = ""
		}
	case Rate:
		if t.qos.Loss != "" || t.qos.Delay != "" {
			log.Warn("replacing loss/delay qos with rate on %v", t.Name)
			t.qos.Loss = ""
			t.qos.Delay = ""
		}
	}

	var err error

	switch op.Type {
	case Loss:
		t.qos.Loss = op.Value
		err = t.qosNetem()
	case Delay:
		t.qos.Delay = op.Value
		err = t.qosNetem()
	case Rate:
		t.qos.Rate = op.Value
		err = t.qosTbf()
	default:
		return errors.New("unreachable")
	}

	if err != nil {
		// Clean up. When that fails too, the device still has the old qos.
		if err := t.removeQos(); err != nil {
			log.Error("unable to remove qos from %v: %v", t.Name, err)
			t.qos = old
		}
	}

	return err
}

var errRateOverflow = errors.New("rate overflows")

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
		digit := int64(c) - '0'
		if rate > (math.MaxInt64-digit)/10 {
			return 0, errRateOverflow
		}
		rate = rate*10 + digit
	}

	log.Debug("parsed rate: %v, unit: %v", rate, unit)

	factor := int64(1)
	switch unit {
	case "gbit":
		factor *= 1000
		fallthrough
	case "mbit":
		factor *= 1000
		fallthrough
	case "kbit":
		factor *= 1000
	default:
		return 0, errors.New("invalid rate unit")
	}

	if rate > math.MaxInt64/factor {
		return 0, errRateOverflow
	}

	return rate * factor, nil
}

func (t *Tap) qosTbf() error {
	rate, err := parseRate(t.qos.Rate)
	if err != nil {
		return err
	}

	// compute minimum burst by dividing rate by HZ, convert to kbit
	burst := strconv.FormatFloat(float64(rate)/float64(clkTck)/1000.0, 'f', 3, 64) + "kbit"

	log.Debug("computed burst for rate %v (%v): %v", t.qos.Rate, rate, burst)

	cmd := []string{
		"tc", "qdisc", "replace", "root", "dev", t.Name, "tbf",
		"rate", t.qos.Rate, "burst", burst, "latency", "20ms",
	}

	return t.qosCmd(cmd)
}

func (t *Tap) qosNetem() error {
	cmd := []string{
		"tc", "qdisc", "replace", "root", "dev", t.Name, "netem",
	}

	if t.qos.Delay != "" {
		cmd = append(cmd, "delay", t.qos.Delay)
	}
	if t.qos.Loss != "" {
		cmd = append(cmd, "loss", t.qos.Loss)
	}

	return t.qosCmd(cmd)
}

// Execute a qos command string
func (t *Tap) qosCmd(cmd []string) error {
	log.Debug("received qos command for %v: `%v`", t.Name, cmd)
	out, err := processWrapper(cmd...)
	if err != nil {
		if out != "" {
			return errors.New(out)
		}
		return fmt.Errorf("tc failed: %w", err)
	}
	return nil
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

// applyQos gives the device the QoS of the tap again. When tc refuses it, the tap
// has no QoS.
func (t *Tap) applyQos() error {
	if t.qos == nil {
		return nil
	}

	apply := t.qosNetem
	if t.qos.Rate != "" {
		apply = t.qosTbf
	}

	if err := apply(); err != nil {
		t.qos, t.qosUnknown = nil, true
		return fmt.Errorf("unable to restore the qos of tap %v: %w", t.Name, err)
	}

	return nil
}

// RestoreQos gives a tap the QoS that it had before RemoveTap. Call it after
// AddTap. It does nothing when the tap had no QoS.
func (b *Bridge) RestoreQos(tap string) error {
	bridgeLock.Lock()
	defer bridgeLock.Unlock()

	t, ok := b.taps[tap]
	if !ok || keptQos[tap] == nil {
		return nil
	}

	t.qos = keptQos[tap]
	delete(keptQos, tap)

	return t.applyQos()
}

// RemoveKeptQos drops the QoS that RestoreQos would give a tap that is on no
// bridge. It returns false when there is none.
func (b Bridges) RemoveKeptQos(tap string) bool {
	bridgeLock.Lock()
	defer bridgeLock.Unlock()

	_, ok := keptQos[tap]
	delete(keptQos, tap)

	return ok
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
