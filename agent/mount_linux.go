package agent

import (
	"errors"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// errNoDisk reports a label no block device carries.
var errNoDisk = errors.New("no such disk")

// sysBlock lists the block devices and devDir holds their nodes; tests
// point them at a fake tree.
var (
	sysBlock = "/sys/block"
	devDir   = "/dev"
)

// resolveLabel returns the device holding the filesystem labelled label:
// the target of /dev/disk/by-label/<label> where udev made one, else the
// first disk under /sys/block whose superblock carries that label.
func resolveLabel(label string) (string, error) {
	if dev, err := filepath.EvalSymlinks(filepath.Join(devDir, "disk", "by-label", label)); err == nil {
		return dev, nil
	}
	disks, err := os.ReadDir(sysBlock)
	if err != nil {
		return "", err
	}
	for _, d := range disks {
		dev := filepath.Join(devDir, d.Name())
		sb, err := readHead(dev)
		if err == nil && labelOf(sb) == label {
			return dev, nil
		}
	}
	return "", errNoDisk
}

// readHead returns the first 2048 bytes of dev, which hold the ext4
// superblock's label.
func readHead(dev string) ([]byte, error) {
	f, err := os.Open(dev)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	sb := make([]byte, 2048)
	if _, err := io.ReadFull(f, sb); err != nil {
		return nil, err
	}
	return sb, nil
}

// openMountinfo opens this process's mount table.
func openMountinfo() (io.ReadCloser, error) {
	return os.Open("/proc/self/mountinfo")
}

// mountExt4 mounts the ext4 filesystem on dev at path.
func mountExt4(dev, path string) error {
	return unix.Mount(dev, path, "ext4", 0, "")
}
