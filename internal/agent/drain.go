package agent

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	storage "distort/api/v1alpha1"
	"distort/internal/agent/plugins"
	"distort/internal/attachment"
)

// A detach reduces access. Its authority comes from the immutable volume
// identity, the deleting attachment and the live target, never a new claim.
func (p *PartitionManager) revokeAttachment(ctx context.Context, part *storage.NVMePartition, a *storage.NVMeVolumeAttachment, b plugins.TargetBackend) error {
	if !validAttachmentRef(part, a) || a.DeletionTimestamp.IsZero() || !controllerutil.ContainsFinalizer(a, attachment.Finalizer) ||
		a.Spec.HostNQN != attachment.HostNQN(a.Spec.NodeID) || (a.Status.ObservedAttachmentID != "" && a.Status.ObservedAttachmentID != a.Spec.AttachmentID) {
		return fmt.Errorf("cannot verify deleting attachment %s", a.Name)
	}
	reserved := part.Annotations[attachment.GrantAnnotation]
	fingerprint, pendingProtocol := a.Annotations[attachment.FingerprintAnnotation]
	if (reserved != "" && reserved != string(a.UID)) || (pendingProtocol && (reserved == "" || fingerprint != part.Spec.RequestFingerprint)) {
		return fmt.Errorf("attachment lifetime differs from partition reservation")
	}
	if !controllerutil.ContainsFinalizer(part, partitionFinalizer) || !recordedAllocation(part) || part.Status.NQN == "" {
		return fmt.Errorf("missing verified allocation for %s", part.Name)
	}
	if err := (allocation{part: part}).validateOwner(); err != nil {
		return err
	}
	revoker, ok := b.(plugins.HostRevoker)
	if !ok {
		return fmt.Errorf("backend %s cannot verify host revocation", b.Name())
	}
	request := plugins.Revocation{Volume: backendVolumeIdentity(part.Status), NQN: part.Status.NQN, HostNQN: a.Spec.HostNQN, PortalIP: part.Status.PortalIP, PortalPort: part.Status.PortalPort}
	revoke := func(ctx context.Context) error {
		if err := p.confirmAttachment(ctx, part, a); err != nil {
			return err
		}
		return revoker.RevokeHost(ctx, request)
	}
	if target, ok := b.(cleanupTarget); ok {
		err := p.withCleanupController(ctx, part, target, func(ctx context.Context, confirm func() error) error {
			if err := revoke(ctx); err != nil {
				return err
			}
			return confirm()
		})
		if err != nil {
			return err
		}
	} else if err := revoke(ctx); err != nil {
		return err
	}
	if err := p.confirmAttachment(ctx, part, a); err != nil {
		return err
	}
	// A lost response leaves the original finalizer for another verified pass.
	base := a.DeepCopy()
	controllerutil.RemoveFinalizer(a, attachment.Finalizer)
	return client.IgnoreNotFound(p.Patch(ctx, a, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})))
}

func (p *PartitionManager) waitForCleanup(ctx context.Context, part *storage.NVMePartition, reason string, problem error) (ctrl.Result, error) {
	base := part.DeepCopy()
	meta.SetStatusCondition(&part.Status.Conditions, metav1.Condition{
		Type: "CleanupBlocked", Status: metav1.ConditionTrue, ObservedGeneration: part.Generation, Reason: reason,
		Message: fmt.Sprintf("%v. Restore the original dependencies and allow retry. Keep finalizers intact.", problem),
	})
	if err := p.Status().Patch(ctx, part, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	return ctrl.Result{RequeueAfter: partitionRetryInterval}, nil
}

func (p *PartitionManager) partitionsForClaim(ctx context.Context, obj client.Object) []reconcile.Request {
	var list storage.NVMePartitionList
	if err := p.reader().List(ctx, &list); err != nil {
		return nil
	}
	var requests []reconcile.Request
	for i := range list.Items {
		part := &list.Items[i]
		ref := part.Spec.ClaimRef
		if part.Spec.NodeName == p.NodeName && ref != nil && ref.Namespace == obj.GetNamespace() && ref.Name == obj.GetName() {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(part)})
		}
	}
	return requests
}

// A publish can race claim deletion just after CSI's last check. Cancel
// only an unprotected request. A concurrent finalizer write changes the
// resource version and forces a retry instead of deleting a live grant.
func (p *PartitionManager) cancelPendingAttachment(ctx context.Context, part *storage.NVMePartition, a *storage.NVMeVolumeAttachment) error {
	ref := part.Spec.ClaimRef
	if ref == nil || a == nil || !a.DeletionTimestamp.IsZero() || !validAttachmentRef(part, a) ||
		len(a.Finalizers) != 0 || a.Status.ObservedAttachmentID != "" {
		return nil
	}
	if _, pending := a.Annotations[attachment.FingerprintAnnotation]; !pending {
		return nil
	}
	var claim storage.NVMeDeviceClaim
	err := p.reader().Get(ctx, client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}, &claim)
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	if err == nil && claim.UID == ref.UID && claim.DeletionTimestamp.IsZero() {
		return nil
	}
	return client.IgnoreNotFound(p.Delete(ctx, a, client.Preconditions{UID: &a.UID, ResourceVersion: &a.ResourceVersion}))
}

func (p *PartitionManager) drainAttachment(ctx context.Context, part *storage.NVMePartition, a *storage.NVMeVolumeAttachment, backend plugins.TargetBackend) (bool, ctrl.Result, error) {
	deleting := !part.DeletionTimestamp.IsZero()
	if a != nil && !a.DeletionTimestamp.IsZero() && !controllerutil.ContainsFinalizer(a, attachment.Finalizer) {
		// Respect other finalizers. Do not repair or reopen a retired target.
		return true, ctrl.Result{RequeueAfter: partitionRetryInterval}, nil
	}
	if a != nil && !a.DeletionTimestamp.IsZero() {
		if err := p.revokeAttachment(ctx, part, a, backend); err != nil {
			result, err := p.waitForCleanup(ctx, part, "RevocationUnverified", err)
			return true, result, err
		}
		return true, ctrl.Result{RequeueAfter: partitionRetryInterval}, nil
	}
	if deleting && a != nil && controllerutil.ContainsFinalizer(a, attachment.Finalizer) {
		result, err := p.waitForCleanup(ctx, part, "WaitingForDetach", fmt.Errorf("drain consumer %s and request detach of %s", a.Spec.NodeID, a.Name))
		return true, result, err
	}
	if meta.IsStatusConditionTrue(part.Status.Conditions, "CleanupBlocked") && !deleting {
		base := part.DeepCopy()
		meta.RemoveStatusCondition(&part.Status.Conditions, "CleanupBlocked")
		if err := p.Status().Patch(ctx, part, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
			return true, ctrl.Result{}, err
		}
	}
	return false, ctrl.Result{}, nil
}
