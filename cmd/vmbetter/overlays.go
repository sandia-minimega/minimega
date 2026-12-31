// Copyright (2012) Sandia Corporation.
// Under the terms of Contract DE-AC04-94AL85000 with Sandia Corporation,
// the U.S. Government retains certain rights in this software.

package main

import (
	"os"
	"path/filepath"

	"github.com/sandia-minimega/minimega/v2/internal/vmconfig"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// Overlays copies any overlay directories indicated in c into the build
// directory build_path. Overlays are copied in depth-first order, so that
// the oldest parent overlay data is copied in first. This allows a child
// to overwrite any overlay data created by a parent.
func Overlays(buildPath string, c vmconfig.Config) error {
	// resolve symlinks: link targets are compared with real paths
	image, err := filepath.EvalSymlinks(buildPath)
	if err != nil {
		return err
	}

	// copy the overlays in order
	for _, o := range c.Overlays {
		log.Infoln("copying overlay:", o)

		if err := unlinkOutside(o, image, image); err != nil {
			return err
		}
		cp := job{program: "cp", args: []string{"-rvL", o + "/.", buildPath}, out: log.DEBUG, err: log.ERROR}
		if err := cp.run(); err != nil {
			return err
		}
	}
	return nil
}

// unlinkOutside removes each symlink in dst that a file in src replaces, unless
// it points into the image. cp writes through a symlink, and one such as
// /etc/localtime points to a file of the host.
func unlinkOutside(src, dst, image string) error {
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}

	for _, e := range entries {
		from, to := filepath.Join(src, e.Name()), filepath.Join(dst, e.Name())

		old, err := os.Lstat(to)
		if os.IsNotExist(err) {
			continue
		} else if err != nil {
			return err
		}
		// cp -L follows the symlinks of an overlay
		info, err := os.Stat(from)
		if err != nil {
			return err
		}

		switch {
		case info.IsDir() && old.IsDir():
			if err := unlinkOutside(from, to, image); err != nil {
				return err
			}
		case !info.IsDir() && old.Mode()&os.ModeSymlink != 0:
			if path, err := filepath.EvalSymlinks(to); err == nil && within(image, path) {
				continue
			}
			log.Info("replacing symlink %v with the overlay file", to)
			if err := os.Remove(to); err != nil {
				return err
			}
		}
	}

	return nil
}
