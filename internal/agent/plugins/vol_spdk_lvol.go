package plugins

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"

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

type lvolSelector struct {
	name    string
	matches []int
}

func resolveLvolForDeletion(bdevs []spdkBdev, volumeName string, identity VolumeIdentity) (*spdkBdev, error) {
	var selectors []lvolSelector
	if identity.VolumeUUID != "" {
		selectors = append(selectors, lvolSelector{"lvol UUID", matchingBdevs(bdevs, func(bdev spdkBdev) bool {
			return bdev.Name == identity.VolumeUUID || bdev.UUID == identity.VolumeUUID
		})})
	}
	if identity.BackendVolumeID != "" {
		selectors = append(selectors, lvolSelector{"backend volume ID", matchingBdevs(bdevs, func(bdev spdkBdev) bool {
			return bdev.Name == identity.BackendVolumeID || slices.Contains(bdev.Aliases, identity.BackendVolumeID)
		})})
	}
	if identity.VolumeStoreName != "" && identity.VolumeName != "" {
		alias := identity.VolumeStoreName + "/" + identity.VolumeName
		if alias != identity.BackendVolumeID {
			selectors = append(selectors, lvolSelector{"lvstore/name alias", matchingBdevs(bdevs, func(bdev spdkBdev) bool {
				return bdev.Name == alias || slices.Contains(bdev.Aliases, alias)
			})})
		}
	}
	// A legacy object can lack every backend identity if its status update was
	// lost. Use the globally unique external name only as a last-resort selector;
	// when an exact persisted selector exists, a broad suffix match could make an
	// otherwise safe legacy deletion ambiguous because of another old same-named
	// volume in a different lvstore.
	if len(selectors) == 0 && volumeName != "" {
		selectors = append(selectors, lvolSelector{"logical volume name", matchingBdevs(bdevs, func(bdev spdkBdev) bool {
			if bdev.Name == volumeName {
				return true
			}
			for _, alias := range bdev.Aliases {
				if alias == volumeName || strings.HasSuffix(alias, "/"+volumeName) {
					return true
				}
			}
			return false
		})})
	}
	if len(selectors) == 0 {
		return nil, fmt.Errorf("SPDK lvol cleanup has no stable identifier")
	}

	foundIndex := -1
	missing := false
	for _, selector := range selectors {
		if len(selector.matches) > 1 {
			return nil, fmt.Errorf("%s resolves to %d SPDK lvols", selector.name, len(selector.matches))
		}
		if len(selector.matches) == 0 {
			missing = true
			continue
		}
		if foundIndex >= 0 && foundIndex != selector.matches[0] {
			return nil, fmt.Errorf("persisted SPDK identifiers resolve to different lvols")
		}
		foundIndex = selector.matches[0]
	}
	if foundIndex < 0 {
		return nil, nil
	}
	if missing {
		return nil, fmt.Errorf("only some persisted SPDK identifiers resolve; refusing unsafe lvol deletion")
	}
	return &bdevs[foundIndex], nil
}

func validateLvolOwnership(candidate spdkBdev, stores []spdkLvstore, identity VolumeIdentity) error {
	var store *spdkLvstore
	for index := range stores {
		matchesUUID := identity.VolumeStoreUUID != "" && stores[index].UUID == identity.VolumeStoreUUID
		matchesName := identity.VolumeStoreName != "" && stores[index].Name == identity.VolumeStoreName
		if matchesUUID || matchesName {
			if store != nil && store.UUID != stores[index].UUID {
				return fmt.Errorf("persisted lvstore identifiers resolve to different stores")
			}
			store = &stores[index]
		}
	}
	if (identity.VolumeStoreUUID != "" || identity.VolumeStoreName != "") && store == nil {
		return fmt.Errorf("persisted SPDK lvstore cannot be resolved while its lvol still exists")
	}
	if store != nil {
		if identity.VolumeStoreUUID != "" && store.UUID != identity.VolumeStoreUUID {
			return fmt.Errorf("SPDK lvstore UUID does not match persisted identity")
		}
		if identity.VolumeStoreName != "" && store.Name != identity.VolumeStoreName {
			return fmt.Errorf("SPDK lvstore name does not match persisted identity")
		}
		if identity.BaseBdev != "" && store.BaseBdev != identity.BaseBdev {
			return fmt.Errorf("SPDK lvstore base bdev %q does not match persisted %q", store.BaseBdev, identity.BaseBdev)
		}
		if candidate.DriverSpecific.Lvol != nil && candidate.DriverSpecific.Lvol.LvolStoreUUID != "" &&
			store.UUID != candidate.DriverSpecific.Lvol.LvolStoreUUID {
			return fmt.Errorf("SPDK lvol belongs to lvstore UUID %q, not %q", candidate.DriverSpecific.Lvol.LvolStoreUUID, store.UUID)
		}
	}
	return nil
}

func (s *SPDKLvolManager) DeleteVolume(ctx context.Context, devicePath string, deviceName string, volumeName string, identity VolumeIdentity) error {
	if identity.BaseBdev != "" {
		if err := identity.ValidateAllocation(true, volumeName, identity.CapacityBytes); err != nil {
			return err
		}
		if err := CallSPDKRPCContext(ctx, "bdev_wait_for_examine", nil); err != nil {
			return err
		}
	}
	stores, err := listSPDKLvstores(ctx)
	if err != nil {
		return err
	}
	bdevs, err := listSPDKBdevs(ctx)
	if err != nil {
		return fmt.Errorf("list SPDK bdevs before deleting %q: %w", volumeName, err)
	}
	candidate, err := resolveLvolForDeletion(bdevs, volumeName, identity)
	if err != nil {
		return err
	}
	if identity.BaseBdev != "" {
		current, err := inspectLvol(stores, bdevs, identity.BaseBdev, volumeName)
		if candidate == nil && errors.Is(err, ErrVolumeAbsent) &&
			current.VolumeStoreUUID == identity.VolumeStoreUUID && current.VolumeStoreName == identity.VolumeStoreName {
			return nil
		}
		if err != nil {
			return err
		}
		if err := CompareAllocation(identity, current); err != nil {
			return err
		}
	}
	if candidate == nil {
		return nil
	}
	// A disconnected initializer can still be draining its last I/O.
	// Keep the reservation until SPDK releases the descriptor claim.
	if identity.BaseBdev != "" && (candidate.Claimed == nil || *candidate.Claimed) {
		return fmt.Errorf("cannot confirm SPDK lvol %q is unclaimed for deletion", volumeName)
	}
	if err := validateLvolOwnership(*candidate, stores, identity); err != nil {
		return err
	}

	deleteErr := CallSPDKRPCContext(ctx, "bdev_lvol_delete", nil, candidate.Name)
	bdevs, verifyErr := listSPDKBdevs(ctx)
	if verifyErr != nil {
		return fmt.Errorf("verify SPDK lvol absence after deletion: %w", verifyErr)
	}
	remaining, resolveErr := resolveLvolForDeletion(bdevs, volumeName, identity)
	if resolveErr != nil {
		return resolveErr
	}
	if remaining != nil {
		if deleteErr != nil {
			return fmt.Errorf("delete SPDK lvol %q: %w", candidate.Name, deleteErr)
		}
		return fmt.Errorf("SPDK lvol %q still exists after deletion", candidate.Name)
	}
	if identity.BaseBdev != "" {
		if _, err := inspectLvol(stores, bdevs, identity.BaseBdev, volumeName); !errors.Is(err, ErrVolumeAbsent) {
			return fmt.Errorf("could not verify SPDK lvol absence after deletion: %v", err)
		}
	}
	return nil
}
