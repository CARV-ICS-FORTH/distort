package plugins

import (
	"context"
	"errors"
	"fmt"
	"sync"
)

// ExportObservationError reports that export state could not be observed
// reliably. Reconcilers must retry without changing an existing export.
type ExportObservationError struct {
	Err error
}

func (e *ExportObservationError) Error() string { return e.Err.Error() }
func (e *ExportObservationError) Unwrap() error { return e.Err }

func IsExportObservationError(err error) bool {
	var observationErr *ExportObservationError
	return errors.As(err, &observationErr)
}

// DeviceBinding is valid only for the current reconciliation. Recheck must
// succeed immediately before a driver transition, including after SPDK startup.
type DeviceBinding struct {
	PCIAddress, Name string
	Userspace        bool
	Recheck          func() error
}

// TargetBackend defines the interface that all target export plugins must implement.
type TargetBackend interface {
	// Name returns the identifier of the backend (e.g., "spdk", "kernel")
	Name() string

	// SetupDevice prepares the physical device for this backend (e.g. unbinding/binding drivers)
	SetupDevice(ctx context.Context, binding DeviceBinding, options map[string]string) error

	// ExportVolume exports a block device or volume as an NVMe-oF target.
	// Returns the exported subsystem NQN and an error.
	ExportVolume(ctx context.Context, volumeName string, blockPath string, portalIP string, portalPort int, options map[string]string) (string, error)

	// UnexportVolume removes the NVMe-oF target export for the given volume.
	UnexportVolume(ctx context.Context, nqn string) error

	// ReconcileHostAccess makes hostNQN the only host authorized for the
	// subsystem. An empty hostNQN revokes all access. Implementations must revoke
	// old connections before authorizing a replacement host.
	ReconcileHostAccess(ctx context.Context, nqn string, hostNQN string) error
}

// ExportHealthChecker verifies the complete persisted export identity. Backends
// implementing it may also restore their supervised target process before the
// check. A missing export requires storage verification before repair.
type ExportHealthChecker interface {
	CheckExport(ctx context.Context, nqn, blockPath, portalIP string, portalPort int, options map[string]string) error
}

// VolumeIdentity contains the stable backend identifiers needed to address one
// carved volume exactly. A kernel block path alone is not a stable identity.
type VolumeIdentity struct {
	DiskUUID        string
	PartitionUUID   string
	StartBytes      int64
	EndBytes        int64
	BackendVolumeID string
	CapacityBytes   int64
	BaseBdev        string
	VolumeStoreName string
	VolumeStoreUUID string
	VolumeName      string
	VolumeUUID      string
}

var (
	ErrStorageAbsent = errors.New("storage container is absent")
	ErrVolumeAbsent  = errors.New("volume is absent")
)

// VolumeManager defines the interface that all volume carving/management plugins must implement.
type VolumeManager interface {
	// Name returns the identifier of the volume manager (e.g., "partition", "lvm")
	Name() string

	// InspectVolume is read-only. ErrVolumeAbsent includes the observed parent
	// identity and planned extent. All other inspection errors block creation.
	InspectVolume(ctx context.Context, devicePath, deviceName, volumeName string, sizeBytes int64) (VolumeIdentity, error)

	// SetupStorage prepares the physical device for carving (e.g., creating lvstore or LVM VG)
	SetupStorage(ctx context.Context, devicePath string, deviceName string) error

	// CreateVolume carves out a volume of the specified size (in bytes)
	// Returns the stable identity of the resulting block device/volume and error.
	CreateVolume(ctx context.Context, devicePath string, deviceName string, volumeName string, sizeBytes int64) (VolumeIdentity, error)

	// InitializeVolume zeroes and verifies every logical byte of a new,
	// exclusively held allocation. Only called for durable, unpublished intent.
	InitializeVolume(ctx context.Context, devicePath string, id VolumeIdentity) error

	// DeleteVolume deletes the exact carved volume returned by CreateVolume.
	DeleteVolume(ctx context.Context, devicePath string, deviceName string, volumeName string, identity VolumeIdentity) error
}

var (
	backendsMu sync.RWMutex
	backends   = make(map[string]TargetBackend)

	volumeManagersMu sync.RWMutex
	volumeManagers   = make(map[string]VolumeManager)
)

// RegisterTargetBackend registers a target backend plugin.
func RegisterTargetBackend(b TargetBackend) {
	backendsMu.Lock()
	defer backendsMu.Unlock()
	if b == nil {
		panic("backend is nil")
	}
	backends[b.Name()] = b
}

// GetTargetBackend retrieves a target backend plugin by name.
func GetTargetBackend(name string) (TargetBackend, error) {
	backendsMu.RLock()
	defer backendsMu.RUnlock()
	b, exists := backends[name]
	if !exists {
		return nil, fmt.Errorf("target backend %q not found", name)
	}
	return b, nil
}

// RegisterVolumeManager registers a volume manager plugin.
func RegisterVolumeManager(vm VolumeManager) {
	volumeManagersMu.Lock()
	defer volumeManagersMu.Unlock()
	if vm == nil {
		panic("volume manager is nil")
	}
	volumeManagers[vm.Name()] = vm
}

// GetVolumeManager retrieves a volume manager plugin by name.
func GetVolumeManager(name string) (VolumeManager, error) {
	volumeManagersMu.RLock()
	defer volumeManagersMu.RUnlock()
	vm, exists := volumeManagers[name]
	if !exists {
		return nil, fmt.Errorf("volume manager %q not found", name)
	}
	return vm, nil
}
