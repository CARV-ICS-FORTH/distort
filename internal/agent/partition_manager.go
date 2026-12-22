package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	storagev1alpha1 "distort/api/v1alpha1"
	"distort/internal/agent/plugins"
	attachmentidentity "distort/internal/attachment"
	"distort/internal/capacity"
	"distort/internal/placementauth"
	"distort/internal/rdmahealth"
	"distort/internal/storageoptions"
	"distort/internal/volumeidentity"
)

const partitionFinalizer = "storage.distort.io/partition-cleanup"

const claimAuthorizationCondition = "ClaimAuthorized"

const placementNotAuthorizedReason = "PlacementNotAuthorized"

const partitionProvisioningCondition = "ProvisioningReady"

const spdkTargetBackend = "spdk"
const kernelTargetBackend = "kernel"

const exportedHealthInterval = 15 * time.Second

const partitionRetryInterval = 5 * time.Second

func partitionHasTerminalFailure(partition *storagev1alpha1.NVMePartition) bool {
	condition := meta.FindStatusCondition(partition.Status.Conditions, partitionProvisioningCondition)
	return condition != nil && condition.Status == metav1.ConditionFalse &&
		condition.ObservedGeneration == partition.Generation && strings.HasPrefix(condition.Reason, "Terminal")
}

func identitiesForPartition(partition *storagev1alpha1.NVMePartition) (externalID, volumeID string) {
	derived, deriveErr := volumeidentity.New(partition.Namespace, partition.Name, partition.UID)
	externalID = partition.Status.ExternalID
	if externalID == "" {
		// Preserve the backend name of volumes exported by an older release.
		if legacyID, ok := volumeidentity.ExternalIDFromNQN(partition.Status.NQN); ok {
			externalID = legacyID
		} else if deriveErr == nil {
			externalID = derived.ExternalID
		} else {
			// Kubernetes always assigns a UID. This fallback only supports unit-test
			// fixtures and safe cleanup of malformed legacy objects.
			externalID = partition.Name
		}
	}
	volumeID = partition.Status.VolumeID
	if volumeID == "" && deriveErr == nil {
		volumeID = derived.VolumeHandle
	}
	return externalID, volumeID
}

// PartitionManager watches for NVMePartitions assigned to this node and acts on them.
type PartitionManager struct {
	client.Client
	NodeName         string
	APIReader        client.Reader
	probe            *controllerProbe
	verifiedBindings sync.Map
	hostLockDir      string
}

func (p *PartitionManager) attachmentForPartition(ctx context.Context, partition *storagev1alpha1.NVMePartition) (*storagev1alpha1.NVMeVolumeAttachment, error) {
	var attachment storagev1alpha1.NVMeVolumeAttachment
	key := types.NamespacedName{Namespace: partition.Namespace, Name: attachmentidentity.Name(partition.UID)}
	if err := p.reader().Get(ctx, key, &attachment); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return &attachment, nil
}

func (p *PartitionManager) setAttachmentCondition(ctx context.Context, expected *storagev1alpha1.NVMeVolumeAttachment,
	conditionStatus metav1.ConditionStatus, reason, message string,
) error {
	var latest storagev1alpha1.NVMeVolumeAttachment
	if err := p.reader().Get(ctx, client.ObjectKeyFromObject(expected), &latest); err != nil {
		return client.IgnoreNotFound(err)
	}
	if latest.UID != expected.UID || latest.ResourceVersion != expected.ResourceVersion || latest.Spec != expected.Spec || !latest.DeletionTimestamp.IsZero() ||
		(conditionStatus == metav1.ConditionTrue && !controllerutil.ContainsFinalizer(&latest, attachmentidentity.Finalizer)) {
		return fmt.Errorf("attachment changed before status update")
	}
	base := latest.DeepCopy()
	if conditionStatus == metav1.ConditionTrue {
		latest.Status.ObservedAttachmentID = expected.Spec.AttachmentID
	} else {
		latest.Status.ObservedAttachmentID = ""
	}
	meta.SetStatusCondition(&latest.Status.Conditions, metav1.Condition{
		Type:               attachmentidentity.AccessReadyCondition,
		Status:             conditionStatus,
		ObservedGeneration: latest.Generation,
		Reason:             reason,
		Message:            message,
	})
	return p.Status().Patch(ctx, &latest, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
}

func validAttachmentRef(part *storagev1alpha1.NVMePartition, a *storagev1alpha1.NVMeVolumeAttachment) bool {
	return a.UID != "" && a.Spec.AttachmentID != "" && a.Spec.VolumeRef.Name == part.Name && a.Spec.VolumeRef.UID == string(part.UID)
}

func authorizedHost(part *storagev1alpha1.NVMePartition, a *storagev1alpha1.NVMeVolumeAttachment) string {
	if a == nil || !a.DeletionTimestamp.IsZero() || !validAttachmentRef(part, a) ||
		a.Spec.HostNQN != attachmentidentity.HostNQN(a.Spec.NodeID) {
		return ""
	}
	fingerprint, present := a.Annotations[attachmentidentity.FingerprintAnnotation]
	// Existing attachments from older CSI controllers already have the
	// fencing finalizer. Pending requests must carry the original fingerprint.
	if present && fingerprint != part.Spec.RequestFingerprint || !present && !controllerutil.ContainsFinalizer(a, attachmentidentity.Finalizer) {
		return ""
	}
	return a.Spec.HostNQN
}

// reserveAccess serializes a new grant against CSI's conditional delete.
// The attachment already exists, so a delete that observed its absence must
// have read an older partition version. Whichever write loses must retry.
func (p *PartitionManager) reserveAccess(ctx context.Context, part *storagev1alpha1.NVMePartition, a *storagev1alpha1.NVMeVolumeAttachment) error {
	var live storagev1alpha1.NVMePartition
	if err := p.reader().Get(ctx, client.ObjectKeyFromObject(part), &live); err != nil {
		return err
	}
	if live.UID != part.UID || live.Generation != part.Generation || !live.DeletionTimestamp.IsZero() ||
		live.Spec.RequestFingerprint != part.Spec.RequestFingerprint || !sameAllocation(live.Status, part.Status) ||
		live.Status.State != storagev1alpha1.NVMePartitionStateExported {
		return fmt.Errorf("partition changed before attachment grant")
	}
	if previous := live.Annotations[attachmentidentity.GrantAnnotation]; previous != "" && previous != string(a.UID) && controllerutil.ContainsFinalizer(a, attachmentidentity.Finalizer) {
		return fmt.Errorf("protected attachment conflicts with partition reservation")
	}
	if err := p.confirmAttachment(ctx, &live, a); err != nil {
		return err
	}
	if err := attachmentidentity.Reserve(ctx, p.Client, &live, a); err != nil {
		return err
	}
	if !controllerutil.ContainsFinalizer(a, attachmentidentity.Finalizer) {
		base := a.DeepCopy()
		controllerutil.AddFinalizer(a, attachmentidentity.Finalizer)
		if err := p.Patch(ctx, a, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
			return err
		}
	}
	if live.Annotations[attachmentidentity.GrantAnnotation] != string(a.UID) ||
		!controllerutil.ContainsFinalizer(a, attachmentidentity.Finalizer) || authorizedHost(&live, a) == "" {
		return fmt.Errorf("attachment grant was not persisted")
	}
	*part = live
	return nil
}

// Re-read both objects around provider mutations. In particular a successful
// RPC for an older revision cannot release a finalizer or publish readiness.
func (p *PartitionManager) confirmAttachment(ctx context.Context, part *storagev1alpha1.NVMePartition, a *storagev1alpha1.NVMeVolumeAttachment) error {
	current, err := p.attachmentForPartition(ctx, part)
	if err != nil {
		return err
	}
	if current == nil || current.UID != a.UID || current.ResourceVersion != a.ResourceVersion || current.Spec != a.Spec {
		return fmt.Errorf("attachment changed during access reconciliation")
	}
	var confirmed storagev1alpha1.NVMePartition
	if err := p.reader().Get(ctx, client.ObjectKeyFromObject(part), &confirmed); err != nil {
		return err
	}
	if confirmed.UID != part.UID || confirmed.ResourceVersion != part.ResourceVersion {
		return fmt.Errorf("partition changed during access reconciliation")
	}
	return nil
}

// Scope target checks to the durable allocation and the currently authorized
// attachment. A later host grant always re-reads the attachment.
func (p *PartitionManager) exportBackend(ctx context.Context, backend plugins.TargetBackend, part *storagev1alpha1.NVMePartition, ip string, port int) (plugins.TargetBackend, error) {
	spdk, spdkTarget := backend.(*plugins.SPDKBackend)
	kernel, kernelTarget := backend.(*plugins.KernelBackend)
	if !spdkTarget && !kernelTarget {
		return backend, nil
	}
	var host string
	if part.Status.NQN != "" {
		attachment, err := p.attachmentForPartition(ctx, part)
		if err != nil {
			return nil, err
		}
		if attachment != nil && controllerutil.ContainsFinalizer(attachment, attachmentidentity.Finalizer) {
			host = authorizedHost(part, attachment)
		}
	}
	if kernelTarget {
		target := kernel.ForAllocation(backendVolumeIdentity(part.Status), ip, port, host)
		target.ListPortPeers = func(ctx context.Context) (map[string]string, error) {
			return p.kernelPortPeers(ctx, ip, port)
		}
		return target, nil
	}
	return spdk.ForAllocation(backendVolumeIdentity(part.Status), ip, port, host), nil
}

// A kernel listener spans all disks on this node. Resolve sibling links
// from a fresh inventory only when a port mutation needs them.
func (p *PartitionManager) kernelPortPeers(ctx context.Context, ip string, port int) (map[string]string, error) {
	var list storagev1alpha1.NVMePartitionList
	if err := p.reader().List(ctx, &list); err != nil {
		return nil, err
	}
	peers := make(map[string]string)
	for i := range list.Items {
		part := &list.Items[i]
		s := part.Status
		if part.Spec.NodeName != p.NodeName || part.Spec.TargetBackend != kernelTargetBackend ||
			s.PortalIP != ip || s.PortalPort != port || s.NQN == "" ||
			s.AllocationPhase != allocationPublishing || !recordedAllocation(part) ||
			!controllerutil.ContainsFinalizer(part, partitionFinalizer) || !placementauth.IsAuthorized(part) ||
			(allocation{part: part}).validateOwner() != nil {
			continue
		}
		if _, exists := peers[s.NQN]; exists {
			return nil, fmt.Errorf("ambiguous kernel target %s", s.NQN)
		}
		peers[s.NQN] = s.BackendVolumeID
	}
	return peers, nil
}

// A target or storage check can outlast the last complete report. Recheck
// before granting access and again before acknowledging a successful grant.
func (p *PartitionManager) confirmGrant(ctx context.Context, part *storagev1alpha1.NVMePartition, a *storagev1alpha1.NVMeVolumeAttachment) error {
	if err := p.confirmAttachment(ctx, part, a); err != nil {
		return err
	}
	if _, err := p.rdmaEndpoint(ctx, part); err != nil {
		return errors.Join(err, p.unverifiedExport(ctx, part, err))
	}
	return nil
}

func (p *PartitionManager) reconcileAttachmentAccess(ctx context.Context, partition *storagev1alpha1.NVMePartition, backend plugins.TargetBackend) error {
	attachment, err := p.attachmentForPartition(ctx, partition)
	if err != nil {
		return err
	}
	if attachment != nil && !validAttachmentRef(partition, attachment) {
		return fmt.Errorf("attachment does not belong to partition")
	}
	if attachment != nil && !attachment.DeletionTimestamp.IsZero() {
		return p.revokeAttachment(ctx, partition, attachment, backend)
	}
	desiredHost := authorizedHost(partition, attachment)
	if desiredHost != "" {
		if err := p.reserveAccess(ctx, partition, attachment); err != nil {
			return err
		}
		if _, err := p.verifyDeviceOwner(ctx, partition, false); err != nil {
			return err
		}
		if err := p.confirmGrant(ctx, partition, attachment); err != nil {
			return err
		}
	}
	if err := backend.ReconcileHostAccess(ctx, partition.Status.NQN, desiredHost); err != nil {
		if attachment != nil && attachment.DeletionTimestamp.IsZero() {
			_ = p.setAttachmentCondition(ctx, attachment,
				metav1.ConditionFalse, "TargetAccessFailed", err.Error())
		}
		return err
	}
	if attachment == nil {
		return nil
	}
	if desiredHost == "" {
		return p.setAttachmentCondition(ctx, attachment,
			metav1.ConditionFalse, "AttachmentIdentityInvalid", "Attachment volume or host identity does not match the partition")
	}
	if err := p.confirmGrant(ctx, partition, attachment); err != nil {
		return err
	}
	return p.setAttachmentCondition(ctx, attachment,
		metav1.ConditionTrue, "TargetAccessAuthorized", "Provider target exclusively authorizes the attached node host NQN")
}

// A protected attachment must go through verified revocation, even if it
// appeared after the first read. Only an ungranted request may be discarded.
func (p *PartitionManager) removePendingBeforeTeardown(ctx context.Context, partition *storagev1alpha1.NVMePartition) error {
	a, err := p.attachmentForPartition(ctx, partition)
	if err != nil || a == nil {
		return err
	}
	if !validAttachmentRef(partition, a) || controllerutil.ContainsFinalizer(a, attachmentidentity.Finalizer) {
		return fmt.Errorf("attachment changed before teardown")
	}
	if !a.DeletionTimestamp.IsZero() {
		return nil
	}
	if _, pending := a.Annotations[attachmentidentity.FingerprintAnnotation]; !pending || a.Status.ObservedAttachmentID != "" {
		return fmt.Errorf("cannot verify pending attachment %s", a.Name)
	}
	if err := p.Delete(ctx, a, client.Preconditions{UID: &a.UID, ResourceVersion: &a.ResourceVersion}); err != nil {
		return client.IgnoreNotFound(err)
	}
	current, err := p.attachmentForPartition(ctx, partition)
	if err != nil || current == nil {
		return err
	}
	if current.UID != a.UID || current.Spec != a.Spec || current.DeletionTimestamp.IsZero() || controllerutil.ContainsFinalizer(current, attachmentidentity.Finalizer) {
		return fmt.Errorf("attachment changed during teardown")
	}
	return nil
}

func (p *PartitionManager) updatePartitionStatus(ctx context.Context, original *storagev1alpha1.NVMePartition, updateFn func(status *storagev1alpha1.NVMePartitionStatus)) error {
	var latest storagev1alpha1.NVMePartition
	if err := p.reader().Get(ctx, client.ObjectKeyFromObject(original), &latest); err != nil {
		return err
	}
	if latest.UID != original.UID || latest.Generation != original.Generation || !latest.DeletionTimestamp.IsZero() {
		return fmt.Errorf("partition %s changed before status update", original.Name)
	}
	if !sameAllocation(latest.Status, original.Status) {
		return fmt.Errorf("partition %s allocation changed before status update", original.Name)
	}
	base := latest.DeepCopy()
	updateFn(&latest.Status)
	expected := latest.Status
	if err := p.Status().Patch(ctx, &latest, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
		return err
	}
	// Old CRDs may silently prune fields. Never mutate storage unless the
	// server returned the exact phase and identifiers requested.
	if !sameAllocation(expected, latest.Status) {
		return fmt.Errorf("allocation status was not persisted, verify installed CRDs")
	}
	*original = latest
	return nil
}

func (p *PartitionManager) rdmaEndpoint(ctx context.Context, part *storagev1alpha1.NVMePartition) (string, error) {
	var node storagev1alpha1.RDMAStorageNode
	if err := p.reader().Get(ctx, types.NamespacedName{Name: p.NodeName}, &node); err != nil {
		return "", fmt.Errorf("resolve RDMAStorageNode %s: %w", p.NodeName, err)
	}
	if err := rdmahealth.ValidateProvider(&node, p.NodeName, time.Now()); err != nil {
		return "", err
	}
	// A retry after a storage or export error can re-enter provisioning.
	// Keep the same endpoint even when the state is no longer Exported.
	if previous := part.Status.PortalIP; previous != "" && node.Spec.RDMAIP != previous {
		return "", fmt.Errorf("provider portal changed from %s to %s", previous, node.Spec.RDMAIP)
	}
	return node.Spec.RDMAIP, nil
}

func claimReferencesEqual(a, b *storagev1alpha1.NVMeDeviceClaimReference) bool {
	return a != nil && b != nil &&
		a.Namespace == b.Namespace && a.Name == b.Name && a.UID == b.UID
}

func (p *PartitionManager) verifyProvisioningAuthorization(ctx context.Context, partition *storagev1alpha1.NVMePartition) (*storagev1alpha1.NVMeDevice, error) {
	var current storagev1alpha1.NVMePartition
	if err := p.reader().Get(ctx, client.ObjectKeyFromObject(partition), &current); err != nil {
		return nil, err
	}
	if current.UID == "" || current.UID != partition.UID || current.Generation != partition.Generation || !current.DeletionTimestamp.IsZero() || current.Spec.NodeName != p.NodeName {
		return nil, fmt.Errorf("NVMePartition %s changed or is terminating", partition.Name)
	}
	if !sameAllocation(current.Status, partition.Status) {
		return nil, fmt.Errorf("allocation identity changed during reconciliation")
	}
	partition = &current
	recoveringExistingAllocation := recordedAllocation(partition) &&
		(partition.Status.AllocationPhase == "" || partition.Status.AllocationPhase == allocationPublishing)
	if (!recoveringExistingAllocation || partition.Status.PlacementFingerprint != "") && !placementauth.IsAuthorized(partition) {
		return nil, fmt.Errorf("NVMePartition %s placement was not authorized by the management controller", partition.Name)
	}
	claimRef := partition.Spec.ClaimRef
	if claimRef == nil || claimRef.Namespace == "" || claimRef.Name == "" || claimRef.UID == "" {
		return nil, fmt.Errorf("NVMePartition %s has no complete owning claim reference", partition.Name)
	}
	if partition.Spec.ParentDeviceSerialNumber == "" {
		return nil, fmt.Errorf("NVMePartition %s is missing ParentDeviceSerialNumber", partition.Name)
	}

	return p.verifyDeviceOwner(ctx, partition, recoveringExistingAllocation)
}

func (p *PartitionManager) verifyDeviceOwner(ctx context.Context, partition *storagev1alpha1.NVMePartition, recoveringExistingAllocation bool) (*storagev1alpha1.NVMeDevice, error) {
	claimRef := partition.Spec.ClaimRef
	if claimRef == nil || claimRef.UID == "" {
		return nil, fmt.Errorf("missing claim identity for %s", partition.Name)
	}
	var claim storagev1alpha1.NVMeDeviceClaim
	claimKey := types.NamespacedName{Namespace: claimRef.Namespace, Name: claimRef.Name}
	if err := p.reader().Get(ctx, claimKey, &claim); err != nil {
		return nil, fmt.Errorf("resolve owning NVMeDeviceClaim %s: %w", claimKey, err)
	}
	if claim.UID != claimRef.UID {
		return nil, fmt.Errorf("NVMeDeviceClaim %s UID does not match the allocation", claimKey)
	}
	if !claim.DeletionTimestamp.IsZero() {
		return nil, fmt.Errorf("NVMeDeviceClaim %s is being deleted", claimKey)
	}
	if claim.Status.MatchedDevice == "" || claim.Status.NodeName != partition.Spec.NodeName ||
		claim.Spec.SerialNumber != partition.Spec.ParentDeviceSerialNumber {
		return nil, fmt.Errorf("NVMeDeviceClaim %s does not match the assigned device identity", claimKey)
	}
	if bound := meta.FindStatusCondition(claim.Status.Conditions, "Bound"); bound != nil && bound.ObservedGeneration != claim.Generation {
		return nil, fmt.Errorf("stale claim binding for %s", claimKey)
	}
	if !claim.Status.Active && !recoveringExistingAllocation {
		return nil, fmt.Errorf("NVMeDeviceClaim %s is not actively bound to NVMeDevice %s", claimKey, claim.Status.MatchedDevice)
	}

	var device storagev1alpha1.NVMeDevice
	if err := p.reader().Get(ctx, types.NamespacedName{Name: claim.Status.MatchedDevice}, &device); err != nil {
		return nil, fmt.Errorf("resolve parent NVMeDevice %s: %w", claim.Status.MatchedDevice, err)
	}
	if device.UID == "" || !device.DeletionTimestamp.IsZero() || device.Spec.NodeName != partition.Spec.NodeName ||
		device.Spec.SerialNumber != partition.Spec.ParentDeviceSerialNumber {
		return nil, fmt.Errorf("NVMeDevice %s does not match the assigned node and serial", device.Name)
	}
	if device.Status.State != storagev1alpha1.NVMeDeviceStateClaimed && !recoveringExistingAllocation {
		return nil, fmt.Errorf("NVMeDevice %s is not claimed", device.Name)
	}
	if !claimReferencesEqual(device.Status.ClaimRef, claimRef) {
		return nil, fmt.Errorf("NVMeDevice %s is owned by a different claim", device.Name)
	}

	if err := placementauth.VerifyReservation(partition, &device); err != nil {
		return nil, err
	}
	return &device, nil
}

func (p *PartitionManager) setClaimAuthorizationCondition(
	ctx context.Context,
	partition *storagev1alpha1.NVMePartition,
	conditionStatus metav1.ConditionStatus,
	reason, message string,
) error {
	return p.updatePartitionStatus(ctx, partition, func(status *storagev1alpha1.NVMePartitionStatus) {
		meta.SetStatusCondition(&status.Conditions, metav1.Condition{
			Type:               claimAuthorizationCondition,
			Status:             conditionStatus,
			ObservedGeneration: partition.Generation,
			Reason:             reason,
			Message:            message,
		})
	})
}

func (p *PartitionManager) rejectUnauthorizedProvisioning(
	ctx context.Context,
	partition *storagev1alpha1.NVMePartition,
	err error,
) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	reason := "ClaimOwnershipInvalid"
	if !recordedAllocation(partition) && !placementauth.IsAuthorized(partition) {
		reason = placementNotAuthorizedReason
	}
	logger.Error(err, "Refused to provision unauthorized NVMePartition", "partition", partition.Name, "reason", reason)
	if statusErr := p.setClaimAuthorizationCondition(ctx, partition, metav1.ConditionFalse, reason, err.Error()); statusErr != nil {
		logger.Error(statusErr, "Failed to record NVMePartition claim authorization", "partition", partition.Name)
		return ctrl.Result{}, statusErr
	}
	return ctrl.Result{RequeueAfter: partitionRetryInterval}, nil
}

func (p *PartitionManager) recordProvisioningFailure(
	ctx context.Context,
	partition *storagev1alpha1.NVMePartition,
	reason string,
	err error,
	terminal bool,
) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	if terminal {
		reason = "Terminal" + reason
	} else {
		reason = "Retryable" + reason
	}
	statusErr := p.updatePartitionStatus(ctx, partition, func(status *storagev1alpha1.NVMePartitionStatus) {
		status.State = storagev1alpha1.NVMePartitionStateFailed
		meta.SetStatusCondition(&status.Conditions, metav1.Condition{
			Type: partitionProvisioningCondition, Status: metav1.ConditionFalse,
			ObservedGeneration: partition.Generation, Reason: reason, Message: err.Error(),
		})
	})
	if statusErr != nil {
		logger.Error(statusErr, "Failed to record NVMePartition provisioning failure", "partition", partition.Name)
		return ctrl.Result{}, statusErr
	}
	if terminal {
		logger.Error(err, "NVMePartition has a terminal provisioning failure", "partition", partition.Name, "reason", reason)
		return ctrl.Result{}, nil
	}
	return ctrl.Result{}, err
}

func (p *PartitionManager) terminalProvisioningFailure(ctx context.Context, partition *storagev1alpha1.NVMePartition, reason string, err error) (ctrl.Result, error) {
	return p.recordProvisioningFailure(ctx, partition, reason, err, true)
}

func (p *PartitionManager) retryableProvisioningFailure(ctx context.Context, partition *storagev1alpha1.NVMePartition, reason string, err error) (ctrl.Result, error) {
	return p.recordProvisioningFailure(ctx, partition, reason, err, false)
}

type resolvedPartitionPlugins struct {
	targetBackendName string
	volumeManagerName string
	targetBackend     plugins.TargetBackend
	volumeManager     plugins.VolumeManager
}

func resolvePartitionPlugins(partition *storagev1alpha1.NVMePartition) (resolvedPartitionPlugins, string, error) {
	targetBackendName := partition.Spec.TargetBackend
	if targetBackendName == "" {
		targetBackendName = spdkTargetBackend
	}
	targetBackend, err := plugins.GetTargetBackend(targetBackendName)
	if err != nil {
		return resolvedPartitionPlugins{}, "InvalidBackend", err
	}

	volumeManagerName := partition.Spec.VolumeManager
	if volumeManagerName == "" || volumeManagerName == "partition" {
		if targetBackendName == spdkTargetBackend {
			volumeManagerName = "spdk-lvol"
		} else {
			volumeManagerName = "parted"
		}
	}
	volumeManager, err := plugins.GetVolumeManager(volumeManagerName)
	if err != nil {
		return resolvedPartitionPlugins{}, "InvalidVolumeManager", err
	}
	return resolvedPartitionPlugins{
		targetBackendName: targetBackendName,
		volumeManagerName: volumeManagerName,
		targetBackend:     targetBackend,
		volumeManager:     volumeManager,
	}, "", nil
}

func (p *PartitionManager) assignedDeviceName(ctx context.Context, partition *storagev1alpha1.NVMePartition) (string, error) {
	claimRef := partition.Spec.ClaimRef
	if claimRef != nil && claimRef.Namespace != "" && claimRef.Name != "" && claimRef.UID != "" {
		var claim storagev1alpha1.NVMeDeviceClaim
		claimKey := types.NamespacedName{Namespace: claimRef.Namespace, Name: claimRef.Name}
		if err := p.reader().Get(ctx, claimKey, &claim); err == nil {
			// A replacement claim cannot supply a device name for cleanup.
			// Fall back to the original node and serial, then check ownership
			// on the device before any status write.
			if claim.UID == claimRef.UID && claim.Status.MatchedDevice != "" && claim.Status.NodeName == partition.Spec.NodeName &&
				claim.Spec.SerialNumber == partition.Spec.ParentDeviceSerialNumber {
				return claim.Status.MatchedDevice, nil
			}
		} else if !apierrors.IsNotFound(err) {
			return "", fmt.Errorf("resolve owning NVMeDeviceClaim %s during cleanup: %w", claimKey, err)
		}
	}

	var devices storagev1alpha1.NVMeDeviceList
	if err := p.reader().List(ctx, &devices); err != nil {
		return "", fmt.Errorf("list NVMeDevices during cleanup: %w", err)
	}
	var matches []string
	for _, device := range devices.Items {
		if device.Spec.NodeName == partition.Spec.NodeName &&
			device.Spec.SerialNumber == partition.Spec.ParentDeviceSerialNumber {
			matches = append(matches, device.Name)
		}
	}
	if len(matches) == 0 {
		// Preserve cleanup of pre-hash allocations whose claim and device objects
		// are already gone. New SPDK allocations persist their exact base bdev.
		return p.NodeName + "-" + strings.ToLower(partition.Spec.ParentDeviceSerialNumber), nil
	}
	if len(matches) != 1 {
		return "", fmt.Errorf("found %d NVMeDevices for node %s and serial %s during cleanup, want exactly one",
			len(matches), partition.Spec.NodeName, partition.Spec.ParentDeviceSerialNumber)
	}
	return matches[0], nil
}

func (p *PartitionManager) resolveDeletionDevice(ctx context.Context, partition *storagev1alpha1.NVMePartition, targetBackendName string) (string, string, error) {
	if targetBackendName == spdkTargetBackend {
		if partition.Status.SPDKBaseBdev != "" {
			return partition.Status.SPDKBaseBdev, partition.Status.SPDKBaseBdev, nil
		}
		name, err := p.assignedDeviceName(ctx, partition)
		if err != nil {
			return "", "", err
		}
		return name, name, nil
	}
	devices, err := DiscoverNVMe()
	if err != nil {
		return "", "", fmt.Errorf("discover NVMe devices during teardown: %w", err)
	}
	for _, device := range devices {
		if device.SerialNumber == partition.Spec.ParentDeviceSerialNumber {
			return "/dev/" + device.Name + "n1", device.Name, nil
		}
	}
	return "", "", fmt.Errorf("NVMe device with serial %s was not found during teardown", partition.Spec.ParentDeviceSerialNumber)
}

func (p *PartitionManager) clearInactiveBackend(ctx context.Context, partition *storagev1alpha1.NVMePartition, targetBackendName string) error {
	if targetBackendName == spdkTargetBackend {
		return nil
	}
	var partitions storagev1alpha1.NVMePartitionList
	if err := p.reader().List(ctx, &partitions); err != nil {
		return fmt.Errorf("list NVMePartitions during teardown: %w", err)
	}
	for _, candidate := range partitions.Items {
		if candidate.Spec.ParentDeviceSerialNumber == partition.Spec.ParentDeviceSerialNumber &&
			(candidate.Namespace != partition.Namespace || candidate.Name != partition.Name) &&
			(candidate.DeletionTimestamp.IsZero() || controllerutil.ContainsFinalizer(&candidate, partitionFinalizer)) {
			return nil
		}
	}
	deviceName, err := p.assignedDeviceName(ctx, partition)
	if err != nil {
		return err
	}
	var device storagev1alpha1.NVMeDevice
	if err := p.reader().Get(ctx, client.ObjectKey{Name: deviceName}, &device); err != nil {
		return err
	}
	if device.Status.ActiveBackend == "" {
		return nil
	}
	if device.Status.ActiveBackend != targetBackendName || device.Spec.NodeName != p.NodeName ||
		device.Spec.SerialNumber != partition.Spec.ParentDeviceSerialNumber || !claimReferencesEqual(device.Status.ClaimRef, partition.Spec.ClaimRef) {
		return fmt.Errorf("device %s changed ownership before backend release", deviceName)
	}
	base := device.DeepCopy()
	device.Status.ActiveBackend = ""
	return p.Status().Patch(ctx, &device, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
}

func (p *PartitionManager) reconcilePartitionDeletion(
	ctx context.Context,
	key types.NamespacedName,
	partition *storagev1alpha1.NVMePartition,
	resolved resolvedPartitionPlugins,
	externalID string,
) error {
	if !controllerutil.ContainsFinalizer(partition, partitionFinalizer) {
		return nil
	}
	logger := log.FromContext(ctx)
	logger.Info("Cleaning up NVMePartition", "partition", partition.Name)

	if err := p.removePendingBeforeTeardown(ctx, partition); err != nil {
		return err
	}

	// A Planned or Preparing request has never issued a volume create.
	// An unknown creation result or a legacy path alone cannot authorize
	// physical deletion. Preserve the finalizer and the operator's evidence.
	phase := partition.Status.AllocationPhase
	if phase == allocationPlanned || phase == allocationPreparing {
		if err := validateInitialization(partition.Status); err != nil {
			return err
		}
		if err := (allocation{part: partition}).validateOwner(); err != nil {
			return err
		}
		if backendVolumeIdentity(partition.Status) != (plugins.VolumeIdentity{}) {
			return fmt.Errorf("conflicting storage evidence during deletion")
		}
		if err := p.clearInactiveBackend(ctx, partition, resolved.targetBackendName); err != nil {
			return err
		}
		return p.finishPartitionDeletion(ctx, key, partition)
	}
	if !recordedAllocation(partition) {
		return fmt.Errorf("cannot verify original allocation for deletion, operator review required")
	}
	if partition.Status.VolumeID != "" || partition.Status.AllocationPhase != "" {
		if err := (allocation{part: partition}).validateOwner(); err != nil {
			return err
		}
	}
	nqn := partition.Status.NQN
	if nqn != "" && nqn != volumeidentity.NQN(externalID) {
		return fmt.Errorf("refusing teardown of foreign NQN %s", nqn)
	}
	if nqn == "" {
		nqn = volumeidentity.NQN(externalID)
	}
	if target, ok := resolved.targetBackend.(cleanupTarget); ok {
		if err := p.deleteSPDKAllocation(ctx, partition, resolved, target, nqn); err != nil {
			return err
		}
		return p.finishPartitionDeletion(ctx, key, partition)
	}
	if err := resolved.targetBackend.UnexportVolume(ctx, nqn); err != nil {
		logger.Error(err, "Failed to unexport NVMe target", "nqn", nqn)
		return err
	}

	if partition.Spec.ParentDeviceSerialNumber != "" {
		devicePath, deviceName, err := p.resolveDeletionDevice(ctx, partition, resolved.targetBackendName)
		if err != nil {
			logger.Error(err, "Failed to resolve NVMe device during teardown")
			return err
		}
		identity := backendVolumeIdentity(partition.Status)
		if err := resolved.volumeManager.DeleteVolume(ctx, devicePath, deviceName, externalID, identity); err != nil {
			logger.Error(err, "Failed to delete volume from backend", "volume", externalID)
			return err
		}
		if err := p.clearInactiveBackend(ctx, partition, resolved.targetBackendName); err != nil {
			logger.Error(err, "Failed to clear NVMeDevice active backend")
			return err
		}
	}

	return p.finishPartitionDeletion(ctx, key, partition)
}

func (p *PartitionManager) finishPartitionDeletion(ctx context.Context, key types.NamespacedName, partition *storagev1alpha1.NVMePartition) error {
	var latest storagev1alpha1.NVMePartition
	if err := p.reader().Get(ctx, key, &latest); err != nil {
		return client.IgnoreNotFound(err)
	}
	if latest.UID != partition.UID || latest.Generation != partition.Generation || latest.DeletionTimestamp.IsZero() || !sameAllocation(latest.Status, partition.Status) {
		return fmt.Errorf("partition changed during teardown")
	}
	base := latest.DeepCopy()
	controllerutil.RemoveFinalizer(&latest, partitionFinalizer)
	return p.Patch(ctx, &latest, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
}

func (p *PartitionManager) ensurePartitionIdentityAndFinalizer(
	ctx context.Context,
	partition *storagev1alpha1.NVMePartition,
	externalID string,
	volumeID string,
) error {
	if partition.Status.ExternalID != externalID || partition.Status.VolumeID != volumeID {
		if err := p.updatePartitionStatus(ctx, partition, func(status *storagev1alpha1.NVMePartitionStatus) {
			status.ExternalID = externalID
			status.VolumeID = volumeID
			if freshRequest(partition) {
				status.AllocationPhase = allocationPlanned
				status.InitializationRequired = true
			}
		}); err != nil {
			return err
		}
	}
	if controllerutil.ContainsFinalizer(partition, partitionFinalizer) {
		return nil
	}
	var latest storagev1alpha1.NVMePartition
	if err := p.reader().Get(ctx, client.ObjectKeyFromObject(partition), &latest); err != nil {
		return err
	}
	if latest.UID != partition.UID || latest.Generation != partition.Generation || !latest.DeletionTimestamp.IsZero() || !sameAllocation(latest.Status, partition.Status) {
		return fmt.Errorf("partition changed before finalization")
	}
	*partition = latest
	base := partition.DeepCopy()
	controllerutil.AddFinalizer(partition, partitionFinalizer)
	return p.Patch(ctx, partition, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
}

// Keep the allocation and its owner while withdrawing stale success. This is
// an observation failure, not permission to replace storage or hand it off.
func (p *PartitionManager) unverifiedExport(ctx context.Context, part *storagev1alpha1.NVMePartition, problem error) error {
	err := p.updatePartitionStatus(ctx, part, func(s *storagev1alpha1.NVMePartitionStatus) {
		meta.SetStatusCondition(&s.Conditions, metav1.Condition{
			Type: partitionProvisioningCondition, Status: metav1.ConditionFalse, ObservedGeneration: part.Generation,
			Reason: "ExportUnverified", Message: fmt.Sprintf("%v. Restore the original provider and allow verification to retry.", problem),
		})
	})
	if err != nil {
		return err
	}
	a, err := p.attachmentForPartition(ctx, part)
	if err != nil || a == nil || !validAttachmentRef(part, a) || !a.DeletionTimestamp.IsZero() || a.Status.ObservedAttachmentID == "" {
		return err
	}
	return p.setAttachmentCondition(ctx, a, metav1.ConditionFalse, "ExportUnverified", problem.Error())
}

func (p *PartitionManager) reconcileExportedPartition(
	ctx context.Context,
	partition *storagev1alpha1.NVMePartition,
	backend plugins.TargetBackend,
) (bool, ctrl.Result, error) {
	if partition.Status.State != storagev1alpha1.NVMePartitionStateExported {
		return false, ctrl.Result{}, nil
	}
	portalIP, err := p.rdmaEndpoint(ctx, partition)
	if err != nil {
		return true, ctrl.Result{RequeueAfter: partitionRetryInterval}, p.unverifiedExport(ctx, partition, err)
	}
	backend, err = p.exportBackend(ctx, backend, partition, portalIP, partition.Status.PortalPort)
	if err != nil {
		return true, ctrl.Result{}, err
	}
	if checker, ok := backend.(plugins.ExportHealthChecker); ok {
		err := checker.CheckExport(ctx, partition.Status.NQN, partition.Status.BackendVolumeID,
			portalIP, partition.Status.PortalPort, partition.Spec.TargetOptions)
		if err != nil && !errors.Is(err, plugins.ErrHostPolicy) {
			if failure := p.unverifiedExport(ctx, partition, err); failure != nil {
				return true, ctrl.Result{}, failure
			}
			if plugins.IsExportObservationError(err) {
				log.FromContext(ctx).Error(err, "Export health could not be observed; retrying without mutation", "nqn", partition.Status.NQN)
				return true, ctrl.Result{RequeueAfter: partitionRetryInterval}, nil
			}
			log.FromContext(ctx).Error(err, "Export health check failed, verifying backing storage before repair", "nqn", partition.Status.NQN)
			return false, ctrl.Result{}, nil
		}
	}
	if err := p.verifyExportedStorage(ctx, partition); err != nil {
		if failure := p.unverifiedExport(ctx, partition, err); failure != nil {
			return true, ctrl.Result{}, failure
		}
		result, failure := p.retryableProvisioningFailure(ctx, partition, "StorageUnverified", err)
		return true, result, failure
	}
	if err := p.reconcileAttachmentAccess(ctx, partition, backend); err != nil {
		log.FromContext(ctx).Error(err, "Failed to reconcile exclusive NVMe host access", "nqn", partition.Status.NQN)
		return true, ctrl.Result{}, err
	}
	if condition := meta.FindStatusCondition(partition.Status.Conditions, partitionProvisioningCondition); condition == nil || condition.ObservedGeneration != partition.Generation || condition.Reason == "ExportUnverified" {
		err = p.updatePartitionStatus(ctx, partition, func(s *storagev1alpha1.NVMePartitionStatus) {
			meta.SetStatusCondition(&s.Conditions, metav1.Condition{Type: partitionProvisioningCondition, Status: metav1.ConditionTrue, ObservedGeneration: partition.Generation, Reason: "ExportVerified", Message: "Verified the original storage, target and access policy"})
		})
	}
	return true, ctrl.Result{RequeueAfter: exportedHealthInterval}, err
}

func (p *PartitionManager) provisionPartition(
	ctx context.Context,
	partition *storagev1alpha1.NVMePartition,
	resolved resolvedPartitionPlugins,
	externalID string,
	requestedAllocation int64,
) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	logger.Info("Provisioning NVMePartition", "partition", partition.Name, "size", partition.Spec.Size.String())

	device, err := p.verifyProvisioningAuthorization(ctx, partition)
	if err != nil {
		return p.rejectUnauthorizedProvisioning(ctx, partition, err)
	}
	if _, err := p.rdmaEndpoint(ctx, partition); err != nil {
		return p.retryableProvisioningFailure(ctx, partition, "RDMAEndpointUnavailable", err)
	}
	if device.Status.ActiveBackend != "" && device.Status.ActiveBackend != resolved.targetBackendName {
		err := fmt.Errorf("device is currently locked to backend %s, requested %s", device.Status.ActiveBackend, resolved.targetBackendName)
		logger.Error(err, "Mismatched backend for target device")
		return p.retryableProvisioningFailure(ctx, partition, "BackendBusy", err)
	}
	// Lock in serial, then slot order. Different serials may refer to a
	// single PCI address during a hot swap or a stale inventory update.
	unlockSlot := lockController("pci/" + device.Spec.PCIAddress)
	defer unlockSlot()
	observed, reason, err := p.prepareController(ctx, partition, device, resolved)
	if err != nil {
		if reason == postflightFailure {
			return p.terminalProvisioningFailure(ctx, partition, reason, err)
		}
		return p.retryableProvisioningFailure(ctx, partition, reason, err)
	}
	device, err = p.revalidateDevice(ctx, partition, device, resolved.targetBackendName)
	if err != nil {
		return p.rejectUnauthorizedProvisioning(ctx, partition, err)
	}
	if err := p.recordBackend(ctx, device, resolved.targetBackendName, observed); err != nil {
		return p.retryableProvisioningFailure(ctx, partition, "DeviceStatusUpdateFailed", err)
	}
	if err := p.confirmStorageDevice(ctx, partition, device, observed); err != nil {
		return p.terminalProvisioningFailure(ctx, partition, postflightFailure, err)
	}
	op := allocation{manager: p, part: partition, device: device, controller: observed, volume: resolved.volumeManager, size: requestedAllocation}
	if err := op.resolve(ctx); err != nil {
		if errors.Is(err, errInitialization) {
			return p.retryableProvisioningFailure(ctx, partition, "InitializationFailed", err)
		}
		if errors.Is(err, errControllerChanged) {
			return p.terminalProvisioningFailure(ctx, partition, postflightFailure, err)
		}
		return p.retryableProvisioningFailure(ctx, partition, "StorageUnverified", err)
	}

	portalIP, err := p.rdmaEndpoint(ctx, partition)
	if err != nil {
		return p.retryableProvisioningFailure(ctx, partition, "RDMAEndpointUnavailable", err)
	}
	if err := p.confirmStorageDevice(ctx, partition, device, observed); err != nil {
		return p.terminalProvisioningFailure(ctx, partition, postflightFailure, err)
	}
	verified, err := op.verified(ctx)
	if err != nil || verified.BackendVolumeID != partition.Status.BackendVolumeID {
		if err == nil {
			err = fmt.Errorf("backend path changed before export")
		}
		return p.retryableProvisioningFailure(ctx, partition, "StorageUnverified", err)
	}
	if _, err := p.revalidateDevice(ctx, partition, device, resolved.targetBackendName); err != nil {
		return p.rejectUnauthorizedProvisioning(ctx, partition, err)
	}
	backend, err := p.exportBackend(ctx, resolved.targetBackend, partition, portalIP, 4420)
	if err != nil {
		return ctrl.Result{}, err
	}
	nqn, err := backend.ExportVolume(ctx, externalID, verified.BackendVolumeID, portalIP, 4420, partition.Spec.TargetOptions)
	if err != nil {
		logger.Error(err, "Failed to export volume as target")
		return p.retryableProvisioningFailure(ctx, partition, "ExportFailed", err)
	}
	err = p.updatePartitionStatus(ctx, partition, func(status *storagev1alpha1.NVMePartitionStatus) {
		status.State = storagev1alpha1.NVMePartitionStateExported
		status.NQN = nqn
		status.PortalIP = portalIP
		status.PortalPort = 4420
		meta.SetStatusCondition(&status.Conditions, metav1.Condition{
			Type: partitionProvisioningCondition, Status: metav1.ConditionTrue,
			ObservedGeneration: partition.Generation, Reason: "Provisioned",
			Message: "The NVMe partition is provisioned and exported",
		})
	})
	if err != nil {
		logger.Error(err, "Failed to update NVMePartition status")
		return ctrl.Result{}, err
	}
	logger.Info("Provisioned and exported NVMePartition", "partition", partition.Name)
	return ctrl.Result{RequeueAfter: exportedHealthInterval}, nil
}

// Reconcile handles partition configuration when an admin/controller assigns them to this node.
func (p *PartitionManager) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	var partition storagev1alpha1.NVMePartition
	if err := p.reader().Get(ctx, req.NamespacedName, &partition); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if partition.Spec.NodeName != p.NodeName {
		return ctrl.Result{}, nil
	}
	serial := partition.Spec.ParentDeviceSerialNumber
	unlock := lockController("serial/" + serial)
	defer unlock()
	// A replacement agent can overlap the old process during rollout.
	// Serialize export repair, grants, detach and teardown on shared /dev.
	if p.hostLockDir != "" {
		lock, err := lockHostSerial(p.hostLockDir, "access", serial)
		if err != nil {
			return ctrl.Result{}, err
		}
		defer func() { _ = lock.Close() }()
	}
	// Another reconcile may have finished, or the object may have been
	// replaced, while this request waited for a sibling partition.
	var current storagev1alpha1.NVMePartition
	if err := p.reader().Get(ctx, req.NamespacedName, &current); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if current.UID != partition.UID || current.Spec.NodeName != p.NodeName || current.Spec.ParentDeviceSerialNumber != serial {
		return ctrl.Result{RequeueAfter: partitionRetryInterval}, nil
	}
	partition = current
	if controllerQuarantined(&partition) {
		logger.Info("Waiting for inspection of quarantined NVMe controller", "partition", req.NamespacedName)
		return ctrl.Result{}, nil
	}
	deleting := partition.GetDeletionTimestamp() != nil
	resolved, failureReason, err := resolvePartitionPlugins(&partition)
	if err != nil {
		logger.Error(err, "Failed to resolve NVMePartition plugins", "reason", failureReason)
		if !deleting {
			return p.terminalProvisioningFailure(ctx, &partition, failureReason, err)
		}
		return ctrl.Result{}, err
	}
	// Process explicit detach before claim authorization, including when
	// namespace deletion has already marked the partition for deletion.
	a, err := p.attachmentForPartition(ctx, &partition)
	if err != nil {
		return ctrl.Result{}, err
	}
	if handled, result, err := p.drainAttachment(ctx, &partition, a, resolved.targetBackend); handled {
		return result, err
	}
	if !deleting && partitionHasTerminalFailure(&partition) {
		return ctrl.Result{}, nil
	}
	externalID, volumeID := identitiesForPartition(&partition)
	if deleting {
		if partition.Status.AllocationPhase == allocationInitializing {
			lock, err := p.lockInitialization(serial)
			if err != nil {
				return ctrl.Result{}, err
			}
			defer func() { _ = lock.Close() }()
		}
		if err := p.reconcilePartitionDeletion(ctx, req.NamespacedName, &partition, resolved, externalID); err != nil {
			_, statusErr := p.waitForCleanup(ctx, &partition, "TeardownUnverified", err)
			return ctrl.Result{}, errors.Join(err, statusErr)
		}
		return ctrl.Result{}, nil
	}
	if err := storageoptions.Validate(resolved.targetBackendName, partition.Spec.TargetOptions); err != nil {
		return p.terminalProvisioningFailure(ctx, &partition, "InvalidOptions", err)
	}
	requestedAllocation, err := capacity.RoundUp(partition.Spec.Size.Value())
	if err != nil {
		return p.terminalProvisioningFailure(ctx, &partition, "InvalidCapacity", fmt.Errorf("invalid partition capacity %q: %w", partition.Spec.Size.String(), err))
	}
	if _, err := p.verifyProvisioningAuthorization(ctx, &partition); err != nil {
		if cleanupErr := p.cancelPendingAttachment(ctx, &partition, a); cleanupErr != nil {
			return ctrl.Result{}, cleanupErr
		}
		return p.rejectUnauthorizedProvisioning(ctx, &partition, err)
	}
	if err := p.setClaimAuthorizationCondition(ctx, &partition, metav1.ConditionTrue, "ClaimOwnershipVerified", "The live owning claim authorizes this allocation"); err != nil {
		return ctrl.Result{}, err
	}
	if err := p.ensurePartitionIdentityAndFinalizer(ctx, &partition, externalID, volumeID); err != nil {
		return ctrl.Result{}, err
	}
	handled, result, err := p.reconcileExportedPartition(ctx, &partition, resolved.targetBackend)
	if handled || err != nil {
		return result, err
	}
	if partition.Status.State == storagev1alpha1.NVMePartitionStateFailed {
		logger.Info("Retrying failed NVMePartition provisioning")
	}
	return p.provisionPartition(ctx, &partition, resolved, externalID, requestedAllocation)
}

// SetupWithManager sets up the controller with the Manager.
func (p *PartitionManager) SetupWithManager(mgr ctrl.Manager) error {
	p.hostLockDir = "/dev"
	return ctrl.NewControllerManagedBy(mgr).
		For(&storagev1alpha1.NVMePartition{}).
		Watches(&storagev1alpha1.NVMeDeviceClaim{}, handler.EnqueueRequestsFromMapFunc(p.partitionsForClaim)).
		Watches(&storagev1alpha1.NVMeVolumeAttachment{}, handler.EnqueueRequestsFromMapFunc(
			func(_ context.Context, object client.Object) []reconcile.Request {
				attachment, ok := object.(*storagev1alpha1.NVMeVolumeAttachment)
				if !ok || attachment.Spec.VolumeRef.Name == "" {
					return nil
				}
				return []reconcile.Request{{NamespacedName: types.NamespacedName{
					Namespace: attachment.Namespace,
					Name:      attachment.Spec.VolumeRef.Name,
				}}}
			},
		)).
		Named("agent-partition-manager").
		Complete(p)
}
