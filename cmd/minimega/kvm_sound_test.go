// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
)

// soundArgs are argument fragments that only a VM with sound has.
var soundArgs = []string{"-audiodev", "audiodev=", "intel-hda", "hda-output", "AC97"}

func TestKVMQemuArgsSound(t *testing.T) {
	nets := func(n int) NetConfigs {
		var res NetConfigs
		for i := 0; i < n; i++ {
			res = append(res, NetConfig{Tap: fmt.Sprintf("mega_tap%d", i), MAC: "00:00:00:00:00:01", Driver: "e1000"})
		}
		return res
	}

	tests := []struct {
		name        string
		sound       string
		backchannel bool
		nets        int
		want        [][]string
		forbidden   []string
	}{
		{
			name: "hda", sound: "hda",
			want: [][]string{
				{"-audiodev", "none,id=sound0"},
				{"-device", "ich9-intel-hda,id=sound,bus=pci.1,addr=0x1"},
				{"-device", "hda-output,bus=sound.0,audiodev=sound0"},
			},
			forbidden: []string{"AC97"},
		},
		{
			name: "ac97", sound: "ac97",
			want: [][]string{
				{"-audiodev", "none,id=sound0"},
				{"-device", "AC97,id=sound,bus=pci.1,addr=0x1,audiodev=sound0"},
			},
			forbidden: []string{"intel-hda", "hda-output"},
		},
		{
			// the slot after one NIC and the miniccc virtio-serial device
			name: "after other devices", sound: "hda", backchannel: true, nets: 1,
			want: [][]string{
				{"-device", "virtio-serial-pci,id=virtio-serial0,bus=pci.1,addr=0x2"},
				{"-device", "ich9-intel-hda,id=sound,bus=pci.1,addr=0x3"},
			},
		},
		{
			// 31 NICs fill the first bridge
			name: "next bridge", sound: "ac97", nets: DEV_PER_BUS - 1,
			want: [][]string{
				{"-device", "pci-bridge,id=pci.2,chassis_nr=2"},
				{"-device", "AC97,id=sound,bus=pci.2,addr=0x1,audiodev=sound0"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := NewVMConfig()
			c.Sound = tt.sound
			c.Backchannel = tt.backchannel
			c.Networks = nets(tt.nets)

			args := c.qemuArgs(3, "/tmp/minimega/3")
			want := append([][]string{{"-vnc", "unix:/tmp/minimega/3/vnc,audiodev=sound0"}}, tt.want...)
			for _, seq := range want {
				if !hasArgSequence(args, seq...) {
					t.Errorf("missing argument sequence %q in %q", seq, args)
				}
			}

			joined := strings.Join(args, " ")
			for _, forbidden := range tt.forbidden {
				if strings.Contains(joined, forbidden) {
					t.Errorf("arguments contain %q: %s", forbidden, joined)
				}
			}
			if n := strings.Count(joined, "-audiodev "); n != 1 {
				t.Errorf("arguments have %d audio backends, want 1: %s", n, joined)
			}
		})
	}
}

func TestKVMQemuArgsNoSound(t *testing.T) {
	c := NewVMConfig()

	joined := strings.Join(c.qemuArgs(3, "/tmp/minimega/3"), " ")
	for _, forbidden := range soundArgs {
		if strings.Contains(joined, forbidden) {
			t.Errorf("arguments without sound contain %q: %s", forbidden, joined)
		}
	}
}

func TestValidSound(t *testing.T) {
	for _, v := range []string{"hda", "ac97"} {
		if err := validSound(VMConfig{}, v); err != nil {
			t.Errorf("validSound(%q) = %v, want no error", v, err)
		}
	}
	for _, v := range []string{"", "HDA", "Ac97", "hda ", "sb16", "none", "hda,ac97"} {
		if err := validSound(VMConfig{}, v); err == nil {
			t.Errorf("validSound(%q) gave no error", v)
		}
	}
}

func TestVMConfigSoundCommand(t *testing.T) {
	ns := &Namespace{Name: "sound-config", Hosts: map[string]bool{}, vmConfig: NewVMConfig()}
	addTestNamespace(t, ns)

	if got := runCmdOK(t, ns, "vm config sound")[0].Response; got != "" {
		t.Errorf("default sound = %q, want none", got)
	}

	runCmdOK(t, ns, "vm config sound ac97")
	if got := runCmdOK(t, ns, "vm config sound")[0].Response; got != "ac97" {
		t.Errorf("sound = %q, want ac97", got)
	}
	if got := ns.vmConfig.String(ns.Name); !strings.Contains(got, "Sound:") || !strings.Contains(got, "ac97") {
		t.Errorf("vm config output does not show the sound device:\n%v", got)
	}

	if got := runCmdErr(t, ns, "vm config sound sb16"); !strings.Contains(got, "invalid sound device") {
		t.Errorf("error for sb16 = %q", got)
	}
	if ns.vmConfig.Sound != "ac97" {
		t.Errorf("a refused value changed sound to %q", ns.vmConfig.Sound)
	}

	runCmdOK(t, ns, "clear vm config sound")
	if ns.vmConfig.Sound != "" {
		t.Errorf("sound after clear = %q, want none", ns.vmConfig.Sound)
	}
}

func TestNewKVMSound(t *testing.T) {
	c := NewVMConfig()
	c.Sound = "sb16" // as the config file of a recovered VM can have
	if _, err := NewKVM("vm", "test", c); err == nil || !strings.Contains(err.Error(), "invalid sound device") {
		t.Errorf("expected an invalid sound device error, got %v", err)
	}

	c = NewVMConfig()
	c.Baremetal = true
	c.Backchannel = false
	c.KernelPath = "/firmware/RTOSDemo.out"
	c.Sound = "hda"
	if _, err := NewKVM("freertos", "test", c); err == nil || !strings.Contains(err.Error(), "sound") {
		t.Errorf("expected a bare-metal sound error, got %v", err)
	}
}

func TestNewAndroidIgnoresSound(t *testing.T) {
	cfg := NewVMConfig()
	cfg.AVDName = "Pixel_6"
	cfg.Sound = "hda"

	vm, err := NewAndroid("phone0", DefaultNamespace, cfg)
	if err != nil {
		t.Fatal(err)
	}
	vm.lock.Unlock()

	if got, err := vm.Info("sound"); err != nil || got != "" {
		t.Errorf("Info(sound) = %q, %v, want none", got, err)
	}

	vmConfig := VMConfig{BaseConfig: vm.BaseConfig, KVMConfig: vm.KVMConfig}
	joined := strings.Join(vmConfig.qemuArgs(4, "/tmp/minimega/4"), " ")
	for _, forbidden := range soundArgs {
		if strings.Contains(joined, forbidden) {
			t.Errorf("arguments of an android VM contain %q: %s", forbidden, joined)
		}
	}
}

func TestVMConfigSoundWriteRead(t *testing.T) {
	c := NewVMConfig()
	c.Sound = "ac97"

	var saved bytes.Buffer
	if err := c.WriteConfig(&saved); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(saved.String(), "vm config sound ac97\n") {
		t.Errorf("written configuration has no sound line:\n%v", saved.String())
	}

	got := NewVMConfig()
	if err := got.ReadConfig(bytes.NewReader(saved.Bytes()), "sound-write-read"); err != nil {
		t.Fatal(err)
	}
	if got.Sound != "ac97" {
		t.Errorf("sound after read = %q, want ac97", got.Sound)
	}

	// a configuration without sound writes no line
	saved.Reset()
	none := NewVMConfig()
	if err := none.WriteConfig(&saved); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(saved.String(), "vm config sound") {
		t.Errorf("configuration without sound has a sound line:\n%v", saved.String())
	}
}

func TestVMInfoSound(t *testing.T) {
	vm := infoKVM(9, "kvm9")
	if got, err := vm.Info("sound"); err != nil || got != "" {
		t.Errorf("Info(sound) = %q, %v, want none", got, err)
	}

	vm.Sound = "ac97"
	if got, err := vm.Info("sound"); err != nil || got != "ac97" {
		t.Errorf("Info(sound) = %q, %v, want ac97", got, err)
	}
}
