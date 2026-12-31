// Copyright (2012) Sandia Corporation.
// Under the terms of Contract DE-AC04-94AL85000 with Sandia Corporation,
// the U.S. Government retains certain rights in this software.

package main

import (
	"errors"
	"os"
	"path/filepath"

	"github.com/sandia-minimega/minimega/v2/internal/vmconfig"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// PostBuildCommands invokes any commands listed in the postbuild variable
// of a config file. It does so by copying the entire string of the postbuild
// variable into a bash script under /tmp of the build directory, and then
// executing it with bash inside of a chroot. Post build commands are executed
// in depth-first order.
func PostBuildCommands(buildPath string, c vmconfig.Config) (err error) {
	if len(c.Postbuilds) == 0 {
		return nil
	}

	// mount /dev and /proc inside the chroot
	proc := filepath.Join(buildPath, "proc")
	mount := job{program: "mount", args: []string{"-t", "proc", "none", proc}, out: log.INFO, err: log.INFO}
	if err := mount.run(); err != nil {
		return err
	}

	defer func() { err = errors.Join(err, unmount(proc)) }()

	dev := filepath.Join(buildPath, "dev")
	mount.args = []string{"-o", "bind", "/dev", dev}
	if err := mount.run(); err != nil {
		return err
	}

	defer func() { err = errors.Join(err, unmount(dev)) }()

	// otherwise unmount also unmounts what the host later mounts below /dev
	mount.args = []string{"--make-private", dev}
	if err := mount.run(); err != nil {
		return err
	}

	// symlinks in the image can point to host files
	image, err := os.OpenRoot(buildPath)
	if err != nil {
		return err
	}
	defer image.Close()

	for _, pb := range c.Postbuilds {
		log.Debugln("postbuild:", pb)

		f, err := image.OpenFile("tmp/postbuild.bash", os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0770)
		if err != nil {
			return err
		}
		_, err = f.WriteString(pb)
		if err := errors.Join(err, f.Close()); err != nil {
			return err
		}

		chroot := job{
			program: "chroot",
			args:    []string{buildPath, "/bin/bash", "/tmp/postbuild.bash"},
			name:    "postbuild",
			out:     log.INFO,
			err:     log.ERROR,
		}
		if err := chroot.run(); err != nil {
			return err
		}
		image.Remove("tmp/postbuild.bash")
	}
	return nil
}
