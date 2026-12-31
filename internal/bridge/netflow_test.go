// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package bridge

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/gonetflow"
	"github.com/sandia-minimega/minimega/v2/internal/polltest"

	"go.uber.org/goleak"
)

// NewNetflow left the UDP socket and its reader when ovs-vsctl failed.
func TestNewNetflowFailure(t *testing.T) {
	fail := true
	failOVS(t, &fail, "ovs down")

	opt := goleak.IgnoreCurrent()
	b := newTestBridge(&fakeReaper{})

	if nf, err := b.NewNetflow(10); err == nil || !strings.Contains(err.Error(), "ovs down") || nf != nil {
		t.Errorf("NewNetflow = %v, %v, want the error of ovs-vsctl", nf, err)
	}
	if _, err := b.GetNetflow(); !errors.Is(err, ErrNoNetflow) {
		t.Errorf("GetNetflow after a failed NewNetflow: %v, want %v", err, ErrNoNetflow)
	}

	goleak.VerifyNone(t, opt)
}

// A failed destroyNetflow stopped the reader but kept the netflow object, so a
// later capture recorded nothing.
func TestDestroyNetflowFailure(t *testing.T) {
	var fail bool
	failOVS(t, &fail, "ovs down")

	b := newTestBridge(&fakeReaper{})
	if _, err := b.NewNetflow(10); err != nil {
		t.Fatal(err)
	}

	fail = true
	if err := b.DestroyNetflow(); err == nil || !strings.Contains(err.Error(), "ovs down") {
		t.Errorf("DestroyNetflow: %v, want the error of ovs-vsctl", err)
	}

	nf, err := b.GetNetflow()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "nf")
	if err := nf.NewFileWriter(path, gonetflow.RAW, false); err != nil {
		t.Fatal(err)
	}

	conn, err := net.Dial("udp", fmt.Sprintf("127.0.0.1:%d", nf.GetPort()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	// one version 5 packet with one record
	packet := make([]byte, 72)
	packet[1], packet[3] = 5, 1
	polltest.UntilWithin(t, "the netflow file has data", 5*time.Second, func() bool {
		conn.Write(packet)
		fi, err := os.Stat(path)
		return err == nil && fi.Size() > 0
	})

	fail = false
	if err := b.DestroyNetflow(); err != nil {
		t.Fatal(err)
	}
	if _, err := b.GetNetflow(); !errors.Is(err, ErrNoNetflow) {
		t.Errorf("GetNetflow after DestroyNetflow: %v, want %v", err, ErrNoNetflow)
	}
}

// del-br removes the netflow of Open vSwitch, so destroy must stop its reader.
func TestDestroyStopsNetflow(t *testing.T) {
	var fail bool
	failOVS(t, &fail, "ovs down")

	opt := goleak.IgnoreCurrent()
	r := &fakeReaper{}
	b := newTestBridge(r)
	b.preExist = false
	if _, err := b.NewNetflow(10); err != nil {
		t.Fatal(err)
	}

	fail = true
	if err := bridgesWith(b).DestroyBridge(b.Name); err != nil {
		t.Fatal(err)
	}
	if len(r.bridges) != 1 {
		t.Errorf("delBridge calls: %v, want one", r.bridges)
	}

	goleak.VerifyNone(t, opt)
}

func TestNetflowErrors(t *testing.T) {
	var fail bool
	cmds := failOVS(t, &fail, "ovs down")
	b := newTestBridge(&fakeReaper{})

	for name, fn := range map[string]func() error{
		"SetNetflowTimeout": func() error { return b.SetNetflowTimeout(20) },
		"DestroyNetflow":    b.DestroyNetflow,
	} {
		if err := fn(); !errors.Is(err, ErrNoNetflow) {
			t.Errorf("%v without a netflow: %v, want %v", name, err, ErrNoNetflow)
		}
	}

	nf, err := b.NewNetflow(10)
	if err != nil {
		t.Fatal(err)
	}
	if want := fmt.Sprintf(`targets="127.0.0.1:%d" active-timeout=10`, nf.GetPort()); !cmds.has(want) {
		t.Errorf("missing %q in %q", want, cmds.cmds)
	}
	if _, err := b.NewNetflow(10); err == nil {
		t.Error("a second NewNetflow did not fail")
	}
	if got, err := b.GetNetflow(); err != nil || got != nf {
		t.Errorf("GetNetflow = %p, %v, want %p", got, err, nf)
	}

	if err := b.SetNetflowTimeout(20); err != nil {
		t.Fatal(err)
	}
	if want := "set NetFlow test_bridge active_timeout=20"; !cmds.has(want) {
		t.Errorf("missing %q in %q", want, cmds.cmds)
	}
	fail = true
	if err := b.SetNetflowTimeout(30); err == nil || !strings.Contains(err.Error(), "ovs down") {
		t.Errorf("SetNetflowTimeout = %v, want the error of ovs-vsctl", err)
	}

	fail = false
	if err := b.DestroyNetflow(); err != nil {
		t.Fatal(err)
	}
}
