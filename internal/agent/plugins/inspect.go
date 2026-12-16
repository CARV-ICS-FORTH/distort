package plugins

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Probe the media directly. Cached udev identifiers can outlive a disk swap.
var guidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func readGUID(ctx context.Context, path, tag string) (string, error) {
	out, err := exec.CommandContext(ctx, "blkid", "-p", "-s", tag, "-o", "value", path).Output()
	if err != nil {
		return "", fmt.Errorf("probe %s on %s: %w", tag, path, err)
	}
	guid := strings.ToLower(strings.TrimSpace(string(out)))
	if !guidPattern.MatchString(guid) || guid == "00000000-0000-0000-0000-000000000000" {
		return "", fmt.Errorf("missing or invalid %s on %s", tag, path)
	}
	return guid, nil
}

func verifyKernelExtent(path string, start, size int64) error {
	for field, expected := range map[string]int64{"start": start, "size": size} {
		data, err := os.ReadFile(filepath.Join("/sys/class/block", filepath.Base(path), field))
		if err != nil {
			return err
		}
		// Linux block sysfs always uses 512-byte sectors.
		sectors, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
		if err != nil || expected%512 != 0 || sectors != expected/512 {
			return fmt.Errorf("kernel %s for %s does not match GPT", field, path)
		}
	}
	return nil
}

// InspectVolume reads the current GPT by owner label. A path is returned only
// after the partition, disk GUIDs and live block extent have been verified.
func (pv *PartedVolumeManager) InspectVolume(ctx context.Context, path, _, name string, size int64) (VolumeIdentity, error) {
	lock := devicePartitionLock(path)
	lock.Lock()
	defer lock.Unlock()
	return inspectPartition(ctx, path, name, size)
}

func inspectPartition(ctx context.Context, path, name string, size int64) (VolumeIdentity, error) {
	parts, free, err := readPartedTable(ctx, path, true)
	if isUnrecognizedDiskLabel(err) {
		out, probeErr := exec.CommandContext(ctx, "wipefs", "--no-act", "--noheadings", "--output", "TYPE", path).Output()
		if probeErr != nil {
			return VolumeIdentity{}, fmt.Errorf("inspect disk signatures: %w", probeErr)
		}
		if len(strings.TrimSpace(string(out))) != 0 {
			return VolumeIdentity{}, fmt.Errorf("unknown disk label with existing signatures on %s", path)
		}
		return VolumeIdentity{}, ErrStorageAbsent
	}
	if err != nil {
		return VolumeIdentity{}, err
	}
	disk, err := probeGUID(ctx, path, "PTUUID")
	if err != nil {
		return VolumeIdentity{}, err
	}
	id := VolumeIdentity{DiskUUID: disk, VolumeName: name}
	matches := partitionsNamed(parts, name)
	if len(matches) == 0 {
		if size > 0 {
			id.StartBytes, id.EndBytes, err = selectFreeExtent(free, size)
			if err != nil {
				return id, fmt.Errorf("%w: %w", ErrVolumeAbsent, err)
			}
		}
		return id, ErrVolumeAbsent
	}
	if len(matches) != 1 {
		return id, fmt.Errorf("ambiguous partition label %q", name)
	}
	part := matches[0]
	id.StartBytes, id.EndBytes = part.start, part.end
	id.CapacityBytes, err = partitionCapacity(part)
	if err != nil {
		return id, err
	}
	id.BackendVolumeID = partitionPath(path, part.number)
	id.PartitionUUID, err = probeGUID(ctx, id.BackendVolumeID, "PART_ENTRY_UUID")
	if err != nil {
		return id, err
	}
	if err := checkKernelExtent(id.BackendVolumeID, id.StartBytes, id.CapacityBytes); err != nil {
		return id, err
	}
	return id, nil
}

var probeGUID = readGUID
var checkKernelExtent = verifyKernelExtent

// Wait for asynchronous SPDK metadata examination before interpreting absence.
// Every selected lvol must report its own UUID and the UUID of its parent.
func (s *SPDKLvolManager) InspectVolume(ctx context.Context, _, base, name string, _ int64) (VolumeIdentity, error) {
	return inspectSPDKVolume(ctx, base, name, false)
}

func inspectSPDKVolume(ctx context.Context, base, name string, initializing bool) (VolumeIdentity, error) {
	if err := CallSPDKRPCContext(ctx, "bdev_wait_for_examine", nil); err != nil {
		return VolumeIdentity{}, err
	}
	stores, err := listSPDKLvstores(ctx)
	if err != nil {
		return VolumeIdentity{}, err
	}
	bdevs, err := listSPDKBdevs(ctx)
	if err != nil {
		return VolumeIdentity{}, err
	}
	id, err := inspectLvol(stores, bdevs, base, name)
	if err == nil && initializing {
		err = checkNewLvol(bdevs, id)
	}
	return id, err
}

func inspectLvol(stores []spdkLvstore, bdevs []spdkBdev, base, name string) (VolumeIdentity, error) {
	var id VolumeIdentity
	if stores == nil || bdevs == nil {
		return id, fmt.Errorf("incomplete SPDK inventory")
	}
	bases := matchingBdevs(bdevs, func(d spdkBdev) bool { return d.Name == base })
	if len(bases) != 1 || bdevs[bases[0]].Claimed == nil {
		return id, fmt.Errorf("cannot verify SPDK base %s", base)
	}
	claimed := *bdevs[bases[0]].Claimed
	var matches []spdkLvstore
	for _, store := range stores {
		if store.BaseBdev == base || store.Name == "lvs_"+base {
			matches = append(matches, store)
		}
	}
	if len(matches) == 0 && !claimed {
		for _, bdev := range bdevs {
			if slices.Contains(bdev.Aliases, "lvs_"+base+"/"+name) {
				return id, fmt.Errorf("SPDK alias exists without its store")
			}
		}
		return id, ErrStorageAbsent
	}
	if len(matches) != 1 || !claimed || matches[0].BaseBdev != base || matches[0].Name != "lvs_"+base || matches[0].UUID == "" {
		return id, fmt.Errorf("missing, conflicting or incomplete SPDK store on %s", base)
	}
	store := matches[0]
	id = VolumeIdentity{BaseBdev: base, VolumeStoreName: store.Name, VolumeStoreUUID: store.UUID, VolumeName: name}
	alias := store.Name + "/" + name
	found := matchingBdevs(bdevs, func(b spdkBdev) bool { return b.Name == alias || slices.Contains(b.Aliases, alias) })
	if len(found) == 0 {
		return id, ErrVolumeAbsent
	}
	if len(found) != 1 {
		return id, fmt.Errorf("ambiguous SPDK alias %s", alias)
	}
	b := bdevs[found[0]]
	if b.UUID == "" || b.DriverSpecific.Lvol == nil || b.DriverSpecific.Lvol.LvolStoreUUID != store.UUID {
		return id, fmt.Errorf("unverified SPDK identity for %s", alias)
	}
	if _, err := findCreatedLvol(bdevs, alias, b.UUID); err != nil {
		return id, err
	}
	size, err := spdkBdevCapacity(b)
	if err != nil {
		return id, err
	}
	return lvolIdentity(b, store, name, size), nil
}

// CompareAllocation accepts a Linux path change only when every stable
// identifier, the owner and the complete extent still match.
func CompareAllocation(recorded, observed VolumeIdentity) error {
	if recorded.DiskUUID != "" && recorded.PartitionUUID != "" {
		recorded.BackendVolumeID = observed.BackendVolumeID
	}
	if recorded != observed || observed.BackendVolumeID == "" {
		return fmt.Errorf("backing allocation identity or capacity changed")
	}
	return nil
}

func (id VolumeIdentity) ValidateParent(spdk bool, name string, size int64) error {
	if name == "" || id.VolumeName != name || size <= 0 {
		return fmt.Errorf("invalid volume ownership or size")
	}
	if spdk {
		if id.BaseBdev == "" || id.VolumeStoreName == "" || id.VolumeStoreUUID == "" || id.DiskUUID != "" {
			return fmt.Errorf("incomplete SPDK parent identity")
		}
	} else if id.DiskUUID == "" || id.StartBytes < 0 || id.EndBytes < id.StartBytes || id.EndBytes-id.StartBytes != size-1 || id.BaseBdev != "" {
		return fmt.Errorf("missing GPT identity or unexpected extent")
	}
	return nil
}

func (id VolumeIdentity) ValidateAllocation(spdk bool, name string, size int64) error {
	if err := id.ValidateParent(spdk, name, size); err != nil {
		return err
	}
	if id.CapacityBytes != size || id.BackendVolumeID == "" {
		return fmt.Errorf("missing backend identity or incorrect capacity")
	}
	if spdk {
		if id.VolumeUUID == "" || id.BackendVolumeID != id.VolumeStoreName+"/"+name {
			return fmt.Errorf("missing SPDK UUID or mismatched alias")
		}
	} else if id.PartitionUUID == "" {
		return fmt.Errorf("missing partition GUID")
	}
	return nil
}
