package agent

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	storagev1alpha1 "distort/api/v1alpha1"
	"distort/internal/rdmahealth"
)

// Reporter handles hardware discovery and submitting RDMAStorageNode + NVMeDevice CRs.
type Reporter struct {
	client.Client
	APIReader       client.Reader
	NodeName        string
	Interval        time.Duration
	discoverDevices func() ([]HardwareNVMe, error)
	discoverRDMA    func() (RDMAEndpoint, error)
}

const (
	publicationFailedReason       = "NVMePublicationFailed"
	hardwareAvailableCondition    = "HardwareAvailable"
	kernelDiscoveryReadyCondition = "KernelNVMeDiscoveryReady"
	spdkDiscoveryReadyCondition   = "SPDKNVMeDiscoveryReady"
)

func deviceObjectName(nodeName, serialNumber string) (string, error) {
	if strings.TrimSpace(nodeName) == "" {
		return "", errors.New("node name is empty")
	}
	if strings.TrimSpace(serialNumber) == "" {
		return "", errors.New("serial number is empty")
	}
	var prefix strings.Builder
	lastSeparator := false
	for _, char := range strings.ToLower(nodeName) {
		valid := char >= 'a' && char <= 'z' || char >= '0' && char <= '9'
		if valid {
			prefix.WriteRune(char)
			lastSeparator = false
		} else if !lastSeparator {
			prefix.WriteByte('-')
			lastSeparator = true
		}
		if prefix.Len() >= 40 {
			break
		}
	}
	readable := strings.Trim(prefix.String(), "-")
	if readable == "" {
		readable = "nvme"
	}
	digest := sha256.Sum256([]byte(nodeName + "\x00" + serialNumber))
	return fmt.Sprintf("%s-%x", readable, digest[:16]), nil
}

func (r *Reporter) discoverNVMe() ([]HardwareNVMe, error) {
	if r.discoverDevices != nil {
		devices, err := r.discoverDevices()
		inv := newControllerInventory()
		for _, d := range devices {
			inv.observe(d)
		}
		safe, collision := inv.unique(devices)
		return safe, errors.Join(err, collision)
	}
	return DiscoverNVMe()
}

func (r *Reporter) discoverRDMAEndpoint() (RDMAEndpoint, error) {
	if r.discoverRDMA != nil {
		return r.discoverRDMA()
	}
	return DiscoverRDMAEndpoint()
}

// Start runs the periodic discovery reporting loop.
func (r *Reporter) Start(ctx context.Context) error {
	logger := log.FromContext(ctx).WithName("hardware-reporter")
	ticker := time.NewTicker(r.Interval)
	defer ticker.Stop()

	logger.Info("Starting Hardware Reporter", "node", r.NodeName)

	r.report(ctx)

	for {
		select {
		case <-ctx.Done():
			logger.Info("Stopping Hardware Reporter")
			return nil
		case <-ticker.C:
			r.report(ctx)
		}
	}
}

// Keep discovery and publication separate. An API error can make the
// inventory unusable even when both hardware sources are healthy.
type inventoryReport struct {
	totalCapacity, freeCapacity  int64
	discoveryErr, publicationErr error
}

func (inv inventoryReport) err() error {
	return errors.Join(inv.discoveryErr, inv.publicationErr)
}

func (r *Reporter) reader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

func (r *Reporter) report(ctx context.Context) {
	r.reportNode(ctx, r.reportDevices(ctx))
}

func (r *Reporter) reportNode(ctx context.Context, inv inventoryReport) {
	logger := log.FromContext(ctx)
	endpoint, discoveryErr := r.discoverRDMAEndpoint()

	nodeCR := &storagev1alpha1.RDMAStorageNode{}
	err := r.reader().Get(ctx, types.NamespacedName{Name: r.NodeName}, nodeCR)
	exists := err == nil
	if client.IgnoreNotFound(err) != nil {
		logger.Error(err, "Failed to fetch RDMAStorageNode")
		return
	}

	if !exists {
		if discoveryErr != nil {
			logger.Error(discoveryErr, "RDMA endpoint discovery failed; postponing RDMAStorageNode creation", "node", r.NodeName)
			return
		}
		nodeCR.Name = r.NodeName
		nodeCR.Spec.NodeName = r.NodeName
		nodeCR.Spec.RDMAIP = endpoint.IP
		nodeCR.Spec.Transport = endpoint.Transport
		nodeCR.Spec.LinkSpeed = endpoint.LinkSpeed
		if err := r.Create(ctx, nodeCR); err != nil {
			logger.Error(err, "Failed to create RDMAStorageNode")
			return
		}
	} else if discoveryErr == nil && (nodeCR.Spec.NodeName != r.NodeName ||
		nodeCR.Spec.RDMAIP != endpoint.IP || nodeCR.Spec.Transport != endpoint.Transport ||
		nodeCR.Spec.LinkSpeed != endpoint.LinkSpeed) {
		base := nodeCR.DeepCopy()
		nodeCR.Spec.NodeName = r.NodeName
		nodeCR.Spec.RDMAIP = endpoint.IP
		nodeCR.Spec.Transport = endpoint.Transport
		nodeCR.Spec.LinkSpeed = endpoint.LinkSpeed
		if err := r.Patch(ctx, nodeCR, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
			logger.Error(err, "Failed to update RDMAStorageNode Spec")
			return
		}
	}

	base := nodeCR.DeepCopy()
	var partitions storagev1alpha1.NVMePartitionList
	if err := r.reader().List(ctx, &partitions); err != nil {
		inv.publicationErr = errors.Join(inv.publicationErr, fmt.Errorf("list NVMePartitions for export count: %w", err))
	} else {
		nodeCR.Status.ActiveExports = 0
		for i := range partitions.Items {
			part := &partitions.Items[i]
			if part.Spec.NodeName == r.NodeName && part.Status.State == storagev1alpha1.NVMePartitionStateExported &&
				part.DeletionTimestamp.IsZero() {
				nodeCR.Status.ActiveExports++
			}
		}
	}
	// Partial totals would make an API failure look like lost capacity.
	if inv.err() == nil {
		nodeCR.Status.TotalCapacity = *resource.NewQuantity(inv.totalCapacity, resource.BinarySI)
		nodeCR.Status.FreeCapacity = *resource.NewQuantity(inv.freeCapacity, resource.BinarySI)
	} else if inv.publicationErr != nil {
		logger.Error(inv.publicationErr, "Failed to publish complete NVMe inventory", "node", r.NodeName)
	}
	nodeCR.Status.LastHeartbeatTime = metav1.Now()
	condition := metav1.Condition{
		Type: rdmahealth.ReadyCondition, Status: metav1.ConditionTrue, ObservedGeneration: nodeCR.Generation,
		Reason: "RDMAEndpointReady", Message: "An active RDMA interface has a usable non-loopback IP address",
	}
	if discoveryErr != nil {
		condition.Status = metav1.ConditionFalse
		condition.Reason = "RDMAEndpointUnavailable"
		condition.Message = boundedMessage(discoveryErr.Error())
	}
	meta.SetStatusCondition(&nodeCR.Status.Conditions, condition)
	r.setInventoryConditions(nodeCR, inv)
	err = r.Status().Patch(ctx, nodeCR, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
	if err != nil {
		logger.Error(err, "Failed to report RDMAStorageNode")
	}
}

func (r *Reporter) setInventoryConditions(node *storagev1alpha1.RDMAStorageNode, inv inventoryReport) {
	discoveryErr := inv.discoveryErr
	aggregate := metav1.Condition{
		Type: storagev1alpha1.NVMeInventoryReadyCondition, Status: metav1.ConditionTrue,
		ObservedGeneration: node.Generation, Reason: "NVMeDiscoverySucceeded",
		Message: "Kernel and SPDK discovery and inventory publication completed successfully",
	}
	kernel := metav1.Condition{
		Type: kernelDiscoveryReadyCondition, Status: metav1.ConditionTrue,
		ObservedGeneration: node.Generation, Reason: "KernelDiscoverySucceeded",
		Message: "Kernel NVMe discovery completed successfully",
	}
	spdk := metav1.Condition{
		Type: spdkDiscoveryReadyCondition, Status: metav1.ConditionTrue,
		ObservedGeneration: node.Generation, Reason: "SPDKDiscoverySucceeded",
		Message: "SPDK NVMe discovery completed successfully",
	}
	if discoveryErr != nil {
		aggregate.Status = metav1.ConditionFalse
		aggregate.Reason = "NVMeDiscoveryDegraded"
		aggregate.Message = discoveryErr.Error()
		kernel.Status, spdk.Status = metav1.ConditionUnknown, metav1.ConditionUnknown
		kernel.Reason, spdk.Reason = "DiscoveryHealthUnknown", "DiscoveryHealthUnknown"
		kernel.Message, spdk.Message = discoveryErr.Error(), discoveryErr.Error()
		var sourceErr *NVMeDiscoveryError
		if errors.As(discoveryErr, &sourceErr) {
			if sourceErr.Kernel == nil {
				kernel.Status, kernel.Reason = metav1.ConditionTrue, "KernelDiscoverySucceeded"
				kernel.Message = "Kernel NVMe discovery completed successfully"
			} else {
				kernel.Status, kernel.Reason, kernel.Message = metav1.ConditionFalse, "KernelDiscoveryFailed", sourceErr.Kernel.Error()
			}
			if sourceErr.SPDK == nil {
				spdk.Status, spdk.Reason = metav1.ConditionTrue, "SPDKDiscoverySucceeded"
				spdk.Message = "SPDK NVMe discovery completed successfully"
			} else {
				spdk.Status, spdk.Reason, spdk.Message = metav1.ConditionFalse, "SPDKDiscoveryFailed", sourceErr.SPDK.Error()
			}
		}
	}
	if inv.publicationErr != nil {
		aggregate.Status = metav1.ConditionFalse
		aggregate.Reason = publicationFailedReason
		aggregate.Message = errors.Join(inv.publicationErr, discoveryErr).Error()
	}
	// A large inventory can produce many failures. Oversized condition
	// messages would make the API reject the degradation report itself.
	for _, c := range []*metav1.Condition{&aggregate, &kernel, &spdk} {
		c.Message = boundedMessage(c.Message)
		meta.SetStatusCondition(&node.Status.Conditions, *c)
	}
}

func boundedMessage(message string) string {
	const limit = 4096
	if len(message) <= limit {
		return message
	}
	return strings.ToValidUTF8(message[:limit-3], "") + "..."
}

func (r *Reporter) reportDevices(ctx context.Context) inventoryReport {
	logger := log.FromContext(ctx)
	devices, discoveryErr := r.discoverNVMe()
	inv := inventoryReport{discoveryErr: discoveryErr}

	seen := make(map[string]struct{}, len(devices))
	for _, d := range devices {
		if err := validateHardwareNVMe(d); err != nil {
			inv.discoveryErr = errors.Join(inv.discoveryErr, fmt.Errorf("validate discovered NVMe device %q: %w", d.Name, err))
			continue
		}
		name, err := deviceObjectName(r.NodeName, d.SerialNumber)
		if err != nil {
			inv.discoveryErr = errors.Join(inv.discoveryErr, err)
			continue
		}
		seen[name] = struct{}{}
		dev, err := r.publishDevice(ctx, name, d)
		if err != nil {
			inv.publicationErr = errors.Join(inv.publicationErr, fmt.Errorf("publish NVMeDevice %s: %w", name, err))
			continue
		}
		if dev.Status.State == storagev1alpha1.NVMeDeviceStateClaimed {
			inv.totalCapacity += d.TotalBytes
			inv.freeCapacity += dev.Status.FreeCapacity.Value()
		}
	}

	if inv.discoveryErr != nil {
		logger.Error(inv.discoveryErr, "NVMe inventory discovery is degraded")
	}
	// Do not infer absence from an incomplete scan or a failed publication.
	// Positive evidence of an identity collision still quarantines that device.
	var collisions *ambiguousInventory
	if inv.err() != nil && !errors.As(inv.discoveryErr, &collisions) {
		return inv
	}
	var reported storagev1alpha1.NVMeDeviceList
	if err := r.reader().List(ctx, &reported); err != nil {
		inv.publicationErr = errors.Join(inv.publicationErr, fmt.Errorf("list NVMeDevices: %w", err))
		return inv
	}
	for i := range reported.Items {
		dev := &reported.Items[i]
		if dev.Spec.NodeName != r.NodeName {
			continue
		}
		if _, ok := seen[dev.Name]; ok {
			continue
		}
		reason, message := "DeviceNotDiscovered", "The reporting agent no longer discovers the NVMe device"
		if collisions != nil {
			if collisions.inventory.serials[dev.Spec.SerialNumber] < 2 && collisions.inventory.addresses[strings.ToLower(dev.Spec.PCIAddress)] < 2 {
				continue
			}
			reason, message = "AmbiguousDevice", "Multiple controllers share a reported serial number or PCI address"
		}
		base := dev.DeepCopy()
		dev.Status.State = storagev1alpha1.NVMeDeviceStateUnavailable
		meta.SetStatusCondition(&dev.Status.Conditions, metav1.Condition{
			Type: hardwareAvailableCondition, Status: metav1.ConditionFalse,
			ObservedGeneration: dev.Generation, Reason: reason, Message: message,
		})
		if err := r.Status().Patch(ctx, dev, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
			inv.publicationErr = errors.Join(inv.publicationErr, fmt.Errorf("mark NVMeDevice %s unavailable: %w", dev.Name, err))
		}
	}

	return inv
}

// Publish the spec and status against the exact versions observed. A retry
// after a lost initial status write must preserve any intervening claim.
func (r *Reporter) publishDevice(ctx context.Context, name string, d HardwareNVMe) (*storagev1alpha1.NVMeDevice, error) {
	spec := storagev1alpha1.NVMeDeviceSpec{
		NodeName: r.NodeName, PCIAddress: strings.ToLower(strings.TrimSpace(d.PCIAddress)),
		SerialNumber: d.SerialNumber, Model: d.Model, NUMANode: d.NUMANode,
		TotalCapacity: *resource.NewQuantity(d.TotalBytes, resource.BinarySI),
	}
	dev := &storagev1alpha1.NVMeDevice{}
	err := r.reader().Get(ctx, client.ObjectKey{Name: name}, dev)
	switch {
	case client.IgnoreNotFound(err) != nil:
		return nil, fmt.Errorf("read device: %w", err)
	case err != nil:
		dev.Name, dev.Spec = name, spec
		if err := r.Create(ctx, dev); err != nil {
			return nil, fmt.Errorf("create device: %w", err)
		}
		log.FromContext(ctx).Info("Discovered new NVMe device", "device", name, "serial", d.SerialNumber)
	default:
		if dev.Spec.NodeName != r.NodeName || dev.Spec.SerialNumber != d.SerialNumber || !dev.DeletionTimestamp.IsZero() {
			return nil, fmt.Errorf("conflicting or terminating NVMeDevice")
		}
		base := dev.DeepCopy()
		dev.Spec = spec
		if err := r.Patch(ctx, dev, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
			return nil, fmt.Errorf("refresh spec: %w", err)
		}
	}

	base := dev.DeepCopy()
	status := &dev.Status
	if status.State == "" || status.State == storagev1alpha1.NVMeDeviceStateUnavailable {
		status.State = storagev1alpha1.NVMeDeviceStateAvailable
		if status.ClaimRef != nil {
			status.State = storagev1alpha1.NVMeDeviceStateClaimed
		}
	}
	if status.State == storagev1alpha1.NVMeDeviceStateAvailable && status.ClaimRef == nil &&
		len(status.Reservations) == 0 && status.ActiveBackend == "" && status.SPDKBindingFingerprint == "" &&
		meta.FindStatusCondition(status.Conditions, hardwareAvailableCondition) == nil && status.FreeCapacity.IsZero() {
		status.FreeCapacity = dev.Spec.TotalCapacity.DeepCopy()
	}
	meta.SetStatusCondition(&status.Conditions, metav1.Condition{
		Type: hardwareAvailableCondition, Status: metav1.ConditionTrue, ObservedGeneration: dev.Generation,
		Reason: "DeviceDiscovered", Message: "The reporting agent discovered the NVMe device",
	})
	if err := r.Status().Patch(ctx, dev, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
		return nil, fmt.Errorf("publish availability: %w", err)
	}
	return dev, nil
}
