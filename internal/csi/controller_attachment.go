package csi

import (
	"context"
	"slices"
	"time"

	csipb "github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"
	"sigs.k8s.io/controller-runtime/pkg/client"

	storagev1alpha1 "distort/api/v1alpha1"
	attachmentidentity "distort/internal/attachment"
	"distort/internal/rdmahealth"
	"distort/internal/volumeidentity"
)

func (cs *ControllerServer) ControllerPublishVolume(ctx context.Context, req *csipb.ControllerPublishVolumeRequest) (*csipb.ControllerPublishVolumeResponse, error) {
	if req.GetVolumeId() == "" || req.GetNodeId() == "" {
		return nil, status.Error(codes.InvalidArgument, "Volume ID and node ID must be provided")
	}
	if _, err := validateVolumeCapabilities(req.GetVolumeContext(), []*csipb.VolumeCapability{req.GetVolumeCapability()}); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "Invalid volume capability: %v", err)
	}
	partition, err := cs.partitionForVolumeHandle(ctx, req.GetVolumeId())
	if err != nil {
		return nil, err
	}
	if !partition.DeletionTimestamp.IsZero() || partition.Status.State != storagev1alpha1.NVMePartitionStateExported {
		return nil, status.Errorf(codes.FailedPrecondition, "Volume %s is not exported", req.GetVolumeId())
	}

	for key, expected := range volumeContextForPartition(partition) {
		if got, supplied := req.GetVolumeContext()[key]; supplied && got != expected {
			return nil, status.Errorf(codes.FailedPrecondition, "Published %s no longer matches the volume context", key)
		}
	}
	key := types.NamespacedName{Namespace: partition.Namespace, Name: attachmentidentity.Name(partition.UID)}
	var revoked bool
	for {
		if err := cs.checkPublishPartition(ctx, partition, nil); err != nil {
			return nil, err
		}
		var existing storagev1alpha1.NVMeVolumeAttachment
		err := cs.k8sClient.Get(ctx, key, &existing)
		if apierrors.IsNotFound(err) {
			controller := true
			blockOwnerDeletion := true
			desired := &storagev1alpha1.NVMeVolumeAttachment{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
					// The agent installs the fencing finalizer after reserving
					// the partition. An orphaned pending request is safe to GC.
					Annotations: map[string]string{attachmentidentity.FingerprintAnnotation: partition.Spec.RequestFingerprint},
					OwnerReferences: []metav1.OwnerReference{{
						APIVersion:         storagev1alpha1.GroupVersion.String(),
						Kind:               "NVMePartition",
						Name:               partition.Name,
						UID:                partition.UID,
						Controller:         &controller,
						BlockOwnerDeletion: &blockOwnerDeletion,
					}},
				},
				Spec: storagev1alpha1.NVMeVolumeAttachmentSpec{
					VolumeRef:    storagev1alpha1.NVMeVolumeReference{Name: partition.Name, UID: string(partition.UID)},
					NodeID:       req.GetNodeId(),
					HostNQN:      hostNQNForNode(req.GetNodeId()),
					AttachmentID: string(uuid.NewUUID()),
				},
			}
			if err := cs.k8sClient.Create(ctx, desired); err != nil {
				if apierrors.IsAlreadyExists(err) {
					continue
				}
				return nil, status.Errorf(codes.Internal, "Failed to create volume attachment: %v", err)
			}
			existing = *desired
		} else if err != nil {
			return nil, status.Errorf(codes.Internal, "Failed to get volume attachment: %v", err)
		} else if revoked {
			return nil, status.Error(codes.Aborted, "Attachment replaced during takeover")
		}

		if !matchesVolume(&existing, partition) {
			return nil, status.Error(codes.FailedPrecondition, "Attachment identity does not match the requested volume")
		}
		if !existing.DeletionTimestamp.IsZero() {
			revoked = true
			if err := cs.waitForAttachmentDeleted(ctx, key, &existing); err != nil {
				return nil, err
			}
			continue
		}
		if existing.Spec.NodeID != req.GetNodeId() {
			if existing.Annotations[attachmentidentity.ForceDetachAnnotation] != existing.Spec.NodeID {
				return nil, status.Errorf(codes.FailedPrecondition,
					"Volume is attached to node %q; annotate %s with %s=%q only after confirming the old node is fenced",
					existing.Spec.NodeID, key.String(), attachmentidentity.ForceDetachAnnotation, existing.Spec.NodeID)
			}
			var protected *storagev1alpha1.NVMeVolumeAttachment
			if slices.Contains(existing.Finalizers, attachmentidentity.Finalizer) || existing.Status.ObservedAttachmentID != "" {
				protected = &existing
			}
			if err := cs.checkPublishPartition(ctx, partition, protected); err != nil {
				return nil, err
			}
			if err := cs.deleteAttachment(ctx, &existing, true); err != nil {
				return nil, err
			}
			revoked = true
			if err := cs.waitForAttachmentDeleted(ctx, key, &existing); err != nil {
				return nil, err
			}
			continue
		}
		if err := cs.waitForAttachmentReady(ctx, key, &existing, partition); err != nil {
			return nil, err
		}
		return &csipb.ControllerPublishVolumeResponse{PublishContext: map[string]string{
			publishContextNodeID:       existing.Spec.NodeID,
			publishContextHostNQN:      existing.Spec.HostNQN,
			publishContextAttachmentID: existing.Spec.AttachmentID,
		}}, nil
	}
}

func (cs *ControllerServer) ControllerUnpublishVolume(ctx context.Context, req *csipb.ControllerUnpublishVolumeRequest) (*csipb.ControllerUnpublishVolumeResponse, error) {
	if req.GetVolumeId() == "" {
		return nil, status.Error(codes.InvalidArgument, "Volume ID must be provided")
	}
	partition, err := cs.partitionForVolumeHandle(ctx, req.GetVolumeId())
	if status.Code(err) == codes.NotFound {
		return &csipb.ControllerUnpublishVolumeResponse{}, nil
	}
	if err != nil {
		return nil, err
	}
	key := types.NamespacedName{Namespace: partition.Namespace, Name: attachmentidentity.Name(partition.UID)}
	var existing storagev1alpha1.NVMeVolumeAttachment
	if err := cs.k8sClient.Get(ctx, key, &existing); err != nil {
		if apierrors.IsNotFound(err) {
			return &csipb.ControllerUnpublishVolumeResponse{}, nil
		}
		return nil, status.Errorf(codes.Internal, "Failed to get volume attachment: %v", err)
	}
	if req.GetNodeId() != "" && existing.Spec.NodeID != req.GetNodeId() {
		return &csipb.ControllerUnpublishVolumeResponse{}, nil
	}
	if !matchesVolume(&existing, partition) {
		return nil, status.Error(codes.FailedPrecondition, "Attachment references a different volume")
	}
	if existing.DeletionTimestamp.IsZero() {
		if err := cs.deleteAttachment(ctx, &existing, false); err != nil {
			return nil, err
		}
	}
	if err := cs.waitForAttachmentDeleted(ctx, key, &existing); err != nil {
		return nil, err
	}
	return &csipb.ControllerUnpublishVolumeResponse{}, nil
}

func matchesVolume(a *storagev1alpha1.NVMeVolumeAttachment, p *storagev1alpha1.NVMePartition) bool {
	return a.UID != "" && a.Spec.AttachmentID != "" && a.Spec.VolumeRef.Name == p.Name && a.Spec.VolumeRef.UID == string(p.UID) &&
		a.Spec.HostNQN == hostNQNForNode(a.Spec.NodeID)
}

func sameAttachment(a, b *storagev1alpha1.NVMeVolumeAttachment) bool {
	return a != nil && a.UID == b.UID && a.Spec.AttachmentID == b.Spec.AttachmentID
}

func (cs *ControllerServer) deleteAttachment(ctx context.Context, a *storagev1alpha1.NVMeVolumeAttachment, force bool) error {
	err := cs.k8sClient.Delete(ctx, a, client.Preconditions{UID: &a.UID, ResourceVersion: &a.ResourceVersion})
	if err == nil || apierrors.IsNotFound(err) {
		return nil
	}
	if !apierrors.IsConflict(err) {
		return status.Errorf(codes.Internal, "Delete attachment: %v", err)
	}
	var current storagev1alpha1.NVMeVolumeAttachment
	err = cs.k8sClient.Get(ctx, client.ObjectKeyFromObject(a), &current)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return status.Errorf(codes.Internal, "Recheck attachment: %v", err)
	}
	if !sameAttachment(&current, a) {
		if force {
			return status.Error(codes.Aborted, "Attachment replaced during forced revocation")
		}
		return nil
	}
	if !current.DeletionTimestamp.IsZero() {
		return nil
	}
	if force && current.Annotations[attachmentidentity.ForceDetachAnnotation] != current.Spec.NodeID {
		return status.Error(codes.FailedPrecondition, "Forced detachment is no longer authorized")
	}
	return status.Error(codes.Aborted, "Attachment changed during revocation, retry with current owner")
}

func (cs *ControllerServer) checkPublishPartition(ctx context.Context, expected *storagev1alpha1.NVMePartition, owner *storagev1alpha1.NVMeVolumeAttachment) error {
	var current storagev1alpha1.NVMePartition
	if err := cs.k8sClient.Get(ctx, client.ObjectKeyFromObject(expected), &current); err != nil {
		if apierrors.IsNotFound(err) {
			return status.Error(codes.NotFound, "Partition disappeared during publish")
		}
		return status.Errorf(codes.Internal, "Read partition during publish: %v", err)
	}
	before, after := expected.Status, current.Status
	before.Conditions, after.Conditions = nil, nil
	if !samePartition(expected, &current) || current.Generation != expected.Generation ||
		current.Status.State != storagev1alpha1.NVMePartitionStateExported || !apiequality.Semantic.DeepEqual(before, after) {
		return status.Error(codes.Aborted, "Partition changed during publish")
	}
	// A publish or forced takeover must not create a pending owner while
	// the original claim drains. Unpublish intentionally skips this check.
	if ref := current.Spec.ClaimRef; ref != nil {
		var claim storagev1alpha1.NVMeDeviceClaim
		err := cs.k8sClient.Get(ctx, client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}, &claim)
		if err != nil && !apierrors.IsNotFound(err) {
			return status.Errorf(codes.Internal, "Read owning claim: %v", err)
		}
		if err != nil || claim.UID != ref.UID || !claim.DeletionTimestamp.IsZero() || !claim.Status.Active {
			return status.Error(codes.FailedPrecondition, "The owning device claim is no longer active")
		}
	}
	if owner != nil {
		fingerprint, present := owner.Annotations[attachmentidentity.FingerprintAnnotation]
		if !slices.Contains(owner.Finalizers, attachmentidentity.Finalizer) ||
			(owner.Status.ObservedAttachmentID != "" && owner.Status.ObservedAttachmentID != owner.Spec.AttachmentID) ||
			(present && fingerprint != current.Spec.RequestFingerprint) ||
			current.Annotations[attachmentidentity.GrantAnnotation] != string(owner.UID) {
			return status.Error(codes.Aborted, "Partition grant does not match the attachment owner")
		}
	}
	return cs.checkProvider(ctx, &current)
}

func (cs *ControllerServer) partitionForVolumeHandle(ctx context.Context, volumeID string) (*storagev1alpha1.NVMePartition, error) {
	reference, err := volumeidentity.ParseVolumeHandle(volumeID)
	if err != nil {
		return nil, status.Errorf(codes.NotFound, "Volume handle is invalid or legacy and cannot be attached: %v", err)
	}
	partition := &storagev1alpha1.NVMePartition{}
	key := types.NamespacedName{Namespace: reference.Namespace, Name: reference.Name}
	if err := cs.k8sClient.Get(ctx, key, partition); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, status.Error(codes.NotFound, "Volume does not exist")
		}
		return nil, status.Errorf(codes.Internal, "Failed to get volume: %v", err)
	}
	if partition.UID != reference.UID {
		return nil, status.Error(codes.NotFound, "Volume no longer exists")
	}
	return partition, nil
}

func (cs *ControllerServer) attachmentTiming() (time.Duration, time.Duration) {
	poll := cs.attachmentPollInterval
	if poll <= 0 {
		poll = 250 * time.Millisecond
	}
	timeout := cs.attachmentReadyTimeout
	if timeout <= 0 {
		timeout = 2 * time.Minute
	}
	return poll, timeout
}

func (cs *ControllerServer) waitForAttachmentReady(ctx context.Context, key types.NamespacedName, expected *storagev1alpha1.NVMeVolumeAttachment, partition *storagev1alpha1.NVMePartition) error {
	return cs.pollAttachment(ctx, key, func(current *storagev1alpha1.NVMeVolumeAttachment) (bool, error) {
		if !sameAttachment(current, expected) || current.Spec != expected.Spec || !current.DeletionTimestamp.IsZero() {
			return false, status.Error(codes.Aborted, "Volume attachment was revoked while waiting for target authorization")
		}
		condition := meta.FindStatusCondition(current.Status.Conditions, attachmentidentity.AccessReadyCondition)
		if slices.Contains(current.Finalizers, attachmentidentity.Finalizer) && current.Status.ObservedAttachmentID == expected.Spec.AttachmentID &&
			condition != nil && condition.Status == metav1.ConditionTrue && condition.ObservedGeneration == current.Generation {
			if err := cs.checkPublishPartition(ctx, partition, current); err != nil {
				return false, err
			}
			var confirmed storagev1alpha1.NVMeVolumeAttachment
			if err := cs.k8sClient.Get(ctx, key, &confirmed); err != nil {
				if apierrors.IsNotFound(err) {
					return false, status.Error(codes.Aborted, "Attachment disappeared during publication")
				}
				return false, status.Errorf(codes.Internal, "Confirm attachment: %v", err)
			}
			if !sameAttachment(&confirmed, current) || confirmed.ResourceVersion != current.ResourceVersion {
				return false, status.Error(codes.Aborted, "Attachment changed during publication")
			}
			return true, nil
		}
		return false, cs.checkPublishPartition(ctx, partition, nil)
	}, "Timed out waiting for provider target to authorize attachment")
}

func (cs *ControllerServer) waitForAttachmentDeleted(ctx context.Context, key types.NamespacedName, expected *storagev1alpha1.NVMeVolumeAttachment) error {
	return cs.pollAttachment(ctx, key, func(current *storagev1alpha1.NVMeVolumeAttachment) (bool, error) {
		return !sameAttachment(current, expected), nil
	}, "Timed out waiting for provider target to revoke attachment")
}

func (cs *ControllerServer) pollAttachment(ctx context.Context, key types.NamespacedName,
	done func(*storagev1alpha1.NVMeVolumeAttachment) (bool, error), timeoutMessage string,
) error {
	poll, timeoutDuration := cs.attachmentTiming()
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	timer := time.NewTimer(timeoutDuration)
	defer timer.Stop()
	for {
		var current storagev1alpha1.NVMeVolumeAttachment
		err := cs.k8sClient.Get(ctx, key, &current)
		var value *storagev1alpha1.NVMeVolumeAttachment
		if err == nil {
			value = &current
		} else if !apierrors.IsNotFound(err) {
			return status.Errorf(codes.Internal, "Failed to observe volume attachment: %v", err)
		}
		complete, err := done(value)
		if err != nil || complete {
			return err
		}
		select {
		case <-ctx.Done():
			return status.FromContextError(ctx.Err()).Err()
		case <-timer.C:
			return status.Error(codes.DeadlineExceeded, timeoutMessage)
		case <-ticker.C:
		}
	}
}

// Exported and AccessReady can outlive a stopped provider. Never use a stale
// report to create a new owner or to return a previously successful grant.
// Detach remains available so the existing finalizer can drain safely.
func (cs *ControllerServer) checkProvider(ctx context.Context, p *storagev1alpha1.NVMePartition) error {
	if p.Spec.NodeName == "" || p.Status.PortalPort <= 0 || p.Status.PortalPort > 65535 {
		return status.Error(codes.Unavailable, "Missing provider or portal")
	}
	for _, kind := range []string{"ProvisioningReady", "ClaimAuthorized"} {
		condition := meta.FindStatusCondition(p.Status.Conditions, kind)
		if condition == nil || condition.Status != metav1.ConditionTrue || condition.ObservedGeneration != p.Generation {
			return status.Errorf(codes.Unavailable, "Provider has no current %s verification", kind)
		}
	}
	var node storagev1alpha1.RDMAStorageNode
	if err := cs.k8sClient.Get(ctx, client.ObjectKey{Name: p.Spec.NodeName}, &node); err != nil {
		return status.Errorf(codes.Unavailable, "Cannot verify provider %s: %v", p.Spec.NodeName, err)
	}
	if err := rdmahealth.ValidateProvider(&node, p.Spec.NodeName, time.Now()); err != nil {
		return status.Error(codes.Unavailable, err.Error())
	}
	if node.Spec.RDMAIP != p.Status.PortalIP {
		return status.Error(codes.Unavailable, "Provider portal changed")
	}
	return nil
}
