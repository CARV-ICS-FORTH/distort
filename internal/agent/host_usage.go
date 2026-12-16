package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// The agent shares the host PID namespace. PID 1's mount table includes
// host mounts which lsblk in the agent's mount namespace cannot see.
type hostUsage struct {
	proc, block, controllers, subsystems string
	devNumber                            func(string) (string, error)
}

func localHostUsage() hostUsage {
	return hostUsage{proc: "/proc", block: sysClassBlock, controllers: sysClassNVMe,
		subsystems: "/sys/kernel/config/nvmet/subsystems", devNumber: blockDeviceNumber}
}

func blockDeviceNumber(path string) (string, error) {
	var stat unix.Stat_t
	if err := unix.Stat(path, &stat); err != nil {
		return "", err
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFBLK {
		return "", fmt.Errorf("%s is not a block device", path)
	}
	dev := uint64(stat.Rdev) //nolint:unconvert // Rdev is int32 on Darwin and uint64 on Linux.
	return fmt.Sprintf("%d:%d", unix.Major(dev), unix.Minor(dev)), nil
}

func readAttribute(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	v := strings.TrimSpace(string(b))
	if v == "" {
		return "", fmt.Errorf("empty attribute %s", path)
	}
	return v, nil
}

// Refuse namespaces not traceable to this controller, including unsupported
// multipath layouts. Linux may parent the disk under an NVMe subsystem.
func (h hostUsage) namespaceController(name, controller string) error {
	parent, err := filepath.EvalSymlinks(filepath.Join(h.block, name, "device"))
	if err != nil {
		return err
	}
	expected, err := filepath.EvalSymlinks(filepath.Join(h.controllers, controller))
	if err != nil {
		return err
	}
	if parent == expected {
		return nil
	}
	if !strings.HasPrefix(filepath.Base(parent), "nvme-subsys") {
		return fmt.Errorf("namespace %s belongs to %s, expected %s", name, parent, expected)
	}
	entries, err := os.ReadDir(parent)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), nvmeDriver) && entry.Name() != controller {
			if _, err := strconv.Atoi(strings.TrimPrefix(entry.Name(), nvmeDriver)); err == nil {
				return fmt.Errorf("namespace %s has another controller %s", name, entry.Name())
			}
		}
	}
	linked, err := filepath.EvalSymlinks(filepath.Join(parent, controller))
	if err != nil || linked != expected {
		return fmt.Errorf("cannot verify controller %s for %s", controller, name)
	}
	return nil
}

// Include partitions and every namespace. A holder is already sufficient
// evidence of a stacked user, regardless of whether that user is mounted.
func (h hostUsage) blockDevices(controller string) (map[string]string, error) {
	entries, err := os.ReadDir(h.block)
	if err != nil {
		return nil, err
	}
	numbers := map[string]string{}
	primary := controller + "n1"
	found := false
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, controller+"c") {
			return nil, fmt.Errorf("unsupported multipath namespace %s", name)
		}
		if !strings.HasPrefix(name, controller+"n") {
			continue
		}
		root := filepath.Join(h.block, name)
		if !strings.Contains(strings.TrimPrefix(name, controller+"n"), "p") {
			if err := h.namespaceController(name, controller); err != nil {
				return nil, err
			}
			nsid, err := readAttribute(filepath.Join(root, "nsid"))
			if err != nil {
				return nil, err
			}
			if nsid != strings.TrimPrefix(name, controller+"n") {
				return nil, fmt.Errorf("unexpected NSID %s on %s", nsid, name)
			}
			if name == primary {
				found = true
			}
		}
		holders, err := os.ReadDir(filepath.Join(root, "holders"))
		if err != nil {
			return nil, err
		}
		if len(holders) > 0 {
			return nil, fmt.Errorf("%s has holder %s", name, holders[0].Name())
		}
		number, err := readAttribute(filepath.Join(root, "dev"))
		if err != nil {
			return nil, err
		}
		path := "/dev/" + name
		actual, err := h.devNumber(path)
		if err != nil {
			return nil, err
		}
		if actual != number {
			return nil, fmt.Errorf("device number changed for %s", path)
		}
		numbers[number] = path
	}
	if !found {
		return nil, fmt.Errorf("missing namespace 1 on %s", controller)
	}
	return numbers, nil
}

func (h hostUsage) checkMounts(numbers map[string]string) error {
	// In the agent Pod a private PID namespace would present the same
	// mount namespace twice, even if PID 1 is a wrapper process.
	if h.proc == "/proc" {
		host, err := os.Readlink("/proc/1/ns/mnt")
		if err != nil {
			return err
		}
		self, err := os.Readlink("/proc/self/ns/mnt")
		if err != nil {
			return err
		}
		if host == self {
			return fmt.Errorf("cannot verify host mounts without hostPID")
		}
	}
	for _, pid := range []string{"1", "self"} {
		data, err := readAttribute(filepath.Join(h.proc, pid, "mountinfo"))
		if err != nil {
			return err
		}
		for line := range strings.SplitSeq(data, "\n") {
			prefix, suffix, ok := strings.Cut(line, " - ")
			fields, fs := strings.Fields(prefix), strings.Fields(suffix)
			if !ok || len(fields) < 6 || len(fs) < 3 || !strings.Contains(fields[2], ":") {
				return fmt.Errorf("invalid mountinfo for PID %s", pid)
			}
			if dev, ok := numbers[fields[2]]; ok {
				return fmt.Errorf("%s is mounted at %s", dev, fields[4])
			}
			// Filesystems such as btrfs can use an anonymous mount number.
			if strings.HasPrefix(fields[2], "0:") && strings.HasPrefix(fs[1], "/dev/") {
				number, err := h.devNumber(fs[1])
				if err != nil {
					return fmt.Errorf("resolve mount source %s: %w", fs[1], err)
				}
				if dev, ok := numbers[number]; ok {
					return fmt.Errorf("%s is mounted at %s", dev, fields[4])
				}
			}
		}
	}
	return nil
}

func (h hostUsage) checkSwap(numbers map[string]string) error {
	data, err := readAttribute(filepath.Join(h.proc, "swaps"))
	if err != nil {
		return err
	}
	header, rows, _ := strings.Cut(data, "\n")
	if !strings.HasPrefix(header, "Filename") {
		return fmt.Errorf("invalid swaps header")
	}
	if rows == "" {
		return nil
	}
	for row := range strings.SplitSeq(rows, "\n") {
		fields := strings.Fields(row)
		if len(fields) != 5 {
			return fmt.Errorf("invalid swaps entry")
		}
		// Swap files are covered by the mount check. Device aliases are
		// compared by major/minor, never by their spelling in /proc/swaps.
		if fields[1] == "file" {
			continue
		}
		number, err := h.devNumber(fields[0])
		if err != nil {
			return fmt.Errorf("resolve swap %s: %w", fields[0], err)
		}
		if dev, ok := numbers[number]; ok {
			return fmt.Errorf("%s is active swap", dev)
		}
	}
	return nil
}

func (h hostUsage) checkExports(numbers, owned map[string]string) error {
	subsystems, err := os.ReadDir(h.subsystems)
	if os.IsNotExist(err) {
		if h.proc == "/proc" {
			if _, moduleErr := os.Stat("/sys/module/nvmet"); !os.IsNotExist(moduleErr) {
				return fmt.Errorf("cannot inspect kernel targets: %w", err)
			}
		}
		return nil
	}
	if err != nil {
		return err
	}
	for _, subsystem := range subsystems {
		root := filepath.Join(h.subsystems, subsystem.Name(), "namespaces")
		namespaces, err := os.ReadDir(root)
		if err != nil {
			return err
		}
		for _, ns := range namespaces {
			dir := filepath.Join(root, ns.Name())
			enabled, err := readAttribute(filepath.Join(dir, "enable"))
			if err != nil {
				return err
			}
			if enabled == "0" {
				continue
			}
			path, err := readAttribute(filepath.Join(dir, "device_path"))
			if err != nil {
				return err
			}
			number, err := h.devNumber(path)
			if err != nil {
				return err
			}
			if dev, ok := numbers[number]; ok && (owned[dev] != subsystem.Name() || ns.Name() != "1" || path != dev) {
				return fmt.Errorf("%s is in use by foreign target %s", dev, subsystem.Name())
			}
		}
	}
	return nil
}

func (h hostUsage) check(controller string, owned *controllerOwners) error {
	numbers, err := h.blockDevices(controller)
	if err != nil {
		return err
	}
	if err := h.checkMounts(numbers); err != nil {
		return err
	}
	if err := h.checkSwap(numbers); err != nil {
		return err
	}
	if owned == nil {
		owned = &controllerOwners{}
	}
	if err := h.checkExports(numbers, owned.exports); err != nil {
		return err
	}
	// Unmounted partitions may contain foreign data. A retry after mkpart
	// can recognize its own GPT label before the backend ID is persisted.
	for _, path := range numbers {
		name := filepath.Base(path)
		if !strings.Contains(name, "p") {
			continue
		}
		uevent, err := readAttribute(filepath.Join(h.block, name, "uevent"))
		if err != nil {
			return err
		}
		label := ""
		for field := range strings.SplitSeq(uevent, "\n") {
			if value, ok := strings.CutPrefix(field, "PARTNAME="); ok {
				label = value
			}
		}
		if !strings.HasPrefix(name, controller+"n1p") || !owned.labels[label] {
			return fmt.Errorf("unrecognized partition %s on dedicated controller", path)
		}
	}
	return nil
}
