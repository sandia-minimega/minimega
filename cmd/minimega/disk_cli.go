// Copyright (2014) Sandia Corporation.
// Under the terms of Contract DE-AC04-94AL85000 with Sandia Corporation,
// the U.S. Government retains certain rights in this software.

package main

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

var backingType = "relative"

var diskCLIHandlers = []minicli.Handler{
	{
		HelpShort: "creates a new disk",
		HelpLong: `
Creates a new qcow2 or raw disk of the specified size.

Example of creating a new disk:

	disk create qcow2 foo.qcow2 100G

The size argument is the size in bytes, or using optional suffixes "k"
(kilobyte), "M" (megabyte), "G" (gigabyte), "T" (terabyte).
		`,
		Patterns: []string{"disk create <qcow2,raw> <image name> <size>"},
		Call:     wrapSimpleCLI(cliDiskCreate),
	},
	{
		HelpShort: "injects files into a disk",
		HelpLong: `
Injects files into a disk.

To inject files into an image:

	disk inject window7_miniccc.qc2 files "miniccc":"Program Files/miniccc"

Each argument after the image should be a source and destination pair,
separated by a ':'. If the file paths contain spaces, use double quotes.
Optionally, you may specify a partition. Without one, inject uses the only
partition of the image, and fails if the image has more than one:

	disk inject window7_miniccc.qc2:2 files "miniccc":"Program Files/miniccc"

You may also specify that there is no partition on the disk, if your filesystem
was directly written to the disk (this is highly unusual):

	disk inject partitionless_disk.qc2:none files /miniccc:/miniccc

You can optionally specify mount arguments to use with inject. Multiple options
should be quoted. For example:

	disk inject foo.qcow2 options "-t fat -o offset=100" files foo:bar

To delete files or directories from an image, specify the delete keyword
before listing the files or directories to delete from the image, separated by
a comma. For example:

	disk inject window7_miniccc.qc2 delete files "Program Files/miniccc.exe"
	disk inject window7_miniccc.qc2 delete files "Users/Administrator/Documents/TestDir"
	disk inject window7_miniccc.qc2 delete files "foo.txt,Temp/bar.zip"
		`,
		Patterns: []string{
			"disk <inject,> <image> files <files like /path/to/src:/path/to/dst>...",
			"disk <inject,> <image> <delete,> files <files like /path/to/src,/path/to/src>...",
			"disk <inject,> <image> <options,> <options> files <files like /path/to/src:/path/to/dst>",
			"disk <inject,> <image> <options,> <options> <delete,> files <files like /path/to/src,/path/to/src>",
		},
		Call: wrapSimpleCLI(cliDiskInject),
	},
	{
		HelpShort: "extracts files/directories from a disk",
		HelpLong: `
Extracts files or directories from a disk image and writes them to the host
filesystem.

To extract files from an image:

	disk extract window7_miniccc.qc2 files "Program Files/miniccc":miniccc

Each argument after the image should be a source and destination pair,
separated by a ':', where the source is a path within the image and the
destination is a path on the host. If the file paths contain spaces, use
double quotes. Optionally, you may specify a partition. Without one, extract
uses the only partition of the image, and fails if the image has more than one:

	disk extract window7_miniccc.qc2:2 files "Program Files/miniccc":miniccc

You may also specify that there is no partition on the disk, if your
filesystem was directly written to the disk (this is highly unusual):

	disk extract partitionless_disk.qc2:none files /miniccc:/miniccc

You can optionally specify mount arguments to use with extract. Multiple
options should be quoted. For example:

	disk extract foo.qcow2 options "-t fat -o offset=100" files foo:bar

The image is always connected and mounted read-only, even if the mount
arguments request read-write. If the standard mount fails, extract will
automatically retry with a handful of options intended to work around mild
filesystem corruption (e.g. skipping journal replay).

Source paths are resolved within the image: symbolic links and ".." cannot
point outside of the image. Symbolic links are copied as links, unless the
source ends with a '/'. Extract checks all sources before it copies files, and
fails if a source contains device files, FIFOs, or sockets.
		`,
		Patterns: []string{
			"disk <extract,> <image> files <files like /path/to/src:/path/to/dst>...",
			"disk <extract,> <image> <options,> <options> files <files like /path/to/src:/path/to/dst>...",
		},
		Call: wrapSimpleCLI(cliDiskExtract),
	},
	{
		HelpShort: "provides info about a disk",
		HelpLong: `
Provides information about a disk such as format, virtual/actual size, and backing file.
The 'recursive' flag can be set to print out full details for all backing images.`,
		Patterns: []string{"disk info <image> [recursive,]"},
		Call:     wrapSimpleCLI(cliDiskInfo),
	},
	{
		HelpShort: "creates a new disk 'dst' backed by 'image'",
		HelpLong: fmt.Sprintf(`
Creates a new qcow2 image 'dst' backed by 'image'.

Example of taking a snapshot of a disk:

	disk snapshot windows7.qc2 window7_miniccc.qc2

If the destination name is omitted, a name will be randomly generated and the
snapshot will be stored in the 'files' directory. Snapshots are always created
in the 'files' directory.

Users may use paths relative to the 'files' directory or absolute paths for inputs;
however, the backing path will always be %s to the new image.`, backingType),
		Patterns: []string{"disk snapshot <image> [dst image]"},
		Call:     wrapSimpleCLI(cliDiskSnapshot),
	},
	{
		HelpShort: "rebases the disk onto a different backing image",
		HelpLong: fmt.Sprintf(`
Rebases the image 'image' onto a new backing file 'backing'.
Using 'rebase' will write any differences between the original backing file and the new backing file to 'image'.

		disk rebase myimage.qcow2 base.qcow2

Alternatively, 'set-backing' can be used to change the backing file pointer without any changes to the images.

		disk set-backing myimage.qcow2 base.qcow2

The 'backing' argument can be omitted, causing all backing data to be written to 'image' making it independent.

		disk rebase myimage.qcow2

Users may use paths relative to the 'files' directory or absolute paths for inputs;
however, the backing path will always be %s to the rebased image.`, backingType),
		Patterns: []string{
			"disk <rebase,> <image> [backing file]",
			"disk <set-backing,> <image> [backing file]",
		},
		Call: wrapSimpleCLI(cliDiskRebase),
	},
	{
		HelpShort: "commits the contents of the disk to its backing file",
		HelpLong: `
Commits the contents of 'image' to its backing file.
'image' is left unchanged, but may be deleted if not needed.
Example of committing:

	disk commit myimage.qcow2`,
		Patterns: []string{"disk commit <image>"},
		Call:     wrapSimpleCLI(cliDiskCommit),
	},
	{
		HelpShort: "resizes a disk",
		HelpLong: `
Changes the size of a disk.
IMPORTANT: Before shrinking an image, ensure changes have been made within the VM's OS to reduce the filesystem.
Similarly, changes in the VM's OS will be required to grow the file system after increasing the disk size.

The size argument is the size in bytes, or using optional suffixes "k"
(kilobyte), "M" (megabyte), "G" (gigabyte), "T" (terabyte).
It can be given as an absolute value or a relative +/- offset.

Examples:

	disk resize myimage.qcow2 50G
	disk resize myimage.qcow2 +512M`,
		Patterns: []string{"disk resize <image> <size>"},
		Call:     wrapSimpleCLI(cliDiskResize),
	},
	{
		HelpShort: "shows or clears the Firecracker image cache",
		HelpLong: `
Shows the entries of the image cache for Firecracker VMs on this host. The
cache is in the cache directory of -firecracker-dir. Each entry is a raw copy
of a disk image, kernel, or initrd that Firecracker VMs use.

The columns are:

	key     - the name of the entry
	source  - the disk image, kernel, or initrd that minimega copied
	format  - the format of the source file
	size    - the size of the raw copy
	created - the time that minimega made the entry
	inuse   - the number of Firecracker VMs on this host that use the entry

To remove the entries that no VM uses:

	disk cache clear

disk cache clear shows the number of entries that it removed. It also removes
the temporary files of cache copies that did not complete.`,
		Patterns: []string{"disk cache [clear,]"},
		Call:     wrapSimpleCLI(cliDiskCache),
	},
}

func cliDiskCache(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	if c.BoolArgs["clear"] {
		n, err := fcCacheClear()
		if err != nil {
			return err
		}

		resp.Response = strconv.Itoa(n)
		return nil
	}

	entries, err := fcCacheList()
	if err != nil {
		return err
	}

	resp.Header = []string{"key", "source", "format", "size", "created", "inuse"}
	for _, e := range entries {
		resp.Tabular = append(resp.Tabular, []string{
			e.Key, e.Source, e.Format, humanReadableBytes(e.Size), e.Created.Format(time.RFC3339), strconv.Itoa(e.InUse),
		})
	}

	return nil
}

func getImage(c *minicli.Command) string {
	image := filepath.Clean(c.StringArgs["image"])

	// Ensure that relative paths are always relative to /files/
	if !filepath.IsAbs(image) {
		image = path.Join(*f_iomBase, image)
	}
	return image
}

// splitImagePartition splits "<image>[:<partition>]"; partition is "" if absent.
func splitImagePartition(image string) (string, string, error) {
	if strings.Contains(image, ":") {
		parts := strings.Split(image, ":")
		if len(parts) != 2 {
			return "", "", errors.New("found way too many ':'s, expected <path/to/image>:<partition>")
		}

		return parts[0], parts[1], nil
	}

	return image, "", nil
}

// diskFileArgs returns the mount options and the files argument of disk inject
// and disk extract. With options, disk inject gets files as a string, not a list.
func diskFileArgs(c *minicli.Command) ([]string, interface{}) {
	options := fieldsQuoteEscape("\"", c.StringArgs["options"])
	log.Debug("got options: %v", options)

	if files, ok := c.ListArgs["files"]; ok {
		return options, files
	}

	return options, c.StringArgs["files"]
}

func cliDiskInject(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	image, partition, err := splitImagePartition(getImage(c))
	if err != nil {
		return err
	}

	delete := strings.Contains(c.Original, " delete files ")

	options, files := diskFileArgs(c)

	pairs, paths, err := parseFiles(files, delete)
	if err != nil {
		return err
	}

	return diskInject(image, partition, pairs, options, delete, paths)
}

func cliDiskExtract(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	image, partition, err := splitImagePartition(getImage(c))
	if err != nil {
		return err
	}

	options, files := diskFileArgs(c)

	pairs, _, err := parseFiles(files, false)
	if err != nil {
		return err
	}

	return diskExtract(image, partition, pairs, options)
}

func cliDiskCreate(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	image := getImage(c)
	size := c.StringArgs["size"]
	format := "raw"
	if _, ok := c.BoolArgs["qcow2"]; ok {
		format = "qcow2"
	}

	return diskCreate(format, image, size)
}

func cliDiskSnapshot(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	image := getImage(c)
	dst := c.StringArgs["dst"]
	tmp := false

	if dst == "" {
		f, err := os.CreateTemp(*f_iomBase, "snapshot")
		if err != nil {
			return errors.New("could not create a dst image")
		}

		dst = f.Name()
		f.Close()
		resp.Response = dst
		tmp = true
	} else if !path.IsAbs(dst) {
		dst = path.Join(*f_iomBase, dst)
	}

	log.Debug("destination image: %v", dst)

	err := diskSnapshot(image, dst)
	if err != nil && tmp {
		os.Remove(dst)
	}

	return err
}

func cliDiskInfo(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	image := getImage(c)
	resp.Header = []string{"image", "format", "virtualsize", "disksize", "backingfile", "inuse"}

	infos := []DiskInfo{}
	var err error

	if c.BoolArgs["recursive"] {
		infos, err = diskChainInfo(image)
	} else {
		var info DiskInfo
		info, err = diskInfo(image)
		infos = append(infos, info)
	}

	if err != nil {
		return err
	}

	for _, info := range infos {
		resp.Tabular = append(resp.Tabular, []string{
			info.Name, info.Format, humanReadableBytes(info.VirtualSize), humanReadableBytes(info.DiskSize), info.BackingFile, strconv.FormatBool(info.InUse),
		})
	}

	return nil
}

func cliDiskRebase(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	image := getImage(c)

	backingFile, ok := c.StringArgs["backing"]
	if !ok {
		backingFile = ""
	} else if !filepath.IsAbs(backingFile) {
		backingFile = path.Join(*f_iomBase, backingFile)
	}
	_, unsafe := c.BoolArgs["set-backing"]
	return diskRebase(image, backingFile, unsafe)
}

func cliDiskCommit(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	image := getImage(c)
	return diskCommit(image)
}

func cliDiskResize(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	image := getImage(c)
	size := c.StringArgs["size"]
	return diskResize(image, size)
}
