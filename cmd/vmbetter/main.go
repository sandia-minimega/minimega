// Copyright (2012) Sandia Corporation.
// Under the terms of Contract DE-AC04-94AL85000 with Sandia Corporation,
// the U.S. Government retains certain rights in this software.

// vmbetter is a debootstrap based toolchain for creating virtual machine
// images for booting host and guest nodes. It generates a debian based initrd
// and kernel image from a configuration file.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io/ioutil"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/sandia-minimega/minimega/v2/internal/vmconfig"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

var (
	f_debian_mirror = flag.String("mirror", "http://ftp.us.debian.org/debian", "path to the debian mirror to use")
	f_noclean       = flag.Bool("noclean", false, "do not remove build directory")
	f_stage1        = flag.Bool("1", false, "stop after stage one, and copy build files to <config>_stage1")
	f_stage2        = flag.String("2", "", "complete stage 2 from an existing stage 1 directory")
	f_branch        = flag.String("branch", "testing", "debian branch to use")
	f_disk          = flag.Bool("disk", false, "generate a disk image, use -format to set format")
	f_diskSize      = flag.String("size", "1G", "disk image size (e.g. 1G, 1024M)")
	f_format        = flag.String("format", "qcow2", "disk format to use when -disk is set")
	f_mbr           = flag.String("mbr", "/usr/lib/syslinux/mbr/mbr.bin", "path to mbr.bin if building disk images")
	f_iso           = flag.Bool("iso", false, "generate an ISO")
	f_isolinux      = flag.String("isolinux", "misc/isolinux/", "path to a directory containing isolinux.bin, ldlinux.c32, and isolinux.cfg")
	f_rootfs        = flag.Bool("rootfs", false, "generate a simple rootfs")
	f_dstrp_append  = flag.String("debootstrap-append", "", "additional arguments to be passed to debootstrap")
	f_constraints   = flag.String("constraints", "debian,amd64", "specify build constraints, separated by commas")
	f_target        = flag.String("O", "", "specify output name, by default uses name of config")
	f_dry_run       = flag.Bool("dry-run", false, "parse and print configs and then exit")
)

// ctx is canceled when a signal stops the build.
var ctx = context.Background()

var banner string = `vmbetter, Copyright 2012 Sandia Corporation.
vmbetter comes with ABSOLUTELY NO WARRANTY. This is free software, and you are
welcome to redistribute it under certain conditions. See the included LICENSE
for details.
`

// usage prints the flag usage parameters.
func usage() {
	fmt.Println(banner)
	fmt.Println("usage: vmbetter [option]... [config]")
	flag.PrintDefaults()
}

func main() {
	flag.Usage = usage
	flag.Parse()

	log.Init()

	if flag.NArg() != 1 {
		usage()
		os.Exit(1)
	}

	// clean up the mounts of the build on a signal. SIGPIPE arrives when a
	// program that reads the output exits.
	signals := []os.Signal{syscall.SIGTERM, syscall.SIGPIPE}
	for _, s := range []os.Signal{syscall.SIGINT, syscall.SIGHUP} {
		if !signal.Ignored(s) { // as with nohup
			signals = append(signals, s)
		}
	}
	var stop context.CancelFunc
	ctx, stop = signal.NotifyContext(ctx, signals...)
	defer stop()

	if err := run(flag.Arg(0)); ctx.Err() != nil && err != nil {
		log.Fatalln("stopped by a signal:", err)
	} else if err != nil {
		log.Fatalln(err)
	}
}

// run builds the targets of configfile.
func run(configfile string) (err error) {
	externalCheck()

	// stage 1 and stage 2 flags are mutually exclusive
	if *f_stage1 && *f_stage2 != "" {
		return errors.New("-1 cannot be used with -2")
	}
	if *f_disk && *f_iso || *f_disk && *f_rootfs || *f_iso && *f_rootfs {
		return errors.New("use only one of -disk, -iso, and -rootfs")
	}

	// find any other dependent configs and get an ordered list of those
	log.Debugln("using config:", configfile)
	config, err := vmconfig.ReadConfig(configfile, strings.Split(*f_constraints, ",")...)
	if err != nil {
		return err
	} else if *f_dry_run {
		fmt.Printf("%v", config)
		return nil
	} else {
		log.Debugln("read config:", config)
	}

	if err := check(config); err != nil {
		return err
	}

	// If we're doing a LiveCD, we need to add the live-boot package
	if *f_iso {
		config.Packages = append(config.Packages, "live-boot")
	}

	var tempPath, buildPath string

	// stage 1
	if *f_stage2 == "" {
		// create a build path. Only root can open its parent; the build path
		// itself is open, for programs in the chroot that do not run as root.
		tempPath, err = ioutil.TempDir("", "vmbetter_build_")
		if err != nil {
			return fmt.Errorf("cannot create temporary directory: %w", err)
		}
		defer func() {
			if err != nil {
				cleanUp(tempPath)
			}
		}()
		buildPath = filepath.Join(tempPath, "root")
		if err = os.Mkdir(buildPath, rootMode); err != nil {
			return err
		}
		// os.Mkdir is subject to the umask
		if err = os.Chmod(buildPath, rootMode); err != nil {
			return err
		}
		log.Debugln("using build path:", buildPath)

		// invoke debootstrap
		fmt.Println("invoking debootstrap (this may take a while)...")
		err = Debootstrap(buildPath, config)
		if err != nil {
			return err
		}

		// copy any overlay into place in reverse order of opened dependencies
		fmt.Println("copying overlays")
		err = Overlays(buildPath, config)
		if err != nil {
			return err
		}

		//
		// stage 1 complete
		//

		if *f_stage1 {
			stage1Target := stage1Name(config)
			log.Infoln("writing stage 1 target", stage1Target)

			err = os.Mkdir(stage1Target, rootMode)
			if err != nil {
				return err
			}

			cp := job{program: "cp", args: []string{"-a", "-v", buildPath + "/.", stage1Target}, out: log.INFO, err: log.ERROR}
			if err := cp.run(); err != nil {
				return err
			}
			// cp copies the mode of buildPath
			if err := os.Chmod(stage1Target, rootMode); err != nil {
				return err
			}
		}
	} else {
		buildPath = *f_stage2
	}

	// stage 2
	if *f_stage2 != "" || !*f_stage1 {
		// call post build chroot commands in reverse order as well
		fmt.Println("executing post-build commands")
		err = PostBuildCommands(buildPath, config)
		if err != nil {
			return err
		}

		// build the image file
		fmt.Println("building target files")
		if *f_disk {
			err = BuildDisk(buildPath, config)
		} else if *f_iso {
			err = BuildISO(buildPath, config)
		} else if *f_rootfs {
			err = BuildRootFS(buildPath, config)
		} else {
			err = BuildTargets(buildPath, config)
		}
		if err != nil {
			return err
		}
	}

	if *f_stage2 == "" {
		cleanUp(tempPath)
	}
	fmt.Println("done")

	return nil
}

// cleanUp removes the build directory, unless -noclean is set.
func cleanUp(tempPath string) {
	if *f_noclean {
		return
	}

	fmt.Println("cleaning up")
	if err := removeBuild(tempPath); err != nil {
		log.Errorln(err)
	}
}
