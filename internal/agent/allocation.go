package agent

import (
	"context"
	"errors"
	"fmt"

	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	storagev1alpha1 "distort/api/v1alpha1"
	"distort/internal/agent/plugins"
	"distort/internal/capacity"
	"distort/internal/volumeidentity"
)

const (
	allocationPlanned      = "Planned"
	allocationPreparing    = "Preparing"
	allocationCreating     = "Creating"
	allocationVerified     = "Verified"
	allocationInitializing = "Initializing"
	allocationInitialized  = "Initialized"
	allocationPublishing   = "Publishing"
)

// Only an object with no evidence of any old attempt may enter Planned.
// An old agent could already have created storage after writing ExternalID.
func freshRequest(part *storagev1alpha1.NVMePartition) bool {
	s := part.Status
	return !s.InitializationRequired && s.InitializationDurationMillis == 0 && s.AllocationPhase == "" && s.ExternalID == "" && s.VolumeID == "" && s.NQN == "" &&
		s.PortalIP == "" && s.PortalPort == 0 && backendVolumeIdentity(s) == (plugins.VolumeIdentity{}) &&
		(s.State == "" || s.State == storagev1alpha1.NVMePartitionStatePending) &&
		!controllerutil.ContainsFinalizer(part, partitionFinalizer)
}

func recordedAllocation(part *storagev1alpha1.NVMePartition) bool {
	s := part.Status
	switch s.AllocationPhase {
	case "", allocationVerified, allocationInitializing, allocationInitialized, allocationPublishing:
	default:
		return false
	}
	size, err := capacity.RoundUp(part.Spec.Size.Value())
	spdk := part.Spec.TargetBackend == "" || part.Spec.TargetBackend == spdkTargetBackend
	return err == nil && backendVolumeIdentity(s).ValidateAllocation(spdk, s.ExternalID, size) == nil
}

func sameAllocation(a, b storagev1alpha1.NVMePartitionStatus) bool {
	return a.InitializationRequired == b.InitializationRequired && a.InitializationDurationMillis == b.InitializationDurationMillis &&
		a.PortalIP == b.PortalIP && a.PortalPort == b.PortalPort && a.AllocationPhase == b.AllocationPhase && a.ExternalID == b.ExternalID && a.VolumeID == b.VolumeID &&
		a.NQN == b.NQN && a.PlacementFingerprint == b.PlacementFingerprint && backendVolumeIdentity(a) == backendVolumeIdentity(b)
}

func backendVolumeIdentity(s storagev1alpha1.NVMePartitionStatus) plugins.VolumeIdentity {
	id := plugins.VolumeIdentity{
		BackendVolumeID: s.BackendVolumeID, CapacityBytes: s.AllocatedCapacity.Value(),
		BaseBdev: s.SPDKBaseBdev, VolumeStoreName: s.SPDKLvstoreName, VolumeStoreUUID: s.SPDKLvstoreUUID,
		VolumeName: s.SPDKLvolName, VolumeUUID: s.SPDKLvolUUID,
		DiskUUID: s.KernelDiskUUID, PartitionUUID: s.KernelPartitionUUID, StartBytes: s.KernelStartBytes, EndBytes: s.KernelEndBytes,
	}
	if id.DiskUUID != "" {
		id.VolumeName = s.ExternalID
	}
	return id
}

func storeIdentity(s *storagev1alpha1.NVMePartitionStatus, id plugins.VolumeIdentity) {
	s.BackendVolumeID = id.BackendVolumeID
	s.AllocatedCapacity = *resource.NewQuantity(id.CapacityBytes, resource.BinarySI)
	s.KernelDiskUUID, s.KernelPartitionUUID = id.DiskUUID, id.PartitionUUID
	s.KernelStartBytes, s.KernelEndBytes = id.StartBytes, id.EndBytes
	if id.BaseBdev != "" {
		s.SPDKBaseBdev, s.SPDKLvstoreName, s.SPDKLvstoreUUID = id.BaseBdev, id.VolumeStoreName, id.VolumeStoreUUID
		s.SPDKLvolName, s.SPDKLvolUUID = id.VolumeName, id.VolumeUUID
	}
}

// A successful status update is the only permission to attempt the next
// external operation. An ambiguous write response always ends this reconcile.
type allocation struct {
	manager    *PartitionManager
	part       *storagev1alpha1.NVMePartition
	device     *storagev1alpha1.NVMeDevice
	controller HardwareNVMe
	volume     plugins.VolumeManager
	size       int64
}

func (a allocation) path() string {
	if a.controller.SPDK {
		return a.controller.Name
	}
	return "/dev/" + a.controller.Name + "n1"
}

func (a allocation) inspect(ctx context.Context) (plugins.VolumeIdentity, error) {
	return a.volume.InspectVolume(ctx, a.path(), a.controller.Name, a.part.Status.ExternalID, a.size)
}

var errControllerChanged = errors.New("controller failed postflight")

func (a allocation) confirm(ctx context.Context) error {
	if err := a.manager.confirmStorageDevice(ctx, a.part, a.device, a.controller); err != nil {
		return fmt.Errorf("%w: %w", errControllerChanged, err)
	}
	return nil
}

func (a allocation) advance(ctx context.Context, phase string, id plugins.VolumeIdentity) error {
	return a.manager.updatePartitionStatus(ctx, a.part, func(s *storagev1alpha1.NVMePartitionStatus) {
		s.AllocationPhase = phase
		storeIdentity(s, id)
	})
}

// Missing shared metadata might belong to another allocation on this disk.
// Never initialize over it, including while its owner is being deleted.
func (a allocation) checkSiblings(ctx context.Context, parent plugins.VolumeIdentity) error {
	var all storagev1alpha1.NVMePartitionList
	if err := a.manager.reader().List(ctx, &all); err != nil {
		return err
	}
	for i := range all.Items {
		other := &all.Items[i]
		if other.UID == a.part.UID || other.Spec.ParentDeviceSerialNumber != a.device.Spec.SerialNumber ||
			freshRequest(other) || other.Status.AllocationPhase == allocationPlanned {
			continue
		}
		prev := backendVolumeIdentity(other.Status)
		if !recordedAllocation(other) || parent.DiskUUID != prev.DiskUUID ||
			parent.BaseBdev != prev.BaseBdev || parent.VolumeStoreUUID != prev.VolumeStoreUUID {
			return fmt.Errorf("cannot verify shared storage for partition %s", client.ObjectKeyFromObject(other))
		}
		// A lost partition can make a reserved extent look free even when
		// the shared GPT still has the expected GUID.
		current, err := a.volume.InspectVolume(ctx, a.path(), a.controller.Name, other.Status.ExternalID, prev.CapacityBytes)
		if err == nil {
			err = plugins.CompareAllocation(prev, current)
		}
		if err != nil {
			return fmt.Errorf("cannot verify sibling allocation %s: %w", client.ObjectKeyFromObject(other), err)
		}
	}
	return nil
}

func (a allocation) validateOwner() error {
	derived, err := volumeidentity.New(a.part.Namespace, a.part.Name, a.part.UID)
	if err != nil {
		return err
	}
	s := a.part.Status
	if s.ExternalID != derived.ExternalID || s.VolumeID != derived.VolumeHandle {
		return fmt.Errorf("volume identity does not match partition UID, operator review required")
	}
	if s.NQN != "" && s.NQN != volumeidentity.NQN(s.ExternalID) {
		return fmt.Errorf("persisted NQN does not match volume identity")
	}
	return nil
}

// Creating reserves a specific parent and extent before the create call.
// Only a matching child discovered on that parent can complete that intent.
func (a allocation) verifyResult(id plugins.VolumeIdentity) error {
	if err := id.ValidateAllocation(a.controller.SPDK, a.part.Status.ExternalID, a.size); err != nil {
		return err
	}
	recorded := backendVolumeIdentity(a.part.Status)
	if a.part.Status.AllocationPhase == allocationCreating {
		id.BackendVolumeID, id.PartitionUUID, id.VolumeUUID, id.CapacityBytes = "", "", "", 0
		if id != recorded {
			return fmt.Errorf("created volume differs from recorded allocation intent")
		}
		return nil
	}
	if err := recorded.ValidateAllocation(a.controller.SPDK, a.part.Status.ExternalID, a.size); err != nil {
		return fmt.Errorf("incomplete recorded identity, operator review required: %w", err)
	}
	return plugins.CompareAllocation(recorded, id)
}

func (a allocation) verified(ctx context.Context) (plugins.VolumeIdentity, error) {
	id, err := a.inspect(ctx)
	if err != nil {
		return id, err
	}
	return id, a.verifyResult(id)
}

func (a allocation) prepare(ctx context.Context) (plugins.VolumeIdentity, error) {
	parent, err := a.inspect(ctx)
	if errors.Is(err, plugins.ErrStorageAbsent) && a.part.Status.AllocationPhase == allocationPlanned {
		if err := a.checkSiblings(ctx, parent); err != nil {
			return parent, err
		}
		if err := a.advance(ctx, allocationPreparing, plugins.VolumeIdentity{}); err != nil {
			return parent, err
		}
		if err := a.confirm(ctx); err != nil {
			return parent, err
		}
		if err := a.volume.SetupStorage(ctx, a.path(), a.controller.Name); err != nil {
			return parent, err
		}
		if err := a.confirm(ctx); err != nil {
			return parent, err
		}
		parent, err = a.inspect(ctx)
	}
	if err == nil {
		return parent, fmt.Errorf("volume already exists without a recorded creation intent")
	}
	if !errors.Is(err, plugins.ErrVolumeAbsent) {
		return parent, err
	}
	if err := parent.ValidateParent(a.controller.SPDK, a.part.Status.ExternalID, a.size); err != nil {
		return parent, err
	}
	return parent, a.checkSiblings(ctx, parent)
}

func (a allocation) create(ctx context.Context) (plugins.VolumeIdentity, error) {
	parent, err := a.prepare(ctx)
	if err != nil {
		return parent, err
	}
	if err := a.advance(ctx, allocationCreating, parent); err != nil {
		return parent, err
	}
	if err := a.confirm(ctx); err != nil {
		return parent, err
	}
	// The parent and the selected free extent must still match after the
	// status round trip. A pre-existing child is never a new allocation.
	now, err := a.inspect(ctx)
	if !errors.Is(err, plugins.ErrVolumeAbsent) || now != parent {
		return now, fmt.Errorf("storage changed before creation: %v", err)
	}
	created, err := a.volume.CreateVolume(ctx, a.path(), a.controller.Name, a.part.Status.ExternalID, a.size)
	if err != nil {
		return created, err
	}
	if err := a.confirm(ctx); err != nil {
		return created, err
	}
	if err := a.verifyResult(created); err != nil {
		return created, err
	}
	// Pin the first verified child identifier before another observation
	// can see a different child under the same name.
	if err := a.advance(ctx, allocationVerified, created); err != nil {
		return created, err
	}
	return a.verified(ctx)
}

func (a allocation) resolve(ctx context.Context) error {
	s := a.part.Status
	var id plugins.VolumeIdentity
	var err error
	if err := validateInitialization(s); err != nil {
		return err
	}
	switch s.AllocationPhase {
	case allocationPlanned, allocationPreparing:
		if backendVolumeIdentity(s) != (plugins.VolumeIdentity{}) || s.NQN != "" || s.State == storagev1alpha1.NVMePartitionStateExported {
			return fmt.Errorf("prior storage evidence conflicts with allocation phase")
		}
		if err := a.validateOwner(); err != nil {
			return err
		}
		id, err = a.create(ctx)
	case allocationCreating, allocationVerified, allocationInitializing, allocationInitialized, allocationPublishing, "":
		// Inspection never creates a replacement for an existing volume.
		id, err = a.verified(ctx)
		if err == nil {
			err = a.validateOwner()
		}
	default:
		return fmt.Errorf("unknown allocation phase %q", s.AllocationPhase)
	}
	if err != nil {
		return err
	}
	phase := a.part.Status.AllocationPhase
	if phase == allocationCreating {
		if err := a.advance(ctx, allocationVerified, id); err != nil {
			return err
		}
	}
	if a.part.Status.AllocationPhase == allocationVerified || a.part.Status.AllocationPhase == allocationInitializing {
		if err := a.initialize(ctx, id); err != nil {
			return err
		}
	}
	// Before export, durably mark the allocation as possibly exposed. A
	// lost export acknowledgement must never permit initialization again.
	// Verified legacy allocations are always treated as possibly exposed.
	if phase != allocationPublishing || id.BackendVolumeID != s.BackendVolumeID {
		return a.advance(ctx, allocationPublishing, id)
	}
	return nil
}

// A healthy target alone does not establish that its storage is still the
// recorded allocation. Verify it before granting any host access.
func (p *PartitionManager) verifyExportedStorage(ctx context.Context, part *storagev1alpha1.NVMePartition) error {
	device, err := p.verifyProvisioningAuthorization(ctx, part)
	if err != nil {
		return err
	}
	resolved, _, err := resolvePartitionPlugins(part)
	if err != nil {
		return err
	}
	observed, err := p.checkController(ctx, part, device, resolved.targetBackendName, true)
	if err != nil {
		return err
	}
	size, err := capacity.RoundUp(part.Spec.Size.Value())
	if err != nil {
		return err
	}
	op := allocation{manager: p, part: part, device: device, controller: observed, volume: resolved.volumeManager, size: size}
	if err := op.validateOwner(); err != nil {
		return err
	}
	if err := validateInitialization(part.Status); err != nil {
		return err
	}
	if phase := part.Status.AllocationPhase; phase != "" && phase != allocationPublishing {
		return fmt.Errorf("exported partition has inconsistent phase %s", phase)
	}
	id, err := op.verified(ctx)
	if err != nil {
		return err
	}
	if id.BackendVolumeID != part.Status.BackendVolumeID {
		return fmt.Errorf("export path changed, verify original storage before repair")
	}
	if part.Status.AllocationPhase == "" {
		if err := op.advance(ctx, allocationPublishing, id); err != nil {
			return err
		}
	}
	device, err = p.revalidateDevice(ctx, part, device, resolved.targetBackendName)
	if err != nil || !observed.SPDK {
		return err
	}
	return p.recordBackend(ctx, device, resolved.targetBackendName, observed)
}
