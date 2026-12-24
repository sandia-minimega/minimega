package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/sandia-minimega/minimega/v2/internal/nbd"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// #include "linux/fs.h"
import "C"

type DiskInfo struct {
	Name        string
	Format      string
	VirtualSize int64
	DiskSize    int64
	BackingFile string
	InUse       bool
}

// diskInfo return information about the disk.
func diskInfo(image string) (DiskInfo, error) {
	info := DiskInfo{}

	out, err := processWrapper("qemu-img", "info", image, "--output=json")
	if err != nil {
		return info, fmt.Errorf("[image %s] %v: %v", image, out, err)
	}

	jsonOut := map[string]interface{}{}
	err = json.Unmarshal([]byte(out), &jsonOut)
	if err != nil {
		return info, fmt.Errorf("[image %s] %v", image, err)
	}

	info, err = parseQemuImg(jsonOut)
	if err != nil {
		return info, fmt.Errorf("[image %s] %v", image, err)
	}
	info.InUse, err = checkDiskInUse(image)
	if err != nil {
		return info, fmt.Errorf("could not check if image in use: %w", err)
	}

	return info, nil
}

// diskChainInfo returns info about this disk and all backing disks
func diskChainInfo(image string) ([]DiskInfo, error) {
	infos := []DiskInfo{}

	out, err := processWrapper("qemu-img", "info", image, "--output=json", "--backing-chain")
	if err != nil {
		// qemu-img returns nothing if it has an error reading a backing image.
		// Instead log error and get details for just this image
		if strings.Contains(out, "Could not open") && !strings.Contains(out, "'"+image+"'") {
			log.Warn("%s", fmt.Sprintf("[image %s] returning just image details. Error getting backing image details: %v",
				image, out))
			single, err2 := diskInfo(image)
			if err2 != nil {
				return infos, err2
			}
			infos = append(infos, single)
			return infos, nil
		}
		return infos, fmt.Errorf("[image %s] %v: %v", image, out, err)
	}

	jsonOut := []map[string]interface{}{}
	err = json.Unmarshal([]byte(out), &jsonOut)

	if err != nil {
		return infos, fmt.Errorf("[image %s] %v", image, err)
	}
	if len(jsonOut) == 0 {
		return infos, fmt.Errorf("[image %s] no image in the output of qemu-img", image)
	}

	for _, d := range jsonOut {
		info, err := parseQemuImg(d)
		if err != nil {
			return infos, fmt.Errorf("[image %s] %v", image, err)
		}
		info.InUse, err = checkDiskInUse(info.Name)
		if err != nil {
			return infos, fmt.Errorf("could not check if image in use: %w", err)
		}

		infos = append(infos, info)
	}

	return infos, nil
}

func parseQemuImg(j map[string]interface{}) (DiskInfo, error) {
	info := DiskInfo{}
	var err error

	if info.Name, err = qemuImgValue[string](j, "filename"); err != nil {
		return info, err
	}
	if info.Format, err = qemuImgValue[string](j, "format"); err != nil {
		return info, err
	}

	size, err := qemuImgValue[float64](j, "virtual-size")
	if err != nil {
		return info, err
	}
	info.VirtualSize = int64(size)

	if size, err = qemuImgValue[float64](j, "actual-size"); err != nil {
		return info, err
	}
	info.DiskSize = int64(size)

	// may be absolute or relative depending on creation. Want which it is to be shown to user
	if _, ok := j["backing-filename"]; ok {
		if info.BackingFile, err = qemuImgValue[string](j, "backing-filename"); err != nil {
			return info, err
		}
	}

	return info, nil
}

// qemuImgValue returns the value of key in the output of qemu-img info.
func qemuImgValue[T any](j map[string]interface{}, key string) (T, error) {
	var res T

	val, ok := j[key]
	if !ok {
		return res, fmt.Errorf("missing key '%s'", key)
	}

	if res, ok = val.(T); !ok {
		return res, fmt.Errorf("unexpected value for key '%s': %v", key, val)
	}

	return res, nil
}

func checkDiskInUse(path string) (bool, error) {
	var stat syscall.Stat_t
	if err := syscall.Stat(path, &stat); err != nil {
		return false, fmt.Errorf("error stating file: %w", err)
	}

	locks, err := os.ReadFile("/proc/locks")
	if err != nil {
		return false, fmt.Errorf("error reading /proc/locks: %w", err)
	}

	return lockedInode(string(locks), stat.Dev, stat.Ino), nil
}

// lockedInode reports whether locks, the text of /proc/locks, has a lock on the
// file with the inode ino on the device dev.
func lockedInode(locks string, dev, ino uint64) bool {
	major := unix.Major(dev)
	want := fmt.Sprintf("%02x:%02x", major, unix.Minor(dev))

	for _, field := range strings.Fields(locks) {
		// only the file has two colons: major:minor:inode, the device in hex
		id := strings.Split(field, ":")
		if len(id) != 3 || id[2] != strconv.FormatUint(ino, 10) {
			continue
		}

		// btrfs and overlayfs have major 0, and stat can give another device
		// than the lock, so there the inode decides
		if id[0] == "00" || major == 0 || id[0]+":"+id[1] == want {
			return true
		}
	}

	return false
}

// diskCreate creates a new disk image, dst, of given size/format.
func diskCreate(format, dst, size string) error {
	out, err := processWrapper("qemu-img", "create", "-f", format, "--", dst, size)
	if err != nil {
		return fmt.Errorf("[image %s] %v: %v", dst, out, err)
	}
	return nil
}

// diskSnapshot creates a new image, dst, using src as the backing image.
func diskSnapshot(src, dst string) error {
	if !strings.HasPrefix(src, *f_iomBase) {
		log.Warn("minimega expects backing images to be in the files directory")
	}

	info, err := diskInfo(src)
	if err != nil {
		return fmt.Errorf("[image %s] error getting info: %v", src, err)
	}

	backing := src

	if !*f_absSnapshot {
		var err error

		backing, err = filepath.Rel(filepath.Dir(dst), src)
		if err != nil {
			return fmt.Errorf("[image %s] error getting src backing image relative to dst: %v", src, err)
		}
	}

	out, err := processWrapper("qemu-img", "create", "-f", "qcow2", "-b", backing, "-F", info.Format, dst)
	if err != nil {
		return fmt.Errorf("[image %s] %v: %v", src, out, err)
	}

	return nil
}

func diskCommit(image string) error {
	out, err := processWrapper("qemu-img", "commit", "-d", image)
	if err != nil {
		return fmt.Errorf("[image %s] %v: %v", image, out, err)
	}

	return nil
}

func diskRebase(image, backing string, unsafe bool) error {
	args := []string{"qemu-img", "rebase"}

	if backing != "" {
		if !strings.HasPrefix(backing, *f_iomBase) {
			log.Warn("minimega expects backing images to be in the files directory")
		}

		parent := backing

		if !*f_absSnapshot {
			var err error

			parent, err = filepath.Rel(filepath.Dir(image), backing)
			if err != nil {
				return fmt.Errorf("[image %s] error getting parent backing relative to dst: %v", backing, err)
			}
		}

		backingInfo, err := diskInfo(backing)
		if err != nil {
			return fmt.Errorf("[image %s] error getting info for backing file: %v", image, err)
		}

		args = append(args, "-b", parent, "-F", backingInfo.Format)
	} else { // rebase as independent image
		args = append(args, "-b", "")
	}

	if unsafe {
		args = append(args, "-u")
	}

	args = append(args, image)

	out, err := processWrapper(args...)
	if err != nil {
		return fmt.Errorf("[image %s] %v: %v", image, out, err)
	}

	return nil
}

func diskResize(image, size string) error {
	out, err := processWrapper("qemu-img", "resize", "--shrink", image, size)
	if err != nil {
		return fmt.Errorf("[image %s] %v: %v", image, out, err)
	}

	return nil
}

// mountedImage is an image connected via nbd and mounted on the host.
type mountedImage struct {
	nbdPath string
	device  string // device (or partition) that was mounted
	mntDir  string
	mounted bool
}

// mountImage connects image via nbd and mounts the partition at a temporary
// directory, trying each candidate set of mount options. Callers must Close it.
func mountImage(image, partition string, readOnly bool, options []string) (_ *mountedImage, err error) {
	// Load nbd
	if err := modprobe(); err != nil {
		return nil, err
	}

	// create a tmp mount point
	mntDir, err := os.MkdirTemp(*f_base, "dstImg")
	if err != nil {
		return nil, err
	}
	log.Debug("temporary mount point: %v", mntDir)

	mi := &mountedImage{mntDir: mntDir}

	defer func() {
		if err != nil {
			if err := mi.Close(); err != nil {
				log.Error("%v", err)
			}
		}
	}()

	connect, candidates := connectDevice, writableMountOptions(options)
	if readOnly {
		connect, candidates = connectDeviceReadOnly, readOnlyMountOptions(options)
	}

	mi.nbdPath, err = connect(image)
	if err != nil {
		return nil, err
	}

	mi.device, err = selectPartition(mi.nbdPath, partition)
	if err != nil {
		return nil, fmt.Errorf("[image %s] %w", image, err)
	}

	if err := mountFirst(mi.device, mntDir, candidates); err != nil {
		return nil, fmt.Errorf("[image %s] %w", image, err)
	}

	mi.mounted = true
	return mi, nil
}

// mountFirst mounts device at mntDir with the first candidate set of mount
// options that works.
func mountFirst(device, mntDir string, candidates [][]string) error {
	var errs []error
	for _, opts := range candidates {
		err := mountDevice(device, mntDir, opts)
		if err == nil {
			return nil
		}

		errs = append(errs, err)
	}

	return fmt.Errorf("unable to mount %s: %w", device, errors.Join(errs...))
}

// selectPartition returns the device to mount ("none" means the whole disk).
func selectPartition(nbdPath, partition string) (string, error) {
	// decide whether to mount partition or raw disk
	if partition == "none" {
		return nbdPath, nil
	}

	found, err := waitForPartitions(nbdPath)
	if err != nil {
		return "", err
	}

	// default to the only partition
	if partition == "" {
		if len(found) > 1 {
			return "", errors.New("please specify a partition; multiple found")
		}

		partition = found[0]
	}

	path := nbdPath + "p" + partition

	// check desired partition exists
	for i := 1; i <= 5; i++ {
		if _, err := os.Stat(path); err == nil {
			log.Info("desired partition %s found", partition)
			return path, nil
		}

		time.Sleep(time.Duration(i) * diskRetryDelay)
	}

	return "", fmt.Errorf("desired partition %s not found", partition)
}

// waitForPartitions tells the kernel to read the partition table of nbdPath
// again until a partition shows up, for at most 10 seconds. It returns the
// numbers of the partitions that it found.
func waitForPartitions(nbdPath string) ([]string, error) {
	f, err := os.Open(nbdPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	timeoutTime := time.Now().Add(partitionTimeout)
	for i := 1; ; i++ {
		if time.Now().After(timeoutTime) {
			return nil, errors.New("no partitions found on image")
		}

		syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), C.BLKRRPART, 0)

		found, err := listPartitions(nbdPath)
		if err != nil {
			return nil, err
		}

		if len(found) > 0 {
			log.Debug("partitions %v detected after %d attempt(s)", found, i)
			return found, nil
		}

		time.Sleep(diskRetryDelay)
	}
}

// listPartitions returns the numbers of the partition device files of
// nbdPath, for example "1" for /dev/nbd0p1.
func listPartitions(nbdPath string) ([]string, error) {
	entries, err := os.ReadDir(filepath.Dir(nbdPath))
	if err != nil {
		return nil, err
	}

	prefix := filepath.Base(nbdPath) + "p"

	var found []string
	for _, e := range entries {
		num, ok := strings.CutPrefix(e.Name(), prefix)
		if ok && num != "" && strings.Trim(num, "0123456789") == "" {
			found = append(found, num)
		}
	}

	return found, nil
}

// mountDevice mounts device at mntDir, retrying a few times.
func mountDevice(device, mntDir string, options []string) error {
	// we use mount(8), because the mount syscall (mount(2)) requires we
	// populate the fstype field, which we don't know
	args := append([]string{"mount"}, options...)
	args = append(args, device, mntDir)
	log.Debug("mount args: %v", args)

	var out string
	var err error

	for i := 1; i <= 5; i++ {
		out, err = processWrapper(args...)
		if err == nil {
			return nil
		}

		log.Debug("mount attempt %d failed: %v", i, err)
		time.Sleep(time.Duration(i) * diskRetryDelay)
	}

	return fmt.Errorf("%v: %v: %w", args, strings.TrimSpace(out), err)
}

// The nbd and mount functions and the delays are variables so that tests can
// replace them.
var (
	modprobe              = nbd.Modprobe
	connectDevice         = nbd.ConnectImage
	connectDeviceReadOnly = nbd.ConnectImageReadOnly
	disconnectDevice      = nbd.DisconnectDevice
	unmount               = syscall.Unmount

	diskRetryDelay   = 100 * time.Millisecond
	partitionTimeout = 10 * time.Second
)

// Close unmounts, disconnects nbd, and removes the mount point. If the unmount
// fails, Close keeps the device connected and the mount point in place.
func (mi *mountedImage) Close() error {
	if mi.mounted {
		if err := unmountBusy(mi.mntDir); err != nil {
			return fmt.Errorf("unable to unmount %s, %s stays connected: %w", mi.mntDir, mi.nbdPath, err)
		}
		mi.mounted = false
	}

	var errs []error
	if mi.nbdPath != "" {
		if err := disconnectDevice(mi.nbdPath); err != nil {
			errs = append(errs, err)
		} else {
			mi.nbdPath = ""
		}
	}

	if err := os.Remove(mi.mntDir); err != nil && !os.IsNotExist(err) {
		errs = append(errs, fmt.Errorf("unable to remove mount point: %w", err))
	}

	return errors.Join(errs...)
}

// unmountBusy unmounts dir, and tries again while the mount is busy.
func unmountBusy(dir string) error {
	var err error
	for i := 1; i <= 5; i++ {
		if err = unmount(dir, 0); !errors.Is(err, syscall.EBUSY) {
			return err
		}

		log.Debug("unmount attempt %d failed: %v", i, err)
		time.Sleep(time.Duration(i) * diskRetryDelay)
	}

	return err
}

// writableMountOptions returns the user options (or -w), then ntfs-3g.
func writableMountOptions(options []string) [][]string {
	if len(options) == 0 {
		options = []string{"-w"}
	}

	return [][]string{
		options,
		{"-t", "ntfs-3g"},
	}
}

// readOnlyMountOptions returns the user options plus recovery fallbacks, each
// ending with -r so user options cannot make the mount writable.
func readOnlyMountOptions(options []string) [][]string {
	fallbacks := [][]string{
		nil,
		{"-o", "noload"},     // ext2/3/4: skip journal replay
		{"-o", "norecovery"}, // xfs: skip log recovery
	}

	// ntfs: force mount even if dirty, unless the user picked a type
	if !hasMountType(options) {
		fallbacks = append(fallbacks, []string{"-t", "ntfs-3g", "-o", "force"})
	}

	var candidates [][]string
	for _, fallback := range fallbacks {
		candidates = append(candidates, slices.Concat(options, fallback, []string{"-r"}))
	}

	return candidates
}

// hasMountType returns true if the mount(8) options select a filesystem type.
func hasMountType(options []string) bool {
	for _, opt := range options {
		if opt == "--types" || strings.HasPrefix(opt, "--types=") {
			return true
		}

		if !strings.HasPrefix(opt, "-") || strings.HasPrefix(opt, "--") {
			continue
		}

		// short options can be grouped, as in -vt; a value ends the group
		for _, c := range opt[1:] {
			if c == 't' {
				return true
			}

			if strings.ContainsRune("LNOoTUp", c) {
				break
			}
		}
	}

	return false
}

// removeInMount deletes path (relative to the mounted image at mntDir). The
// parent directory is resolved first and must stay inside mntDir, so a symlink
// in the image (etc -> /etc) cannot redirect the delete to the host. A final
// symlink is removed as a link, never followed. An absolute symlink inside the
// image (var/run -> /run) resolves on the host, so it counts as an escape and
// is refused. Returns an error wrapping
// os.ErrNotExist when there is nothing to delete.
// ponytail: check-then-remove leaves a TOCTOU window; the mount is operator
// controlled. Switch to os.Root.RemoveAll when go.mod reaches 1.25.
func removeInMount(mntDir, path string) error {
	full := filepath.Join(mntDir, path)
	if _, err := os.Lstat(full); errors.Is(err, syscall.ENOTDIR) {
		// a path under a regular file (file/x) is as absent as a missing one
		return fmt.Errorf("%w: %s", os.ErrNotExist, path)
	} else if err != nil {
		return err
	}
	root, err := filepath.EvalSymlinks(mntDir)
	if err != nil {
		return err
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(full))
	if err != nil {
		return err
	}
	if rel, err := filepath.Rel(root, parent); err != nil || !filepath.IsLocal(rel) {
		return fmt.Errorf("path escapes the image: %q", path)
	}
	return os.RemoveAll(filepath.Join(parent, filepath.Base(full)))
}

// checkInject returns an error if a copy of source to target in the mounted
// image at mntDir would write outside mntDir: through a "..", or through a
// symlink in the image (etc -> /etc) to a host path. An absolute symlink that
// is correct in the guest counts as an escape too, as in removeInMount. So does
// a dangling symlink, because the copy can create the folder that it needs. A
// path through a place where the copy puts a symlink is an error too.
func checkInject(mntDir, source, target string) error {
	mntDir, err := filepath.Abs(mntDir)
	if err != nil {
		return err
	}
	root, err := filepath.EvalSymlinks(mntDir)
	if err != nil {
		return err
	}

	// cp copies into a target that is a directory
	dst := filepath.Join(mntDir, target)
	if info, err := os.Stat(dst); err == nil && info.IsDir() && filepath.Base(source) != ".." {
		dst = filepath.Join(dst, filepath.Base(source))
	}

	// WalkDir cleans the paths below its root, so link/.. needs its real path
	walkRoot := source
	if info, err := os.Lstat(source); err == nil && info.IsDir() {
		if walkRoot, err = filepath.EvalSymlinks(source); err != nil {
			return err
		}
	}

	links := map[string]bool{} // the places where the copy puts a link
	var dsts []string          // the part of each destination that exists

	// cp reports a source that it cannot read, so ignore the error here. The
	// check of target still runs, because diskInject makes its parent.
	err = filepath.WalkDir(walkRoot, func(path string, d fs.DirEntry, _ error) error {
		rel, err := filepath.Rel(walkRoot, path)
		if err != nil {
			return err
		}

		p := filepath.Join(dst, rel)
		if d != nil && !d.IsDir() && !d.Type().IsRegular() {
			if d.Type() == fs.ModeSymlink {
				// a link in a new folder is on no path of the image, and a link
				// that the image has already changes no path
				if place, err := resolveInRoot("/", p); err == nil && !sameLink(path, place) {
					links[place] = true
				}
			}

			// cp replaces a link at p and does not follow it
			p = filepath.Dir(p)
		}

		// the deepest part of the path that exists shows where cp writes
		for ; ; p = filepath.Dir(p) {
			resolved, err := filepath.EvalSymlinks(p)
			if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
				if info, err := os.Lstat(p); err == nil && info.Mode()&fs.ModeSymlink != 0 {
					return fmt.Errorf("path escapes the image: %q", target)
				}
				continue
			} else if err != nil {
				return err
			}

			if in, err := filepath.Rel(root, resolved); err != nil || !filepath.IsLocal(in) {
				return fmt.Errorf("path escapes the image: %q", target)
			}

			dsts = append(dsts, p)
			return nil
		}
	})
	if err != nil || len(links) == 0 {
		return err
	}

	for _, p := range dsts {
		// the host follows an absolute link from its own root
		_, err := walkInRoot("/", p, func(place string) error {
			if links[place] {
				return fmt.Errorf("a link of the source can redirect %q: the copy puts a link at %q", target, strings.TrimPrefix(place, root))
			}
			return nil
		})
		if err != nil {
			return err
		}
	}

	return nil
}

// sameLink returns true if a and b are symlinks with the same text.
func sameLink(a, b string) bool {
	x, err := os.Readlink(a)
	if err != nil {
		return false
	}
	y, err := os.Readlink(b)
	return err == nil && x == y
}

// diskInject injects files into or deletes files from a disk image.
// dst/partition specify the image and the partition number. for injecting
// files, pairs is the dst/src filepaths. for deleting files, paths is the
// comma-separated list of filepaths to delete. options can be used to supply
// mount arguments.
func diskInject(dst, partition string, pairs map[string]string, options []string, delete bool, paths []string) (err error) {
	mi, err := mountImage(dst, partition, false, options)
	if err != nil {
		return err
	}
	defer func() {
		closeImage(mi, dst, "the image changed", &err)
	}()

	if delete {
		// delete the file paths from mntDir.
		for _, path := range paths {
			if err := removeInMount(mi.mntDir, path); errors.Is(err, os.ErrNotExist) {
				log.Warn("[image %s] path does not exist to delete: %v", dst, path)
			} else if err != nil {
				return fmt.Errorf("[image %s] error deleting '%s': %v", dst, path, err)
			}
		}
	} else {
		// copy files/folders into mntDir
		for target, source := range pairs {
			if err := checkInject(mi.mntDir, source, target); err != nil {
				return fmt.Errorf("[image %s] error injecting '%s': %v", dst, target, err)
			}

			dir := filepath.Dir(filepath.Join(mi.mntDir, target))
			os.MkdirAll(dir, 0o775)

			out, err := processWrapper("cp", "-fr", "--", source, filepath.Join(mi.mntDir, target))
			if err != nil {
				return fmt.Errorf("[image %s] %v: %v", dst, out, err)
			}
		}
	}

	// explicitly flush buffers
	out, err := processWrapper("blockdev", "--flushbufs", mi.device)
	if err != nil {
		return fmt.Errorf("[image %s] unable to flush: %v %v", dst, out, err)
	}

	return nil
}

// diskExtract copies files out of image src; pairs maps host dst to image src.
func diskExtract(src, partition string, pairs map[string]string, options []string) (err error) {
	mi, err := mountImage(src, partition, true, options)
	if err != nil {
		return err
	}
	defer func() {
		closeImage(mi, src, "the files were copied", &err)
	}()

	if err := extractFiles(mi.mntDir, pairs); err != nil {
		return fmt.Errorf("[image %s] %w", src, err)
	}

	return nil
}

// closeImage closes mi. If *err is nil, a close error goes in *err with done,
// which tells what the command completed. Otherwise the close error is logged.
func closeImage(mi *mountedImage, image, done string, err *error) {
	cerr := mi.Close()
	if cerr == nil {
		return
	}

	if *err == nil {
		*err = fmt.Errorf("[image %s] %s, but cleanup failed: %w", image, done, cerr)
		return
	}

	log.Error("[image %s] %v", image, cerr)
}

// extractFiles copies pairs out of root, checking every source before copying any.
func extractFiles(root string, pairs map[string]string) error {
	dsts := slices.Sorted(maps.Keys(pairs))

	sources := map[string]string{}
	for _, dst := range dsts {
		if pairs[dst] == "" {
			return fmt.Errorf("empty source path for destination '%s'", dst)
		}

		mntPath, err := extractSource(root, pairs[dst])
		if err != nil {
			return err
		}

		sources[dst] = mntPath
	}

	for _, dst := range dsts {
		dir := filepath.Dir(dst)
		if err := os.MkdirAll(dir, 0o775); err != nil {
			return fmt.Errorf("error creating destination directory '%s': %w", dir, err)
		}

		// -r keeps links; --remove-destination avoids writing through host links
		out, err := processWrapper("cp", "-r", "--remove-destination", "--", sources[dst], dst)
		if err != nil {
			return fmt.Errorf("%v: %w", strings.TrimSpace(out), err)
		}
	}

	return nil
}

// extractSource returns the host path of source in the image at root, if it
// exists and has no special files.
func extractSource(root, source string) (string, error) {
	mntPath, err := resolveInRoot(root, source)
	if err != nil {
		return "", fmt.Errorf("error accessing '%s' in image: %w", source, err)
	}

	if _, err := os.Lstat(mntPath); err != nil {
		return "", fmt.Errorf("error accessing '%s' in image: %w", source, err)
	}

	if err := checkExtractable(root, mntPath); err != nil {
		return "", fmt.Errorf("cannot extract '%s': %w", source, err)
	}

	return mntPath, nil
}

// maxSymlinks limits the symbolic links that walkInRoot follows, so that a
// link loop fails.
const maxSymlinks = 255

// resolveInRoot resolves path with root as "/", so it cannot escape root.
// The final component is followed only if path ends with a slash.
func resolveInRoot(root, path string) (string, error) {
	return walkInRoot(root, path, nil)
}

// walkInRoot is resolveInRoot with an optional visit function. With visit, it
// also follows a final link, and it calls visit with each file, folder, and
// link on the way. An error of visit ends the walk.
func walkInRoot(root, path string, visit func(place string) error) (string, error) {
	resolved := "/"
	remaining := path
	links := 0

	for {
		var comp string
		var more bool
		comp, remaining, more = strings.Cut(strings.TrimLeft(remaining, "/"), "/")

		switch comp {
		case "":
			return filepath.Join(root, resolved), nil
		case ".":
			continue
		case "..":
			// filepath.Dir("/") is "/", so ".." cannot leave root
			resolved = filepath.Dir(resolved)
			continue
		}

		next := filepath.Join(resolved, comp)

		if visit != nil {
			if err := visit(filepath.Join(root, next)); err != nil {
				return "", err
			}
		} else if !more {
			return filepath.Join(root, next), nil
		}

		info, err := os.Lstat(filepath.Join(root, next))
		if err != nil {
			return "", err
		}

		if info.Mode()&fs.ModeSymlink == 0 {
			if !more {
				return filepath.Join(root, next), nil
			}

			if !info.IsDir() {
				return "", fmt.Errorf("'%s' is not a directory", next)
			}

			resolved = next
			continue
		}

		links++
		if links > maxSymlinks {
			return "", fmt.Errorf("too many levels of symbolic links in '%s'", path)
		}

		target, err := os.Readlink(filepath.Join(root, next))
		if err != nil {
			return "", err
		}

		// resolve the link target in place of the link; an absolute
		// target starts again at root
		if filepath.IsAbs(target) {
			resolved = "/"
		}
		if more {
			target += "/" + remaining
		}
		remaining = target
	}
}

// checkExtractable rejects device files, FIFOs, and sockets under path.
func checkExtractable(root, path string) error {
	// filepath.Walk calls lstat on each entry; the directory entry type that
	// WalkDir uses comes from the image and can differ from the inode.
	return filepath.Walk(path, func(p string, info fs.FileInfo, err error) error {
		if err != nil {
			return err
		}

		t := info.Mode().Type()
		if t.IsRegular() || t.IsDir() || t&fs.ModeSymlink != 0 {
			return nil
		}

		rel, err := filepath.Rel(root, p)
		if err != nil {
			rel = p
		}

		return fmt.Errorf("'/%s' is a special file (%v)", rel, t)
	})
}

// parseInjectPairs parses a list of strings containing src:dst pairs into a
// map of where the dst is the key and src is the value. We build the map this
// way so that one source file can be written to multiple destinations and so
// that we can detect and return an error if the user tries to inject two files
// with the same destination.
func parseInjectPairs(files []string) (map[string]string, error) {
	pairs := map[string]string{}

	// parse inject pairs
	for _, arg := range files {
		parts := strings.Split(arg, ":")
		if len(parts) != 2 {
			return nil, errors.New("malformed command; expected src:dst pairs")
		}

		if _, ok := pairs[parts[1]]; ok {
			return nil, fmt.Errorf("destination appears twice: `%v`", parts[1])
		}

		pairs[parts[1]] = parts[0]
		log.Debug("inject pair: %v, %v", parts[0], parts[1])
	}

	return pairs, nil
}

// checkInjectPairs returns an error if two destinations of an inject are one
// path in the image, such as /a and /./a.
func checkInjectPairs(pairs map[string]string) error {
	seen := map[string]string{}

	for _, dst := range slices.Sorted(maps.Keys(pairs)) {
		path := filepath.Join("/", dst)
		if first, ok := seen[path]; ok {
			return fmt.Errorf("destination appears twice: `%v` and `%v`", first, dst)
		}
		seen[path] = dst
	}

	return nil
}

// parseFiles parses the files argument passed into the 'disk inject ...'
// command. if options are used, the files argument gets turned into a
// minicli.Command StringArg, otherwise it gets turned into a ListArg.
// this function returns either a paths string slice if 'delete' is part
// of the original command, or a pairs string map.
func parseFiles(files interface{}, delete bool) (map[string]string, []string, error) {
	var pairs map[string]string
	var paths []string
	var err error
	switch v := files.(type) {
	case []string:
		if delete {
			for _, p := range v {
				paths = append(paths, strings.Split(p, ",")...)
			}
		} else {
			pairs, err = parseInjectPairs(v)
		}
	case string:
		if delete {
			paths = strings.Split(v, ",")
		} else {
			pairs, err = parseInjectPairs([]string{v})
		}
	default:
		return nil, nil, errors.New("error parsing files: unknown type")
	}

	// an empty path (e.g. from "foo.txt,") or "/" resolves to the mount
	// directory itself, and deleting it would wipe the whole image. A ".."
	// element could leave the mount directory once diskInject joins it.
	for _, p := range paths {
		if filepath.Clean("/"+p) == "/" {
			return nil, nil, fmt.Errorf("refusing to delete the image root: %q", p)
		}
		if slices.Contains(strings.Split(p, "/"), "..") {
			return nil, nil, fmt.Errorf("refusing to delete a path with \"..\": %q", p)
		}
	}

	return pairs, paths, err
}
