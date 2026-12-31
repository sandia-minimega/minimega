// Copyright (2012) Sandia Corporation.
// Under the terms of Contract DE-AC04-94AL85000 with Sandia Corporation,
// the U.S. Government retains certain rights in this software.

package nbd

import (
	"context"
	"errors"
	"fmt"
	"io/ioutil"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

var (
	ErrNoDeviceAvailable = errors.New("no available nbds found")

	// nbdLock serializes device selection and connection so concurrent
	// callers can't claim the same device.
	nbdLock sync.Mutex

	// Paths, command runner, and retry timer. Tests replace them.
	devDir      = "/dev"
	lockDir     = "/var/lock"
	sysBlockDir = "/sys/block"
	maxPartPath = "/sys/module/nbd/parameters/max_part"
	runCommand  = processWrapper
	after       = time.After
)

const (
	// How many times to retry connecting to a nbd device when all are
	// currently in use.
	maxConnectRetries = 3

	// How long to sleep before retrying when all nbd devices are in use.
	retryDelay = 10 * time.Second

	// How long to sleep before retrying when qemu-nbd fails. The qemu-nbd of a
	// device that was just disconnected can still have the image locked.
	connectDelay = time.Second
)

func Modprobe() error {
	// Load the kernel module
	// This will probably fail unless you are root
	if _, err := runCommand("modprobe", "nbd", "max_part=10"); err != nil {
		return err
	}

	// It's possible nbd was already loaded but max_part wasn't set
	return Ready()
}

// Ready checks to see if the NBD kernel module has been loaded. If it does not
// find the module, it returns an error. NBD functions should only be used
// after this function returns no error.
func Ready() error {
	// Ensure that the kernel module has been loaded
	out, err := runCommand("lsmod")
	if err != nil {
		return err
	}

	if !strings.Contains(out, "nbd ") {
		return errors.New("add module 'nbd'")
	}

	// Warn if nbd wasn't loaded with a max_part parameter
	_, err = os.Stat(maxPartPath)
	if err != nil {
		log.Warnln("no max_part parameter set for module nbd")
	}

	return nil
}

// GetDevice returns the first available NBD. If there are no devices
// available, returns ErrNoDeviceAvailable.
func GetDevice() (string, error) {
	// Get a list of all devices
	devFiles, err := ioutil.ReadDir(devDir)
	if err != nil {
		return "", err
	}

	nbdPath := ""

	// Find the first available nbd
	for _, devInfo := range devFiles {
		dev := devInfo.Name()
		// we don't want to include partitions here
		if !strings.Contains(dev, "nbd") || strings.Contains(dev, "p") {
			continue
		}

		// Check whether the nbd has an associated socket or PID to determine
		// if it is available
		_, err_sock := os.Stat(filepath.Join(lockDir, "qemu-nbd-"+dev))
		_, err_pid := os.Stat(filepath.Join(sysBlockDir, dev, "pid"))

		if os.IsNotExist(err_sock) && os.IsNotExist(err_pid) {
			log.Debug("found available nbd: %v", dev)
			nbdPath = filepath.Join(devDir, dev)
			break
		} else {
			log.Debug("nbd %v could not be used", dev)
		}
	}

	if nbdPath == "" {
		return "", ErrNoDeviceAvailable
	}

	return nbdPath, nil
}

// ConnectImage exports a image using the NBD protocol using the qemu-nbd. If
// successful, returns the NBD device.
func ConnectImage(image string) (string, error) {
	return ConnectImageContext(context.Background(), image)
}

// ConnectImageContext is like ConnectImage, but stops waiting to retry when ctx
// is done.
func ConnectImageContext(ctx context.Context, image string) (string, error) {
	return connectImage(ctx, image, false)
}

// ConnectImageReadOnly is like ConnectImage, but exports the image read-only.
func ConnectImageReadOnly(image string) (string, error) {
	return connectImage(context.Background(), image, true)
}

func connectImage(ctx context.Context, image string, readOnly bool) (string, error) {
	var err error

	for i := 0; i < maxConnectRetries; i++ {
		var nbdPath string

		// Hold the lock across selection and connection so a concurrent caller
		// can't grab the same device between the check and qemu-nbd -c.
		nbdLock.Lock()

		nbdPath, err = GetDevice()
		if err != nil {
			nbdLock.Unlock()

			if err != ErrNoDeviceAvailable {
				return "", err
			}

			if i == maxConnectRetries-1 {
				break
			}

			log.Debug("all nbds in use, sleeping before retrying")

			if err := sleep(ctx, retryDelay); err != nil {
				return "", err
			}

			continue
		}

		log.Debug("connect nbd: %v -> %v (read-only: %v)", image, nbdPath, readOnly)

		args := []string{"qemu-nbd"}
		if readOnly {
			args = append(args, "--read-only")
		}
		args = append(args, "-c", nbdPath, image)

		out, cerr := runCommand(args...)

		nbdLock.Unlock()

		if cerr == nil {
			return nbdPath, nil
		}

		// The device was likely claimed since the check, or the image is still
		// locked; try again.
		if strings.TrimSpace(out) == "" {
			err = fmt.Errorf("unable to connect to nbd: %w", cerr)
		} else {
			err = fmt.Errorf("unable to connect to nbd: %v", out)
		}

		if i == maxConnectRetries-1 {
			break
		}

		log.Debug("nbd connect failed, retrying: %v", err)

		if err := sleep(ctx, connectDelay); err != nil {
			return "", err
		}
	}

	return "", err
}

// sleep waits for d, or until ctx is done and returns its error.
func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-after(d):
		return nil
	}
}

// DisconnectDevice disconnects a given NBD using qemu-nbd.
func DisconnectDevice(dev string) error {
	log.Debug("disconnect nbd: %v", dev)

	// disconnect nbd
	out, err := runCommand("qemu-nbd", "-d", dev)
	if err != nil {
		if strings.TrimSpace(out) == "" {
			return fmt.Errorf("unable to disconnect nbd: %w", err)
		}

		return fmt.Errorf("unable to disconnect nbd: %v", out)
	}

	return nil
}
