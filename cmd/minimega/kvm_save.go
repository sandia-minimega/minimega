// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/qmp"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

var _ diskSaver = (*qmp.Conn)(nil)

// saveDevice is a block device that "vm save" copies, from the query-block
// reply of QEMU.
type saveDevice struct {
	Device      string
	Format      string
	VirtualSize int64
	// Backing is the file name of the backing node, as QEMU opened it. It is
	// empty when the device has no backing file.
	Backing       string
	BackingFormat string
}

// diskSaver is the part of the QMP connection that "vm save" uses.
type diskSaver interface {
	BlockdevAdd(options map[string]interface{}) error
	BlockdevDel(node string) error
	BlockdevBackup(id, device, target, sync string) error
	QueryJobs() ([]interface{}, error)
	JobDismiss(id string) error
}

var (
	// saveJobPoll is the time between two query-jobs calls.
	saveJobPoll = time.Second

	// saveTargetCreate creates the image that the backup job writes.
	saveTargetCreate = createSaveTarget

	// saveSeq makes the node and job names of each save unique in QEMU.
	saveSeq uint64
)

// saveDevices returns the devices from the query-block reply r whose image
// file name contains dir, the instance directory of the VM.
func saveDevices(r []interface{}, dir string) ([]saveDevice, error) {
	var res []saveDevice

	for _, v := range r {
		dev, _ := v.(map[string]interface{})
		inserted, _ := dev["inserted"].(map[string]interface{})
		file, _ := inserted["file"].(string)
		if !strings.Contains(file, dir) {
			continue
		}

		name, _ := dev["device"].(string)
		image, _ := inserted["image"].(map[string]interface{})
		format, _ := image["format"].(string)
		size, ok := image["virtual-size"].(float64)
		if name == "" || format == "" || !ok {
			return nil, fmt.Errorf("query-block: device %q for %v has no device name, format, or size", name, file)
		}

		d := saveDevice{
			Device:      name,
			Format:      format,
			VirtualSize: int64(size),
		}

		if backing, ok := image["backing-image"].(map[string]interface{}); ok {
			d.Backing, _ = backing["filename"].(string)
			d.BackingFormat, _ = backing["format"].(string)
			if d.Backing == "" || d.BackingFormat == "" {
				return nil, fmt.Errorf("query-block: device %v has no backing file name or format", name)
			}
		}

		res = append(res, d)
	}

	return res, nil
}

// createSaveTarget creates the image target for the copy of dev. The image has
// the format and size of dev and, when dev has one, the same backing file.
func createSaveTarget(dev saveDevice, target string) error {
	args := []string{"qemu-img", "create", "-f", dev.Format}

	if dev.Backing != "" {
		name, err := savedDiskBacking(target, dev.Backing, *f_absSnapshot)
		if err != nil {
			return fmt.Errorf("saved disk %v: %w", target, err)
		}
		args = append(args, "-b", name, "-F", dev.BackingFormat)
	}

	args = append(args, target, strconv.FormatInt(dev.VirtualSize, 10))

	if out, err := processWrapper(args...); err != nil {
		return fmt.Errorf("saved disk %v: %v: %v", target, out, err)
	}

	return nil
}

// saveDisk copies dev to the new image target with a blockdev-backup job. It
// copies only the top image when dev has a backing file. It removes target
// when the copy fails.
func saveDisk(q diskSaver, dev saveDevice, target string) (err error) {
	sync := "full"
	if dev.Backing != "" {
		sync = "top"
	}

	if err := saveTargetCreate(dev, target); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			if err2 := os.Remove(target); err2 != nil {
				log.Error("unable to remove failed save %v: %v", target, err2)
			}
		}
	}()

	node := fmt.Sprintf("mmsave%d", atomic.AddUint64(&saveSeq, 1))

	if err := q.BlockdevAdd(map[string]interface{}{
		"node-name": node,
		"driver":    dev.Format,
		"file": map[string]interface{}{
			"driver":   "file",
			"filename": target,
		},
		"discard":       "unmap",
		"detect-zeroes": "unmap",
	}); err != nil {
		return fmt.Errorf("saving disk %v to %v: %w", dev.Device, target, err)
	}
	// closing the node writes the cached image metadata to target
	defer func() {
		if err2 := q.BlockdevDel(node); err2 != nil {
			log.Error("unable to remove block node %v: %v", node, err2)
			if err == nil {
				err = fmt.Errorf("saving disk %v to %v: %w", dev.Device, target, err2)
			}
		}
	}()

	if err := q.BlockdevBackup(node, dev.Device, node, sync); err != nil {
		return fmt.Errorf("saving disk %v to %v: %w", dev.Device, target, err)
	}

	if err := waitSaveJob(q, node); err != nil {
		return fmt.Errorf("saving disk %v to %v: %w", dev.Device, target, err)
	}

	return nil
}

// waitSaveJob waits until the job id concludes, then dismisses it. It returns
// the error of the job. It stops when a QMP call fails, for example when QEMU
// exits.
func waitSaveJob(q diskSaver, id string) error {
	for {
		jobs, err := q.QueryJobs()
		if err != nil {
			return err
		}

		var job map[string]interface{}
		for _, v := range jobs {
			if j, _ := v.(map[string]interface{}); j["id"] == id {
				job = j
				break
			}
		}
		if job == nil {
			return fmt.Errorf("job %v not found", id)
		}

		if job["status"] == "concluded" {
			err := q.JobDismiss(id)

			if msg, ok := job["error"].(string); ok {
				if err != nil {
					log.Error("unable to dismiss job %v: %v", id, err)
				}
				return errors.New(msg)
			}

			return err
		}

		time.Sleep(saveJobPoll)
	}
}
