// Copyright (2012) Sandia Corporation.
// Under the terms of Contract DE-AC04-94AL85000 with Sandia Corporation,
// the U.S. Government retains certain rights in this software.

package main

import (
	"errors"
	"fmt"
	"io/ioutil"
	"os"
	"path/filepath"
	"strings"

	"github.com/sandia-minimega/minimega/v2/internal/nbd"
	"github.com/sandia-minimega/minimega/v2/internal/vmconfig"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

var (
	kernelName string
	initrdName string

	// The functions of the nbd package. Tests replace them.
	nbdModprobe   = nbd.Modprobe
	nbdConnect    = nbd.ConnectImageContext
	nbdDisconnect = nbd.DisconnectDevice
)

// BuildRootFS generates simple rootfs a from the stage 1 directory.
func BuildRootFS(buildPath string, c vmconfig.Config) error {
	targetName := rootFSName(c)
	log.Debugln("using target name:", targetName)

	err := os.Mkdir(targetName, 0666)
	if err != nil {
		return err
	}

	return job{program: "cp", args: []string{"-r", "-v", buildPath + "/.", targetName}, out: log.DEBUG, err: log.ERROR}.run()
}

// BuildISO generates a bootable ISO from the stage 1 directory.
func BuildISO(buildPath string, c vmconfig.Config) (err error) {
	targetName := strings.Split(filepath.Base(c.Path), ".")[0]
	if *f_target != "" {
		targetName = *f_target
	}
	log.Debugln("using target name:", targetName)

	// Set up a temporary directory
	tdir, err := ioutil.TempDir("", "vmbetter_iso_")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(tdir)) }()

	liveDir := tdir + "/image/live/"
	isolinuxDir := tdir + "/image/isolinux/"

	err = os.MkdirAll(liveDir, os.ModeDir|0755)
	if err != nil {
		return err
	}
	err = os.MkdirAll(isolinuxDir, os.ModeDir|0755)
	if err != nil {
		return err
	}

	// Get the kernel path we'll be using
	matches, err := filepath.Glob(buildPath + "/boot/vmlinu*")
	if err != nil {
		return err
	}
	if len(matches) == 0 {
		return errors.New("couldn't find kernel")
	}
	kernel := matches[0]

	// Get the initrd path
	matches, err = filepath.Glob(buildPath + "/boot/initrd*")
	if err != nil {
		return err
	}
	if len(matches) == 0 {
		return errors.New("couldn't find initrd")
	}
	initrd := matches[0]

	log.Debugln("copy kernel")
	// Copy the kernel and initrd into the appropriate places
	if err := copyFile(kernel, liveDir+"vmlinuz"); err != nil {
		return err
	}
	if err := copyFile(initrd, liveDir+"initrd"); err != nil {
		return err
	}

	log.Debugln("copy isolinux")
	// Copy over the ISOLINUX stuff
	matches, err = filepath.Glob(*f_isolinux + "/*")
	if err != nil {
		return err
	}
	for _, m := range matches {
		if err := copyFile(m, isolinuxDir); err != nil {
			return err
		}
	}

	log.Debugln("make squashfs")
	// Now compress the chroot
	squashfs := job{program: "mksquashfs", args: []string{buildPath, liveDir + "filesystem.squashfs", "-e", "boot"}, out: log.DEBUG, err: log.INFO}
	if err := squashfs.run(); err != nil {
		return err
	}

	log.Debugln("genisoimage")
	// Finally, run genisoimage
	//genisoimage -rational-rock -volid "Minimega" -cache-inodes -joliet -full-iso9660-filenames -b isolinux/isolinux.bin -c isolinux/boot.cat -no-emul-boot -boot-load-size 4 -boot-info-table -output ../minimega.iso .
	genisoimage := job{
		program: "genisoimage",
		args:    []string{"-rational-rock", "-volid", "\"Minimega\"", "-cache-inodes", "-joliet", "-full-iso9660-filenames", "-b", "isolinux/isolinux.bin", "-c", "isolinux/boot.cat", "-no-emul-boot", "-boot-load-size", "4", "-boot-info-table", "-output", targetName + ".iso", tdir + "/image"},
		out:     log.INFO,
		err:     log.ERROR,
	}
	return genisoimage.run()
}

// copyFile copies the file src to the file or directory dst.
func copyFile(src, dst string) error {
	return job{program: "cp", args: []string{src, dst}, out: log.DEBUG, err: log.INFO}.run()
}

// initrdScript packs the folder $1 to the initrd $2, and copies its kernel to $3.
// With more than one kernel, it takes the first one, as BuildISO does. On Ubuntu,
// that is the link to the newest one.
const initrdScript = `set -euo pipefail
cd -- "$1"
find . -print0 | cpio --quiet --null -ov --format=newc | gzip -9 > "$2"
kernels=(boot/vmlinu*)
cp "${kernels[0]}" "$3"
`

// BuildTargets generates the initrd and kernel files as the last stage of the
// build process. It does so by executing a find/cpio/gzip command as a script
// in a bash shell. The output filenames are equal to the base name of the
// input config file. So a config called 'my_vm.conf' will generate
// 'my_vm.initrd' and 'my_vm.kernel'. The kernel image is the one found in
// /boot of the build directory.
func BuildTargets(buildPath string, c vmconfig.Config) error {
	targetName := strings.Split(filepath.Base(c.Path), ".")[0]
	if *f_target != "" {
		targetName = *f_target
	}
	log.Debugln("using target name:", targetName)

	// absolute paths: the script changes directory
	initrd, err := filepath.Abs(targetName + ".initrd")
	if err != nil {
		return err
	}
	kernel, err := filepath.Abs(targetName + ".kernel")
	if err != nil {
		return err
	}

	// the cpio command outputs regular stuff to stderr, so i have a hack to push all output to the INFO level, instead of INFO/ERROR
	return job{
		program: "bash",
		args:    []string{"-c", initrdScript, "vmbetter", buildPath, initrd, kernel},
		name:    "cpio",
		out:     log.DEBUG,
		err:     log.DEBUG,
	}.run()
}

// diskFormats are the values of -format.
var diskFormats = []string{"qcow", "qcow2", "raw", "vmdk"}

// BuildDisk creates a disk image using qemu-img, qemu-nbd, sfdisk, mkfs.ext3,
// cp, and extlinux.
func BuildDisk(buildPath string, c vmconfig.Config) error {
	targetName := strings.Split(filepath.Base(c.Path), ".")[0]
	if *f_target != "" {
		targetName = *f_target
	}
	log.Debugln("using target name:", targetName)

	if err := nbdModprobe(); err != nil {
		return err
	}

	// Final disk target
	out, err := filepath.Abs(targetName + "." + *f_format)
	if err != nil {
		return err
	}
	// Temporary file, will be renamed to out
	outTmp := out + ".tmp"

	if err := createDisk(outTmp, *f_diskSize, *f_format); err != nil {
		return err
	}

	// Cleanup our temporary building file
	defer func() {
		// Check if file exists
		if _, err := os.Stat(outTmp); err == nil {
			if err = os.Remove(outTmp); err != nil {
				log.Errorln(err)
			}
		}
	}()

	// the image gets its final name only once no device uses it
	if err := writeDisk(buildPath, outTmp); err != nil {
		return err
	}

	return os.Rename(outTmp, out)
}

// writeDisk writes the files of buildPath and a bootloader to a disk image,
// through an NBD device that it connects and disconnects.
func writeDisk(buildPath, image string) (err error) {
	dev, err := nbdConnect(ctx, image)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, nbdDisconnect(dev)) }()

	if err := partitionDisk(dev); err != nil {
		return err
	}
	if err := formatDisk(dev + "p1"); err != nil {
		return err
	}
	if err := fillDisk(buildPath, dev+"p1"); err != nil {
		return err
	}

	return extlinuxMBR(dev, *f_mbr)
}

// fillDisk copies the files of buildPath to the filesystem on dev, and installs
// extlinux in it.
func fillDisk(buildPath, dev string) (err error) {
	mountPath, err := mountDisk(dev)
	if err != nil {
		return err
	}
	defer func() {
		// a busy mount can hold data that is not yet in the image
		if e := umountDisk(mountPath); e != nil {
			err = errors.Join(err, e, detach(mountPath))
		}
		if e := os.Remove(mountPath); e != nil {
			log.Errorln(e)
		}
	}()

	if err := copyDisk(buildPath, mountPath); err != nil {
		return err
	}

	return extlinux(mountPath)
}

// createDisk creates a target disk image using qemu-img. Size specifies the
// size of the image in bytes but optional suffixes such as "K" and "G" can be
// used. See qemu-img(8) for details.
func createDisk(target, size, format string) error {
	return job{program: "qemu-img", args: []string{"create", "-f", format, target, size}, out: log.INFO, err: log.ERROR}.run()
}

// partitionDisk partitions the provided device creating one primary partition
// that is the size of the whole device and bootable.
func partitionDisk(dev string) error {
	return job{program: "sfdisk", args: []string{dev}, stdin: ",,,*\n", out: log.INFO, err: log.INFO}.run()
}

// formatDis formats a partition with the default linux filesystem type.
func formatDisk(dev string) error {
	// make an ext3 filesystem
	return job{program: "mkfs", args: []string{dev}, out: log.INFO, err: log.INFO}.run()
}

// mountDisk mounts a partition to a temporary directory. If successful,
// returns the path to that temporary directory.
func mountDisk(dev string) (string, error) {
	// mount the filesystem
	mountPath, err := ioutil.TempDir("", "vmbetter_mount_")
	if err != nil {
		return "", fmt.Errorf("cannot create temporary directory: %w", err)
	}
	log.Debugln("using mount path:", mountPath)
	mount := job{program: "mount", args: []string{dev, mountPath}, out: log.INFO, err: log.ERROR}
	if err := mount.run(); err != nil {
		return "", errors.Join(err, os.Remove(mountPath))
	}
	return mountPath, nil
}

// copyDisk recursively copies files from src to dst using cp.
func copyDisk(src, dst string) error {
	return job{program: "cp", args: []string{"-a", "-v", src + "/.", dst}, out: log.DEBUG, err: log.ERROR}.run()
}

// extlinux installs the SYSLINUX bootloader using extlinux. Path should be the
// root directory for the filesystem. extlinux also writes out a
// minimega-specific configuration file for SYSLINUX.
func extlinux(path string) error {
	// install extlinux
	install := job{program: "extlinux", args: []string{"--install", filepath.Join(path, "boot")}, out: log.INFO, err: log.INFO}
	if err := install.run(); err != nil {
		return err
	}

	// write out the bootloader config, but first figure out the kernel and
	// initrd files in /boot
	if err := filepath.Walk(filepath.Join(path, "boot"), kernelWalker); err != nil {
		return err
	}
	if kernelName == "" {
		return fmt.Errorf("could not find kernel name")
	}
	if initrdName == "" {
		return fmt.Errorf("could not find initrd name")
	}

	extlinuxConfig := fmt.Sprintf("DEFAULT minimegalinux\nLABEL minimegalinux\nSAY booting minimegalinux\nLINUX /boot/%v\nAPPEND root=/dev/sda1\nINITRD /boot/%v", kernelName, initrdName)

	return ioutil.WriteFile(filepath.Join(path, "/boot/extlinux.conf"), []byte(extlinuxConfig), os.FileMode(0660))
}

// umountDisk unmounts disk image that was previously mounted with mountDisk.
func umountDisk(path string) error {
	return job{program: "umount", args: []string{path}, out: log.INFO, err: log.ERROR}.run()
}

// extlinuxMBR installs the specified master boot record in the partition table
// for the provided device.
func extlinuxMBR(dev, mbr string) error {
	args := []string{"if=" + mbr, "conv=notrunc", "bs=440", "count=1", "of=" + dev}
	return job{program: "dd", args: args, out: log.INFO, err: log.INFO}.run()
}

func kernelWalker(path string, info os.FileInfo, err error) error {
	if err != nil {
		return err
	}
	if strings.Contains(info.Name(), "vmlinuz") {
		kernelName = info.Name()
	}
	if strings.Contains(info.Name(), "initrd") {
		initrdName = info.Name()
	}
	return nil
}
