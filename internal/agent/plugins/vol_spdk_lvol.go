package plugins

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"

	"distort/internal/capacity"
)

type SPDKLvolManager struct{}

const mebibyteBytes int64 = 1024 * 1024

type spdkLvstore struct {
	UUID     string `json:"uuid"`
	Name     string `json:"name"`
	BaseBdev string `json:"base_bdev"`
}

type spdkLvolDetails struct {
	LvolStoreUUID string `json:"lvol_store_uuid"`
	BaseBdev      string `json:"base_bdev"`
	Thin          *bool  `json:"thin_provision"`
	Clone         *bool  `json:"clone"`
	ExternalClone *bool  `json:"esnap_clone"`
	Snapshot      *bool  `json:"snapshot"`
}

type spdkBdev struct {
	Claimed        *bool    `json:"claimed"`
	Name           string   `json:"name"`
	UUID           string   `json:"uuid"`
	Aliases        []string `json:"aliases"`
	BlockSize      uint64   `json:"block_size"`
	NumBlocks      uint64   `json:"num_blocks"`
	DriverSpecific struct {
		Lvol *spdkLvolDetails `json:"lvol,omitempty"`
	} `json:"driver_specific"`
}

func init() {
	RegisterVolumeManager(&SPDKLvolManager{})
}

func (s *SPDKLvolManager) Name() string {
	return "spdk-lvol"
}

func listSPDKLvstores(ctx context.Context) ([]spdkLvstore, error) {
	var stores []spdkLvstore
	if err := CallSPDKRPCContext(ctx, "bdev_lvol_get_lvstores", &stores); err != nil {
		return nil, fmt.Errorf("failed to list SPDK logical volume stores: %w", err)
	}
	return stores, nil
}

func listSPDKBdevs(ctx context.Context) ([]spdkBdev, error) {
	var bdevs []spdkBdev
	if err := CallSPDKRPCContext(ctx, "bdev_get_bdevs", &bdevs); err != nil {
		return nil, fmt.Errorf("failed to list SPDK bdevs: %w", err)
	}
	return bdevs, nil
}

func lvstoreForBaseBdev(stores []spdkLvstore, baseBdev string) (spdkLvstore, error) {
	var matches []spdkLvstore
	for _, store := range stores {
		if store.BaseBdev == baseBdev {
			matches = append(matches, store)
		}
	}
	if len(matches) != 1 {
		return spdkLvstore{}, fmt.Errorf("found %d SPDK logical volume stores for base bdev %q, want exactly one", len(matches), baseBdev)
	}
	return matches[0], nil
}

func GetLvstoreName(ctx context.Context, deviceName string) (string, error) {
	stores, err := listSPDKLvstores(ctx)
	if err != nil {
		return "", err
	}
	store, err := lvstoreForBaseBdev(stores, deviceName)
	if err != nil {
		return "", err
	}
	return store.Name, nil
}

func (s *SPDKLvolManager) SetupStorage(ctx context.Context, devicePath string, deviceName string) error {
	stores, err := listSPDKLvstores(ctx)
	if err != nil {
		return err
	}
	for _, store := range stores {
		if store.BaseBdev == deviceName {
			return nil
		}
	}
	storeName := "lvs_" + deviceName
	return CallSPDKRPCContext(ctx, "bdev_lvol_create_lvstore", nil, deviceName, storeName)
}

func matchingBdevs(bdevs []spdkBdev, match func(spdkBdev) bool) []int {
	var matches []int
	for index, bdev := range bdevs {
		if match(bdev) {
			matches = append(matches, index)
		}
	}
	return matches
}

func lvolIdentity(bdev spdkBdev, store spdkLvstore, volumeName string, capacityBytes int64) VolumeIdentity {
	alias := store.Name + "/" + volumeName
	uuid := bdev.UUID
	if uuid == "" {
		uuid = bdev.Name
	}
	return VolumeIdentity{
		BackendVolumeID: alias,
		CapacityBytes:   capacityBytes,
		BaseBdev:        store.BaseBdev,
		VolumeStoreName: store.Name,
		VolumeStoreUUID: store.UUID,
		VolumeName:      volumeName,
		VolumeUUID:      uuid,
	}
}

func spdkBdevCapacity(bdev spdkBdev) (int64, error) {
	if bdev.BlockSize == 0 || bdev.NumBlocks == 0 {
		return 0, fmt.Errorf("SPDK bdev %q has incomplete capacity metadata", bdev.Name)
	}
	if bdev.NumBlocks > math.MaxInt64/bdev.BlockSize {
		return 0, fmt.Errorf("SPDK bdev %q capacity overflows int64", bdev.Name)
	}
	return int64(bdev.BlockSize * bdev.NumBlocks), nil
}

func findCreatedLvol(bdevs []spdkBdev, alias, uuid string) (spdkBdev, error) {
	matches := matchingBdevs(bdevs, func(bdev spdkBdev) bool {
		matchesUUID := uuid != "" && (bdev.Name == uuid || bdev.UUID == uuid)
		return matchesUUID || bdev.Name == alias || slices.Contains(bdev.Aliases, alias)
	})
	if len(matches) != 1 {
		return spdkBdev{}, fmt.Errorf("found %d SPDK lvol bdevs for alias %q and UUID %q, want exactly one", len(matches), alias, uuid)
	}
	return bdevs[matches[0]], nil
}

func (s *SPDKLvolManager) CreateVolume(ctx context.Context, devicePath string, deviceName string, volumeName string, sizeBytes int64) (VolumeIdentity, error) {
	allocatedBytes, err := capacity.RoundUp(sizeBytes)
	if err != nil {
		return VolumeIdentity{}, err
	}
	stores, err := listSPDKLvstores(ctx)
	if err != nil {
		return VolumeIdentity{}, err
	}
	store, err := lvstoreForBaseBdev(stores, deviceName)
	if err != nil {
		return VolumeIdentity{}, err
	}
	alias := store.Name + "/" + volumeName

	bdevs, err := listSPDKBdevs(ctx)
	if err != nil {
		return VolumeIdentity{}, fmt.Errorf("list SPDK bdevs before creating %q: %w", alias, err)
	}
	existing, err := findCreatedLvol(bdevs, alias, "")
	if err == nil {
		if existing.UUID == "" || existing.DriverSpecific.Lvol == nil || existing.DriverSpecific.Lvol.LvolStoreUUID != store.UUID {
			return VolumeIdentity{}, fmt.Errorf("unverified existing SPDK lvol %q", alias)
		}
		actualBytes, capacityErr := spdkBdevCapacity(existing)
		if capacityErr != nil {
			return VolumeIdentity{}, capacityErr
		}
		if actualBytes != allocatedBytes {
			return VolumeIdentity{}, fmt.Errorf("existing SPDK lvol %q has capacity %d bytes, want %d", alias, actualBytes, allocatedBytes)
		}
		return lvolIdentity(existing, store, volumeName, actualBytes), nil
	}
	if matches := matchingBdevs(bdevs, func(bdev spdkBdev) bool {
		return bdev.Name == alias || slices.Contains(bdev.Aliases, alias)
	}); len(matches) > 1 {
		return VolumeIdentity{}, fmt.Errorf("multiple SPDK lvol bdevs use alias %q", alias)
	}

	sizeMB := allocatedBytes / mebibyteBytes
	var uuid string
	if err := CallSPDKRPCContext(ctx, "bdev_lvol_create", &uuid, "-l", store.Name, volumeName, fmt.Sprintf("%d", sizeMB)); err != nil {
		return VolumeIdentity{}, err
	}

	bdevs, err = listSPDKBdevs(ctx)
	if err != nil {
		return VolumeIdentity{}, fmt.Errorf("verify SPDK lvol %q after creation: %w", alias, err)
	}
	created, err := findCreatedLvol(bdevs, alias, uuid)
	if err != nil {
		return VolumeIdentity{}, err
	}
	actualBytes, err := spdkBdevCapacity(created)
	if err != nil {
		return VolumeIdentity{}, err
	}
	if actualBytes != allocatedBytes {
		return VolumeIdentity{}, fmt.Errorf("created SPDK lvol %q has capacity %d bytes, want %d", alias, actualBytes, allocatedBytes)
	}
	identity := lvolIdentity(created, store, volumeName, actualBytes)
	if uuid == "" || uuid != identity.VolumeUUID || created.UUID == "" || !slices.Contains(created.Aliases, alias) ||
		created.DriverSpecific.Lvol == nil || created.DriverSpecific.Lvol.LvolStoreUUID != store.UUID {
		return VolumeIdentity{}, fmt.Errorf("SPDK create response disagrees with lvol UUID or alias for %s", alias)
	}
	return identity, nil
}

// cleanupLvol returns nil only for verified absence on the original, loaded
// store. A UUID without its alias (or vice versa) is conflicting evidence.
func cleanupLvol(ctx context.Context, id VolumeIdentity) (*spdkBdev, error) {
	if err := id.ValidateAllocation(true, id.VolumeName, id.CapacityBytes); err != nil {
		return nil, err
	}
	if err := CallSPDKRPCContext(ctx, "bdev_wait_for_examine", nil); err != nil {
		return nil, err
	}
	stores, err := listSPDKLvstores(ctx)
	if err != nil {
		return nil, err
	}
	bdevs, err := listSPDKBdevs(ctx)
	if err != nil {
		return nil, err
	}
	candidate, err := cleanupCandidate(stores, bdevs, id)
	if err != nil {
		return nil, err
	}
	current, err := inspectLvol(stores, bdevs, id.BaseBdev, id.VolumeName)
	if errors.Is(err, ErrVolumeAbsent) && candidate == nil && current.VolumeStoreUUID == id.VolumeStoreUUID && current.VolumeStoreName == id.VolumeStoreName {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("cannot verify original SPDK store %s on %s: %w", id.VolumeStoreUUID, id.BaseBdev, err)
	}
	if err := CompareAllocation(id, current); err != nil {
		return nil, err
	}
	if candidate == nil || candidate.DriverSpecific.Lvol == nil || candidate.DriverSpecific.Lvol.BaseBdev != id.BaseBdev {
		return nil, fmt.Errorf("cannot verify SPDK lvol %s on %s", id.VolumeUUID, id.BaseBdev)
	}
	return candidate, nil
}

func cleanupCandidate(stores []spdkLvstore, bdevs []spdkBdev, id VolumeIdentity) (*spdkBdev, error) {
	for _, store := range stores {
		if store.UUID == "" || store.BaseBdev == "" || store.Name == "" {
			return nil, fmt.Errorf("incomplete SPDK store inventory")
		}
		if store.UUID == id.VolumeStoreUUID && (store.Name != id.VolumeStoreName || store.BaseBdev != id.BaseBdev) {
			return nil, fmt.Errorf("store UUID %s belongs to a different namespace", store.UUID)
		}
	}
	var candidate *spdkBdev
	for i := range bdevs {
		b := &bdevs[i]
		if b.Name == "" || slices.Contains(b.Aliases, id.VolumeUUID) || slices.Contains(b.Aliases, id.BaseBdev) {
			return nil, fmt.Errorf("incomplete or conflicting SPDK bdev inventory")
		}
		if b.Name == id.VolumeUUID || b.UUID == id.VolumeUUID {
			if candidate != nil || b.Name != id.VolumeUUID || b.UUID != id.VolumeUUID || !slices.Contains(b.Aliases, id.BackendVolumeID) {
				return nil, fmt.Errorf("conflicting SPDK lvol UUID %s or alias %s", id.VolumeUUID, id.BackendVolumeID)
			}
			candidate = b
		}
	}
	return candidate, nil
}

func (s *SPDKLvolManager) DeleteVolume(ctx context.Context, _, _, volumeName string, id VolumeIdentity) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if id.VolumeName != volumeName {
		return fmt.Errorf("SPDK cleanup requires the original volume identity")
	}
	candidate, err := cleanupLvol(ctx, id)
	if err != nil || candidate == nil {
		return err
	}
	// A disconnected initializer can still be draining its last I/O.
	if candidate.Claimed == nil || *candidate.Claimed {
		return fmt.Errorf("cannot confirm SPDK lvol %q is unclaimed for deletion", volumeName)
	}
	deleteErr := CallSPDKRPCContext(ctx, "bdev_lvol_delete", nil, id.VolumeUUID)
	remaining, err := cleanupLvol(ctx, id)
	if err != nil {
		return fmt.Errorf("verify lvol %s after deletion: %w", id.VolumeUUID, errors.Join(err, deleteErr))
	}
	if remaining != nil {
		return errors.Join(fmt.Errorf("SPDK lvol %s still exists after deletion", id.VolumeUUID), deleteErr)
	}
	return nil
}
