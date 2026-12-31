// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// mountInfo lists the mounts of this process. Tests replace it.
var mountInfo = "/proc/self/mountinfo"

// unescapeMount decodes a path in mountInfo.
var unescapeMount = strings.NewReplacer(`\011`, "\t", `\012`, "\n", `\040`, " ", `\134`, `\`)

// unmount unmounts path, a mount of host files. It detaches a busy mount, so
// that nothing vmbetter does later in path reaches the host.
func unmount(path string) error {
	err := umountDisk(path)
	if err == nil {
		return nil
	}
	log.Error("unable to umount: %v", err)

	if mounts, err := mountsIn(path); err == nil && len(mounts) == 0 {
		return nil // a postbuild command unmounted it
	}
	if err := detach(path); err != nil {
		return fmt.Errorf("%v is still mounted: %w", path, err)
	}
	log.Error("%v is still in use, so vmbetter only detached it", path)

	return nil
}

// detach lazily unmounts path (umount -l), even when it is in use.
func detach(path string) error {
	return job{program: "umount", args: []string{"-l", path}, out: log.INFO, err: log.ERROR}.run()
}

// removeBuild removes the build directory, unless something is mounted there:
// that would remove the files of the mount.
func removeBuild(path string) error {
	mounts, err := mountsIn(path)
	if err != nil {
		return fmt.Errorf("unable to look for mounts, so %v stays: %w", path, err)
	}
	if len(mounts) > 0 {
		return fmt.Errorf("not removing %v, it has mounts: %q", path, mounts)
	}

	return os.RemoveAll(path)
}

// mountsIn returns the mount points at or below path.
func mountsIn(path string) ([]string, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if path, err = filepath.EvalSymlinks(path); err != nil {
		return nil, err
	}
	b, err := os.ReadFile(mountInfo)
	if err != nil {
		return nil, err
	}

	var mounts []string
	for line := range strings.Lines(string(b)) {
		fields := strings.Fields(line)
		if len(fields) < 5 {
			return nil, fmt.Errorf("%v has a malformed line: %q", mountInfo, line)
		}
		if mount := unescapeMount.Replace(fields[4]); within(path, mount) {
			mounts = append(mounts, mount)
		}
	}

	return mounts, nil
}

// within reports if path is at or below dir. Both are clean absolute paths.
func within(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)

	return err == nil && filepath.IsLocal(rel)
}
