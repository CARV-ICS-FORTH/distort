package agent

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"

	"k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"

	storagev1alpha1 "distort/api/v1alpha1"
	"distort/internal/agent/plugins"
)

const postflightFailure = "DevicePostflightFailed"
const nvmeDriver = "nvme"
const vfioDriver = "vfio-pci"

// Physical mutation and teardown for the same serial must never overlap.
// The serial stays stable while the Linux controller name and driver change.
var controllerLocks sync.Map

func lockController(serial string) func() {
	value, _ := controllerLocks.LoadOrStore(serial, &sync.Mutex{})
	lock := value.(*sync.Mutex)
	lock.Lock()
	return lock.Unlock
}

func (p *PartitionManager) reader() client.Reader {
	if p.APIReader != nil {
		return p.APIReader
	}
	return p.Client
}

func controllerQuarantined(part *storagev1alpha1.NVMePartition) bool {
	cond := meta.FindStatusCondition(part.Status.Conditions, partitionProvisioningCondition)
	return cond != nil && cond.Reason == "Terminal"+postflightFailure
}

type controllerOwners struct {
	exports map[string]string
	labels  map[string]bool
}

// An existing target is a permitted user only on its recorded backend,
// for this exact claim. Include pending and terminating assignments.
func (p *PartitionManager) controllerUsers(ctx context.Context, device *storagev1alpha1.NVMeDevice, backend string) (*controllerOwners, error) {
	var partitions storagev1alpha1.NVMePartitionList
	if err := p.reader().List(ctx, &partitions); err != nil {
		return nil, err
	}
	owned := &controllerOwners{exports: map[string]string{}, labels: map[string]bool{}}
	for i := range partitions.Items {
		part := &partitions.Items[i]
		if part.Spec.ParentDeviceSerialNumber != device.Spec.SerialNumber {
			continue
		}
		target := part.Spec.TargetBackend
		if target == "" {
			target = spdkTargetBackend
		}
		if part.Spec.NodeName != p.NodeName || !claimReferencesEqual(part.Spec.ClaimRef, device.Status.ClaimRef) || target != backend {
			return nil, fmt.Errorf("conflicting assignment %s on controller %s", client.ObjectKeyFromObject(part), device.Name)
		}
		if controllerQuarantined(part) {
			return nil, fmt.Errorf("controller quarantined by partition %s", client.ObjectKeyFromObject(part))
		}
		if target != spdkTargetBackend && part.Status.ExternalID != "" {
			owned.labels[part.Status.ExternalID] = true
		}
		if part.Status.BackendVolumeID != "" {
			owned.exports[part.Status.BackendVolumeID] = part.Status.NQN
		}
	}
	return owned, nil
}

// Retain the last verified SPDK identity only for the lifetime of this
// agent and this sysfs driver link. A PCI address alone is never sufficient
// evidence after hotplug, a driver change or an agent restart.
type verifiedBinding struct {
	hardware            HardwareNVMe
	driver              string
	deviceUID, claimUID string
	link                os.FileInfo
}

type controllerProbe struct {
	verified   *sync.Map
	cleanup    bool
	driverLink func(string) (os.FileInfo, error)
	scan       func(discoveryPolicy) ([]HardwareNVMe, error)
	driver     func(string) (string, error)
	usage      hostUsage
}

func localControllerProbe() controllerProbe {
	return controllerProbe{scan: scanControllers, usage: localHostUsage(), driverLink: func(pci string) (os.FileInfo, error) {
		return os.Lstat(filepath.Join("/sys/bus/pci/devices", pci, "driver"))
	}, driver: func(pci string) (string, error) {
		path, err := os.Readlink(filepath.Join("/sys/bus/pci/devices", pci, "driver"))
		if err != nil {
			return "", err
		}
		return filepath.Base(path), nil
	}}
}

// A controller can be reopened after both processes exit only if the
// original userspace driver link survived on this boot. The hash is a
// continuity check, never a substitute for live postflight and store checks.
func (probe controllerProbe) bindingFingerprint(device *storagev1alpha1.NVMeDevice, driver string, link os.FileInfo) (string, error) {
	boot, err := readAttribute(filepath.Join(probe.usage.proc, "sys/kernel/random/boot_id"))
	if err != nil || boot == "" {
		return "", fmt.Errorf("cannot verify boot identity for SPDK controller: %v", err)
	}
	stat, ok := link.Sys().(*syscall.Stat_t)
	if !ok || stat.Ino == 0 || link.Mode()&os.ModeSymlink == 0 || device.Status.ClaimRef == nil {
		return "", fmt.Errorf("missing SPDK driver link or claim identity")
	}
	evidence := fmt.Sprintf("%q %q %q %q %q %q %q %d %d %d %d", boot, device.UID, device.Status.ClaimRef.UID,
		device.Spec.NodeName, device.Spec.PCIAddress, device.Spec.SerialNumber, driver, device.Spec.TotalCapacity.Value(),
		stat.Dev, stat.Ino, link.ModTime().UnixNano())
	return fmt.Sprintf("%x", sha256.Sum256([]byte(evidence))), nil
}

func (probe controllerProbe) previousBinding(device *storagev1alpha1.NVMeDevice, driver string) (HardwareNVMe, bool) {
	pci := device.Spec.PCIAddress
	if probe.verified == nil || device.Status.ClaimRef == nil {
		return HardwareNVMe{}, false
	}
	value, ok := probe.verified.Load(pci)
	if !ok {
		return HardwareNVMe{}, false
	}
	last := value.(verifiedBinding)
	link, err := probe.driverLink(pci)
	if err != nil || !os.SameFile(last.link, link) || !last.link.ModTime().Equal(link.ModTime()) ||
		driver != last.driver || last.deviceUID != string(device.UID) || last.claimUID != string(device.Status.ClaimRef.UID) ||
		last.hardware.SerialNumber != device.Spec.SerialNumber || last.hardware.TotalBytes != device.Spec.TotalCapacity.Value() {
		return HardwareNVMe{}, false
	}
	return last.hardware, true
}

func (probe controllerProbe) inspect(device *storagev1alpha1.NVMeDevice, partition *storagev1alpha1.NVMePartition, backend string, owned *controllerOwners, post bool) (HardwareNVMe, error) {
	policy, err := currentDiscoveryPolicy()
	if err != nil {
		return HardwareNVMe{}, err
	}
	pci := device.Spec.PCIAddress
	if !pciAddressPattern.MatchString(pci) || !policy.permits(pci) {
		return HardwareNVMe{}, fmt.Errorf("PCI address %q is invalid or excluded", pci)
	}
	// The unsafe discovery override must never authorize a driver change.
	policy.unsafeMountInspection = false
	policy.provisioningPCI = pci
	var before os.FileInfo
	if post && backend == spdkTargetBackend && probe.driverLink != nil {
		before, err = probe.driverLink(pci)
		if err != nil {
			return HardwareNVMe{}, err
		}
	}
	devices, err := probe.scan(policy)
	if err != nil {
		return HardwareNVMe{}, fmt.Errorf("incomplete NVMe inventory: %w", err)
	}
	driver, err := probe.driver(pci)
	if err != nil {
		return HardwareNVMe{}, fmt.Errorf("inspect PCI driver %s: %w", pci, err)
	}
	var match HardwareNVMe
	for _, d := range devices {
		if d.SerialNumber != device.Spec.SerialNumber && d.PCIAddress != pci {
			continue
		}
		if d.PCIAddress != pci || d.SerialNumber != device.Spec.SerialNumber || match.Name != "" {
			return HardwareNVMe{}, fmt.Errorf("ambiguous or mismatched controller for PCI %s serial %q", pci, device.Spec.SerialNumber)
		}
		match = d
	}
	if match.Name == "" {
		return probe.reopenBinding(device, partition, driver, backend, post)
	}
	if err := probe.validateBinding(match, device, driver, backend, owned, post); err != nil {
		return HardwareNVMe{}, err
	}
	if match.SPDK && post && probe.verified != nil && device.Status.ClaimRef != nil {
		link, err := probe.driverLink(pci)
		if err != nil {
			return HardwareNVMe{}, fmt.Errorf("read SPDK driver link: %w", err)
		}
		if before == nil || !os.SameFile(before, link) || !before.ModTime().Equal(link.ModTime()) {
			return HardwareNVMe{}, fmt.Errorf("SPDK driver link changed during inspection")
		}
		probe.verified.Store(pci, verifiedBinding{hardware: match, driver: driver, deviceUID: string(device.UID), claimUID: string(device.Status.ClaimRef.UID), link: link})
	}
	return match, nil
}

func (probe controllerProbe) reopenBinding(device *storagev1alpha1.NVMeDevice, partition *storagev1alpha1.NVMePartition, driver, backend string, post bool) (HardwareNVMe, error) {
	pci := device.Spec.PCIAddress
	// No setup/reset is allowed here. An established SPDK allocation may
	// re-open its own userspace PCI function after nvmf_tgt lost its inventory.
	// The live RPC identity must then pass postflight before storage operations.
	if !post && backend == spdkTargetBackend && device.Status.ActiveBackend == backend &&
		partition.Status.BackendVolumeID != "" && partition.Status.SPDKBaseBdev == device.Name+"n1" &&
		userspaceDriver(driver) {
		if prior, ok := probe.previousBinding(device, driver); ok {
			return prior, nil
		}
		if probe.cleanup && device.Status.SPDKBindingFingerprint != "" {
			link, err := probe.driverLink(pci)
			if err != nil {
				return HardwareNVMe{}, err
			}
			fingerprint, err := probe.bindingFingerprint(device, driver, link)
			if err != nil {
				return HardwareNVMe{}, err
			}
			if fingerprint == device.Status.SPDKBindingFingerprint {
				return HardwareNVMe{SPDK: true, Name: partition.Status.SPDKBaseBdev, PCIAddress: pci,
					SerialNumber: device.Spec.SerialNumber, TotalBytes: device.Spec.TotalCapacity.Value()}, nil
			}
			return HardwareNVMe{}, fmt.Errorf("SPDK binding changed on %s, independently verify the original controller", pci)
		}
	}
	return HardwareNVMe{}, fmt.Errorf("controller %s serial %q absent from usable namespace 1 inventory", pci, device.Spec.SerialNumber)
}

func userspaceDriver(driver string) bool {
	return driver == vfioDriver || driver == "uio_pci_generic" || driver == "igb_uio"
}

func (probe controllerProbe) validateBinding(d HardwareNVMe, device *storagev1alpha1.NVMeDevice, driver, backend string, owned *controllerOwners, post bool) error {
	if err := validateHardwareNVMe(d); err != nil {
		return err
	}
	if d.TotalBytes != device.Spec.TotalCapacity.Value() {
		return fmt.Errorf("capacity changed on %s", d.PCIAddress)
	}
	if d.SPDK {
		if backend != spdkTargetBackend || !userspaceDriver(driver) || d.Name != device.Name+"n1" {
			return fmt.Errorf("unexpected SPDK binding %s on %s (%s)", d.Name, d.PCIAddress, driver)
		}
		return nil
	}
	if driver != nvmeDriver || (post && backend == spdkTargetBackend) {
		return fmt.Errorf("unexpected kernel binding %s on %s (%s)", d.Name, d.PCIAddress, driver)
	}
	if backend == spdkTargetBackend && owned != nil && len(owned.exports) > 0 {
		return fmt.Errorf("refusing to rebind an allocated controller %s", d.PCIAddress)
	}
	if !strings.HasPrefix(d.Name, nvmeDriver) {
		return fmt.Errorf("unexpected controller %q", d.Name)
	}
	return probe.usage.check(d.Name, owned)
}

// Re-read all Kubernetes authorization inputs around local inspection. A
// changed device incarnation, generation or backend invalidates the attempt.
func (p *PartitionManager) revalidateDevice(ctx context.Context, partition *storagev1alpha1.NVMePartition, device *storagev1alpha1.NVMeDevice, backend string) (*storagev1alpha1.NVMeDevice, error) {
	current, err := p.verifyProvisioningAuthorization(ctx, partition)
	if err != nil {
		return nil, err
	}
	if (device.Status.ActiveBackend != "" && current.Status.ActiveBackend != device.Status.ActiveBackend) ||
		current.Name != device.Name || current.UID != device.UID || current.Generation != device.Generation ||
		current.Spec.PCIAddress != device.Spec.PCIAddress || current.Spec.TotalCapacity.Cmp(device.Spec.TotalCapacity) != 0 ||
		(current.Status.ActiveBackend != "" && current.Status.ActiveBackend != backend) {
		return nil, fmt.Errorf("NVMeDevice %s identity or backend changed during provisioning", device.Name)
	}
	return current, nil
}

func (p *PartitionManager) checkController(ctx context.Context, part *storagev1alpha1.NVMePartition, device *storagev1alpha1.NVMeDevice, backend string, post bool) (HardwareNVMe, error) {
	owned, err := p.controllerUsers(ctx, device, backend)
	if err != nil {
		return HardwareNVMe{}, err
	}
	probe := localControllerProbe()
	if p.probe != nil {
		probe = *p.probe
	}
	probe.verified = &p.verifiedBindings
	d, err := probe.inspect(device, part, backend, owned, post)
	if err != nil {
		return HardwareNVMe{}, err
	}
	_, err = p.revalidateDevice(ctx, part, device, backend)
	return d, err
}

// Keep API write failures separate from physical postflight failures. A
// status conflict should retry, never quarantine a verified controller.
func (p *PartitionManager) recordBackend(ctx context.Context, device *storagev1alpha1.NVMeDevice, backend string, observed HardwareNVMe) error {
	fingerprint := device.Status.SPDKBindingFingerprint
	if observed.SPDK {
		value, ok := p.verifiedBindings.Load(observed.PCIAddress)
		if !ok {
			return fmt.Errorf("missing live SPDK driver verification")
		}
		binding := value.(verifiedBinding)
		if binding.hardware != observed || binding.deviceUID != string(device.UID) || device.Status.ClaimRef == nil || binding.claimUID != string(device.Status.ClaimRef.UID) {
			return fmt.Errorf("SPDK controller changed before recording binding")
		}
		probe := localControllerProbe()
		if p.probe != nil {
			probe = *p.probe
		}
		var err error
		fingerprint, err = probe.bindingFingerprint(device, binding.driver, binding.link)
		if err != nil {
			return err
		}
	}
	if device.Status.ActiveBackend == backend && device.Status.SPDKBindingFingerprint == fingerprint {
		return nil
	}
	base := device.DeepCopy()
	device.Status.ActiveBackend = backend
	device.Status.SPDKBindingFingerprint = fingerprint
	if err := p.Status().Patch(ctx, device, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
		return err
	}
	if device.Status.ActiveBackend != backend || device.Status.SPDKBindingFingerprint != fingerprint {
		return fmt.Errorf("backend identity was not persisted, verify the NVMeDevice CRD")
	}
	return nil
}

func (p *PartitionManager) prepareController(ctx context.Context, part *storagev1alpha1.NVMePartition, device *storagev1alpha1.NVMeDevice, resolved resolvedPartitionPlugins) (HardwareNVMe, string, error) {
	backend := resolved.targetBackendName
	before, err := p.checkController(ctx, part, device, backend, false)
	if err != nil {
		return HardwareNVMe{}, "DevicePreflightFailed", err
	}
	// Recovery must never rebind a kernel controller to SPDK. Reopening an
	// unchanged, previously verified userspace function is still permitted.
	if part.Status.AllocationPhase != allocationPlanned && backend == spdkTargetBackend && !before.SPDK {
		return HardwareNVMe{}, "DevicePreflightFailed", fmt.Errorf("refusing a driver transition during recovery")
	}
	binding := plugins.DeviceBinding{Name: device.Name, PCIAddress: device.Spec.PCIAddress, Userspace: before.SPDK, Recheck: func() error {
		now, err := p.checkController(ctx, part, device, backend, false)
		if err != nil {
			return err
		}
		if now != before {
			return fmt.Errorf("controller changed before driver setup")
		}
		return nil
	}}
	if err := resolved.targetBackend.SetupDevice(ctx, binding, part.Spec.TargetOptions); err != nil {
		if errors.Is(err, plugins.ErrBindingUncertain) {
			return HardwareNVMe{}, postflightFailure, err
		}
		return HardwareNVMe{}, "DeviceSetupFailed", err
	}
	after, err := p.checkController(ctx, part, device, backend, true)
	if err != nil {
		return HardwareNVMe{}, postflightFailure, err
	}
	if !after.SPDK && after.Name != before.Name {
		return HardwareNVMe{}, postflightFailure, fmt.Errorf("kernel controller name changed from %s to %s", before.Name, after.Name)
	}
	return after, "", nil
}

// Status writes and storage setup may take time. Resolve the physical path
// again at each write boundary rather than trusting a previous path string.
func (p *PartitionManager) confirmStorageDevice(ctx context.Context, part *storagev1alpha1.NVMePartition, device *storagev1alpha1.NVMeDevice, expected HardwareNVMe) error {
	current, err := p.checkController(ctx, part, device, device.Status.ActiveBackend, true)
	if err != nil {
		return err
	}
	if current != expected {
		return fmt.Errorf("physical device changed after driver setup")
	}
	return nil
}
