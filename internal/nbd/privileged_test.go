// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package nbd

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/internal/testenv"
)

var nbdDevice = regexp.MustCompile(`^/dev/nbd[0-9]+$`)

// readSys returns the trimmed content of a sysfs file, or "" on an error.
func readSys(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}

	return strings.TrimSpace(string(b))
}

func TestPrivilegedConnectImage(t *testing.T) {
	testenv.RequirePrivileged(t, "qemu-img", "qemu-nbd", "modprobe", "lsmod")

	if err := Modprobe(); err != nil {
		t.Fatalf("Modprobe() = %v, want nil", err)
	}

	tests := []struct {
		name    string
		connect func(string) (string, error)
		wantRO  string
	}{
		{name: "read-write", connect: ConnectImage, wantRO: "0"},
		{name: "read-only", connect: ConnectImageReadOnly, wantRO: "1"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			image := filepath.Join(t.TempDir(), tt.name+".qcow2")
			if out, err := exec.Command("qemu-img", "create", "-f", "qcow2", image, "16M").CombinedOutput(); err != nil {
				t.Fatalf("qemu-img create: %v: %s", err, out)
			}

			dev, err := tt.connect(image)
			if err != nil {
				t.Fatalf("connect(%q) = %v, want nil", image, err)
			}

			disconnected := false
			t.Cleanup(func() {
				if !disconnected {
					if err := DisconnectDevice(dev); err != nil {
						t.Errorf("DisconnectDevice(%q) in cleanup = %v", dev, err)
					}
				}
			})

			if !nbdDevice.MatchString(dev) {
				t.Fatalf("connect(%q) = %q, want a path that matches %v", image, dev, nbdDevice)
			}

			sys := filepath.Join("/sys/block", filepath.Base(dev))

			polltest.Until(t, dev+" has a size of 16 MiB", func() bool {
				return readSys(filepath.Join(sys, "size")) == "32768"
			})

			polltest.Until(t, dev+" has ro "+tt.wantRO, func() bool {
				return readSys(filepath.Join(sys, "ro")) == tt.wantRO
			})

			if got, err := GetDevice(); got == dev {
				t.Errorf("GetDevice() = %q, %v, want a device other than the connected one", got, err)
			}

			disconnected = true
			if err := DisconnectDevice(dev); err != nil {
				t.Fatalf("DisconnectDevice(%q) = %v, want nil", dev, err)
			}

			polltest.Until(t, filepath.Join(sys, "pid")+" is removed", func() bool {
				_, err := os.Stat(filepath.Join(sys, "pid"))

				return errors.Is(err, fs.ErrNotExist)
			})
		})
	}
}
