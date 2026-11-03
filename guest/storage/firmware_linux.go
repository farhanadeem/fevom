package storage

import (
	"errors"
	"fmt"
	"path/filepath"

	"fev/guest/internal/btrfs"
)

const FirmwareSubvolume = "@usb-firmware"

func (v *Volume) EnsureFirmwareSubvolume() (string, error) {
	if v.out.ReadOnly {
		return "", errors.New("the data disk is mounted read-only")
	}
	if v.ctl == nil {
		return "", fmt.Errorf("the data filesystem is at layout %d and has no quota groups", v.layout)
	}
	path := filepath.Join(v.cfg.Target, FirmwareSubvolume)
	if _, err := subvolumeID(path); err == nil {
		return path, nil
	}
	dir, err := openDir(v.cfg.Target)
	if err != nil {
		return "", err
	}
	defer dir.Close()
	if err := btrfs.CreateSubvolumeIn(dir, FirmwareSubvolume, nil); err != nil {
		return "", fmt.Errorf("make the firmware subvolume: %w", err)
	}
	return path, nil
}
