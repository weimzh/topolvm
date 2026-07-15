package driver

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

const (
	kataDirectVolumeRootPath = "/run/kata-containers/shared/direct-volumes"
	mountInfoFileName        = "mountInfo.json"
)

type mountInfo struct {
	VolumeType string            `json:"volume-type"`
	Device     string            `json:"device"`
	FsType     string            `json:"fstype"`
	Metadata   map[string]string `json:"metadata,omitempty"`
	Options    []string          `json:"options,omitempty"`
}

// directVolumeDir returns the Kata direct-volume directory for a publish path.
func directVolumeDir(volumePath string) string {
	return filepath.Join(kataDirectVolumeRootPath, base64.URLEncoding.EncodeToString([]byte(volumePath)))
}

// isDirectVolumeRegistered reports whether the volume is already registered as a
// Kata direct volume. When true the guest owns the block device and the host
// must not mount it again (a second host mount of the live ext4 corrupts it).
func isDirectVolumeRegistered(volumePath string) bool {
	_, err := os.Stat(filepath.Join(directVolumeDir(volumePath), mountInfoFileName))
	return err == nil
}

// flushBlockDevice forces the host block-device buffer cache out to persistent
// media and invalidates it, so the Kata VMM's O_DIRECT reads see exactly what
// ext4 wrote. Must be called after the host-side unmount. Without this the guest
// may read stale/incomplete metadata and fail to mount with EBADMSG (ext4
// metadata_csum mismatch).
func flushBlockDevice(devicePath string) error {
	// O_RDWR so fsync may issue a device-level FLUSH (REQ_OP_FLUSH).
	f, err := os.OpenFile(devicePath, os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("failed to open %s: %w", devicePath, err)
	}
	defer f.Close()

	// fsync -> blkdev_fsync: write back dirty pages and flush the device cache
	// so data reaches persistent media, not just the request queue.
	if err := f.Sync(); err != nil {
		return fmt.Errorf("failed to fsync %s: %w", devicePath, err)
	}
	// BLKFLSBUF -> fsync_bdev + invalidate_bdev: drop stale cached pages so the
	// VMM's O_DIRECT reads cannot collide with host page-cache coherency.
	if err := unix.IoctlSetInt(int(f.Fd()), unix.BLKFLSBUF, 0); err != nil {
		return fmt.Errorf("failed to flush buffers on %s: %w", devicePath, err)
	}
	return nil
}

func addDirectVolume(volumePath, devicePath, fsType string, readOnly bool) error {
	info := mountInfo{
		VolumeType: "block",
		Device:     devicePath,
		FsType:     fsType,
		Metadata:   map[string]string{},
	}
	if readOnly {
		info.Options = []string{"ro"}
	} else {
		info.Options = []string{"rw"}
	}

	data, err := json.Marshal(info)
	if err != nil {
		return fmt.Errorf("failed to marshal mountInfo: %w", err)
	}

	volumeDir := directVolumeDir(volumePath)
	if err := os.MkdirAll(volumeDir, 0700); err != nil {
		return fmt.Errorf("failed to create direct volume dir: %w", err)
	}

	if err := os.WriteFile(filepath.Join(volumeDir, mountInfoFileName), data, 0600); err != nil {
		return fmt.Errorf("failed to write mountInfo.json: %w", err)
	}

	return nil
}

func removeDirectVolume(volumePath string) error {
	return os.RemoveAll(directVolumeDir(volumePath))
}
