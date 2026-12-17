package agent

import (
	"context"
	"fmt"
	"strings"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	storage "distort/api/v1alpha1"
	"distort/internal/agent/plugins"
	"distort/internal/placementauth"
)

type cleanupTarget interface {
	OpenForCleanup(context.Context, plugins.DeviceBinding, map[string]string, plugins.VolumeIdentity) error
	VerifyCleanup(context.Context, plugins.VolumeIdentity) error
}

// Reopening an existing controller only permits access reduction and
// destruction of the recorded child. It never requires an active claim.
type cleanupController struct {
	p      *PartitionManager
	part   *storage.NVMePartition
	device *storage.NVMeDevice
	probe  controllerProbe
}

func (c cleanupController) check(ctx context.Context, post bool) error {
	p, part, original := c.p, c.part, c.device
	owned, err := p.controllerUsers(ctx, original, spdkTargetBackend)
	if err != nil {
		return err
	}
	hw, err := c.probe.inspect(original, part, spdkTargetBackend, owned, post)
	if err != nil {
		return fmt.Errorf("verify SPDK controller for cleanup: %w", err)
	}
	if !hw.SPDK {
		return fmt.Errorf("cleanup cannot change PCI drivers")
	}
	var live storage.NVMePartition
	if err := p.reader().Get(ctx, client.ObjectKeyFromObject(part), &live); err != nil {
		return err
	}
	if live.UID != part.UID || live.Generation != part.Generation || !sameAllocation(live.Status, part.Status) ||
		live.DeletionTimestamp.IsZero() != part.DeletionTimestamp.IsZero() || !controllerutil.ContainsFinalizer(&live, partitionFinalizer) ||
		controllerQuarantined(&live) || (live.Status.PlacementFingerprint != "" && !placementauth.IsAuthorized(&live)) {
		return fmt.Errorf("partition ownership changed during SPDK cleanup")
	}
	var current storage.NVMeDevice
	if err := p.reader().Get(ctx, client.ObjectKeyFromObject(original), &current); err != nil {
		return err
	}
	if current.UID != original.UID || current.Generation != original.Generation || !current.DeletionTimestamp.IsZero() ||
		current.Spec.PCIAddress != original.Spec.PCIAddress || current.Spec.SerialNumber != part.Spec.ParentDeviceSerialNumber ||
		current.Spec.NodeName != p.NodeName || current.Spec.TotalCapacity.Cmp(original.Spec.TotalCapacity) != 0 ||
		current.Status.ActiveBackend != spdkTargetBackend || !claimReferencesEqual(current.Status.ClaimRef, part.Spec.ClaimRef) ||
		current.Status.SPDKBindingFingerprint != original.Status.SPDKBindingFingerprint {
		return fmt.Errorf("device %s changed ownership or binding during SPDK cleanup", original.Name)
	}
	return nil
}

// The caller holds the serial lock. Hold the PCI lock through the last
// observation so two different serials cannot race on a reused slot.
func (p *PartitionManager) withCleanupController(ctx context.Context, part *storage.NVMePartition, target cleanupTarget, action func(context.Context, func() error) error) error {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	id := backendVolumeIdentity(part.Status)
	ref := part.Spec.ClaimRef
	if !recordedAllocation(part) || ref == nil || ref.UID == "" || ref.Name == "" || ref.Namespace == "" ||
		part.Spec.ParentDeviceSerialNumber == "" || !strings.HasSuffix(id.BaseBdev, "n1") || id.VolumeStoreName != "lvs_"+id.BaseBdev {
		return fmt.Errorf("incomplete SPDK cleanup identity, verify the original allocation")
	}
	if err := (allocation{part: part}).validateOwner(); err != nil {
		return err
	}
	var device storage.NVMeDevice
	if err := p.reader().Get(ctx, client.ObjectKey{Name: strings.TrimSuffix(id.BaseBdev, "n1")}, &device); err != nil {
		return fmt.Errorf("resolve original device for %s: %w", id.BaseBdev, err)
	}
	if device.UID == "" || device.Status.ActiveBackend != spdkTargetBackend || !claimReferencesEqual(device.Status.ClaimRef, ref) ||
		device.Spec.SerialNumber != part.Spec.ParentDeviceSerialNumber || device.Spec.NodeName != p.NodeName || !device.DeletionTimestamp.IsZero() {
		return fmt.Errorf("cannot verify original SPDK device %s and claim %s", device.Name, ref.UID)
	}
	unlock := lockController("pci/" + device.Spec.PCIAddress)
	defer unlock()
	probe := localControllerProbe()
	probe.scan = func(policy discoveryPolicy) ([]HardwareNVMe, error) {
		return scanControllersContext(ctx, policy)
	}
	if p.probe != nil {
		probe = *p.probe
	}
	probe.verified = &p.verifiedBindings
	probe.cleanup = true
	c := cleanupController{p: p, part: part, device: &device, probe: probe}
	binding := plugins.DeviceBinding{Name: device.Name, PCIAddress: device.Spec.PCIAddress, Userspace: true, Recheck: func() error { return c.check(ctx, false) }}
	if err := binding.Recheck(); err != nil {
		return err
	}
	if err := target.OpenForCleanup(ctx, binding, part.Spec.TargetOptions, id); err != nil {
		return err
	}
	confirm := func() error { return c.check(ctx, true) }
	if err := confirm(); err != nil {
		return err
	}
	return action(ctx, confirm)
}

func (p *PartitionManager) deleteSPDKAllocation(ctx context.Context, partition *storage.NVMePartition, resolved resolvedPartitionPlugins, target cleanupTarget, nqn string) error {
	id := backendVolumeIdentity(partition.Status)
	if resolved.volumeManagerName != "spdk-lvol" {
		return fmt.Errorf("SPDK cleanup requires the original lvol manager")
	}
	backend := resolved.targetBackend
	if spdk, ok := backend.(*plugins.SPDKBackend); ok {
		backend = spdk.ForAllocation(id, partition.Status.PortalIP, partition.Status.PortalPort, "")
	}
	return p.withCleanupController(ctx, partition, target, func(ctx context.Context, confirm func() error) error {
		if err := backend.UnexportVolume(ctx, nqn); err != nil {
			return err
		}
		if err := confirm(); err != nil {
			return err
		}
		if err := resolved.volumeManager.DeleteVolume(ctx, id.BaseBdev, id.BaseBdev, id.VolumeName, id); err != nil {
			return err
		}
		if err := target.VerifyCleanup(ctx, id); err != nil {
			return err
		}
		return confirm()
	})
}
