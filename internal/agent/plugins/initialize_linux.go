package plugins

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

func (pv *PartedVolumeManager) InitializeVolume(ctx context.Context, path string, id VolumeIdentity) (result error) {
	lock := devicePartitionLock(path)
	lock.Lock()
	defer lock.Unlock()
	if err := id.ValidateAllocation(false, id.VolumeName, id.CapacityBytes); err != nil {
		return err
	}
	number, err := partitionNumberFromPath(path, id.BackendVolumeID)
	if err != nil {
		return err
	}
	// Exclusive block-device open rejects mounted or otherwise claimed
	// partitions. Direct I/O bypasses page cache for the verification pass.
	f, err := os.OpenFile(id.BackendVolumeID, os.O_RDWR|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_DIRECT, 0)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, f.Close()) }()
	if err := verifyOpenPartition(f, id); err != nil {
		return err
	}
	current, err := inspectPartition(ctx, path, id.VolumeName, id.CapacityBytes)
	if err != nil {
		return err
	}
	if current != id {
		return fmt.Errorf("partition identity changed after open")
	}
	parts, _, err := readPartedTable(ctx, path, false)
	if err != nil {
		return err
	}
	if err := checkExtentBounds(parts, number, id); err != nil {
		return err
	}
	// mmap supplies page alignment for direct reads and writes.
	buf, err := unix.Mmap(-1, 0, 1<<20, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANON)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, unix.Munmap(buf)) }()
	return clearAndVerify(ctx, f, id.CapacityBytes, buf)
}

func verifyOpenPartition(f *os.File, id VolumeIdentity) error {
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFBLK {
		return fmt.Errorf("initialization requires a block device")
	}
	dev, err := os.ReadFile(filepath.Join("/sys/class/block", filepath.Base(f.Name()), "dev"))
	if err != nil {
		return err
	}
	actual := fmt.Sprintf("%d:%d", unix.Major(st.Rdev), unix.Minor(st.Rdev))
	if strings.TrimSpace(string(dev)) != actual {
		return fmt.Errorf("partition device number changed")
	}
	end, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return err
	}
	if end != id.CapacityBytes {
		return fmt.Errorf("partition size changed to %d", end)
	}
	return nil
}
