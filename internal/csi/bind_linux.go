package csi

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// Open the verified mount itself. Resolving the path again in a mount helper
// could bind the underlying kubelet directory after concurrent mount loss.
func openDirectory(path string) (int, error) {
	return unix.Openat2(unix.AT_FDCWD, path, &unix.OpenHow{
		Flags:   unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_NO_SYMLINKS,
	})
}

func descriptorMountID(fd int) (uint64, error) {
	var st unix.Statx_t
	if err := unix.Statx(fd, "", unix.AT_EMPTY_PATH, unix.STATX_MNT_ID, &st); err != nil {
		return 0, err
	}
	if st.Mask&unix.STATX_MNT_ID == 0 || st.Mnt_id == 0 {
		return 0, fmt.Errorf("kernel did not report mount ID")
	}
	return st.Mnt_id, nil
}

func pathMountID(path string) (uint64, error) {
	fd, err := openDirectory(path)
	if err != nil {
		return 0, err
	}
	defer func() { _ = unix.Close(fd) }()
	return descriptorMountID(fd)
}

type detachedBind struct {
	fd int
	id uint64
}

func cloneStage(stage *mountRecord) (bindTree, error) {
	fd, err := openDirectory(stage.target)
	if err != nil {
		return nil, err
	}
	defer func() { _ = unix.Close(fd) }()
	id, err := descriptorMountID(fd)
	if err != nil {
		return nil, err
	}
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return nil, err
	}
	dev := fmt.Sprintf("%d:%d", unix.Major(stat.Dev), unix.Minor(stat.Dev))
	if id != stage.id || dev != stage.majorMinor {
		return nil, &mountMismatchError{message: "staging mount changed before bind"}
	}
	tree, err := unix.OpenTree(fd, "", unix.AT_EMPTY_PATH|unix.OPEN_TREE_CLONE|unix.O_CLOEXEC)
	if err != nil {
		return nil, fmt.Errorf("clone staging mount: %w", err)
	}
	cloneID, err := descriptorMountID(tree)
	if err != nil {
		_ = unix.Close(tree)
		return nil, err
	}
	return &detachedBind{fd: tree, id: cloneID}, nil
}

func (b *detachedBind) mountID() uint64 { return b.id }
func (b *detachedBind) close()          { _ = unix.Close(b.fd) }
func (b *detachedBind) makeReadOnly() error {
	return unix.MountSetattr(b.fd, "", unix.AT_EMPTY_PATH, &unix.MountAttr{Attr_set: unix.MOUNT_ATTR_RDONLY})
}

func (b *detachedBind) attach(target string) error {
	fd, err := openDirectory(target)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(fd) }()
	// Pin the underlying directory before checking for another publisher.
	if existing, err := mountAt(target); err != nil {
		return err
	} else if existing != nil {
		return &mountMismatchError{message: "publish target became mounted"}
	}
	return unix.MoveMount(b.fd, "", fd, "", unix.MOVE_MOUNT_F_EMPTY_PATH|unix.MOVE_MOUNT_T_EMPTY_PATH)
}

// Follow the kernel's descriptor link directly. A path-based umount here
// could remove a replacement instead. Detach just this newly attached tree.
func (b *detachedBind) rollback() error {
	err := unix.Unmount(fmt.Sprintf("/proc/self/fd/%d", b.fd), unix.MNT_DETACH)
	if err == unix.EINVAL { // already detached
		return nil
	}
	return err
}
