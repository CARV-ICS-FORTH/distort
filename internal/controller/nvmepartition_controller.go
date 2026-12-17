/*
Copyright 2026, FORTH-ICS.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	storagev1alpha1 "distort/api/v1alpha1"
	"distort/internal/capacity"
	"distort/internal/placementauth"
	"distort/internal/rdmahealth"
)

// NVMePartitionReconciler reconciles a NVMePartition object
type NVMePartitionReconciler struct {
	client.Client
	APIReader client.Reader
	Scheme    *runtime.Scheme
}

type placementCandidate struct {
	key       client.ObjectKey
	serial    string
	freeBytes int64
}

func (r *NVMePartitionReconciler) reader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

func deviceCanHostPartition(device *storagev1alpha1.NVMeDevice, partition *storagev1alpha1.NVMePartition) bool {
	if !device.DeletionTimestamp.IsZero() || device.Status.State != storagev1alpha1.NVMeDeviceStateClaimed || device.Status.ClaimRef == nil {
		return false
	}
	backend := placementauth.Backend(partition)
	return device.Status.ActiveBackend == "" || device.Status.ActiveBackend == backend
}

func inventoryIsReady(node *storagev1alpha1.RDMAStorageNode) bool {
	condition := meta.FindStatusCondition(node.Status.Conditions, storagev1alpha1.NVMeInventoryReadyCondition)
	return condition != nil && condition.Status == metav1.ConditionTrue
}

func liveClaimOwnsDevice(
	ctx context.Context,
	reader client.Reader,
	device *storagev1alpha1.NVMeDevice,
) (bool, error) {
	ref := device.Status.ClaimRef
	if ref == nil || ref.Namespace == "" || ref.Name == "" || ref.UID == "" {
		return false, nil
	}
	var claim storagev1alpha1.NVMeDeviceClaim
	key := client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}
	if err := reader.Get(ctx, key, &claim); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	return claim.UID == ref.UID && claim.DeletionTimestamp.IsZero() && claim.Status.Active &&
		claim.Status.MatchedDevice == device.Name && claim.Status.NodeName == device.Spec.NodeName &&
		claim.Spec.SerialNumber == device.Spec.SerialNumber, nil
}

func (r *NVMePartitionReconciler) placementCandidates(
	ctx context.Context,
	partition *storagev1alpha1.NVMePartition,
	requestedBytes int64,
) ([]placementCandidate, error) {
	reader := r.reader()
	var devices storagev1alpha1.NVMeDeviceList
	if err := reader.List(ctx, &devices); err != nil {
		return nil, err
	}
	var partitions storagev1alpha1.NVMePartitionList
	if err := reader.List(ctx, &partitions); err != nil {
		return nil, err
	}
	var rdmaNodes storagev1alpha1.RDMAStorageNodeList
	if err := reader.List(ctx, &rdmaNodes); err != nil {
		return nil, err
	}
	readyNodes := make(map[string]struct{}, len(rdmaNodes.Items))
	for i := range rdmaNodes.Items {
		if err := rdmahealth.Validate(&rdmaNodes.Items[i], time.Now()); err == nil && inventoryIsReady(&rdmaNodes.Items[i]) {
			readyNodes[rdmaNodes.Items[i].Spec.NodeName] = struct{}{}
		}
	}

	candidates := make([]placementCandidate, 0, len(devices.Items))
	for i := range devices.Items {
		device := &devices.Items[i]
		if _, ready := readyNodes[device.Spec.NodeName]; !ready {
			continue
		}
		if !deviceCanHostPartition(device, partition) {
			continue
		}
		owned, err := liveClaimOwnsDevice(ctx, reader, device)
		if err != nil {
			return nil, err
		}
		if !owned {
			continue
		}
		usage, err := inspectUsage(device, partitions.Items)
		if err != nil {
			return nil, err
		}
		if usage.permits(device, placementauth.Backend(partition), requestedBytes) {
			candidates = append(candidates, placementCandidate{
				key:       client.ObjectKeyFromObject(device),
				serial:    device.Spec.SerialNumber,
				freeBytes: device.Spec.TotalCapacity.Value() - usage.used,
			})
		}
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].freeBytes == candidates[j].freeBytes {
			return candidates[i].key.String() < candidates[j].key.String()
		}
		return candidates[i].freeBytes > candidates[j].freeBytes
	})
	return candidates, nil
}

// A pin is written with the partition's resourceVersion. Only one candidate can
// win. Its device write is valid at exactly the pinned version, even if a
// delayed manager resumes after the pin has been retired.
func (r *NVMePartitionReconciler) setIntent(ctx context.Context, p *storagev1alpha1.NVMePartition, intent *storagev1alpha1.ReservationIntent) error {
	base := p.DeepCopy()
	p.Status.ReservationIntent = intent
	p.Status.PlacementFingerprint = ""
	meta.RemoveStatusCondition(&p.Status.Conditions, placementauth.ConditionType)
	if err := r.Status().Patch(ctx, p, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
		return err
	}
	if intent != nil && (p.Status.ReservationIntent == nil || *p.Status.ReservationIntent != *intent) {
		return fmt.Errorf("reservation intent was not persisted, verify the NVMePartition CRD")
	}
	return nil
}

func (r *NVMePartitionReconciler) ready(ctx context.Context, d *storagev1alpha1.NVMeDevice) (bool, error) {
	var node storagev1alpha1.RDMAStorageNode
	if err := r.reader().Get(ctx, client.ObjectKey{Name: d.Spec.NodeName}, &node); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	return rdmahealth.Validate(&node, time.Now()) == nil && inventoryIsReady(&node), nil
}

func (r *NVMePartitionReconciler) admit(ctx context.Context, p *storagev1alpha1.NVMePartition, d *storagev1alpha1.NVMeDevice) (bool, error) {
	if !deviceCanHostPartition(d, p) {
		return false, nil
	}
	if owned, err := liveClaimOwnsDevice(ctx, r.reader(), d); err != nil || !owned {
		return false, err
	}
	if ready, err := r.ready(ctx, d); err != nil || !ready {
		return false, err
	}
	var partitions storagev1alpha1.NVMePartitionList
	if err := r.reader().List(ctx, &partitions); err != nil {
		return false, err
	}
	usage, err := inspectUsage(d, partitions.Items)
	if err != nil {
		return false, err
	}
	entry, err := placementauth.Reservation(p, d)
	if err != nil || !usage.permits(d, entry.Backend, entry.Bytes) {
		return false, err
	}
	intent := &storagev1alpha1.ReservationIntent{DeviceName: d.Name, DeviceUID: string(d.UID), DeviceVersion: d.ResourceVersion}
	if p.Status.ReservationIntent == nil {
		if err := r.setIntent(ctx, p, intent); err != nil {
			return false, err
		}
	} else if *intent != *p.Status.ReservationIntent {
		return false, fmt.Errorf("stale reservation intent for partition %s", p.Name)
	}
	base := d.DeepCopy()
	d.Status.Reservations = append(d.Status.Reservations, usage.seed...)
	d.Status.Reservations = append(d.Status.Reservations, entry)
	d.Status.FreeCapacity = *resource.NewQuantity(d.Spec.TotalCapacity.Value()-usage.used-entry.Bytes, resource.BinarySI)
	if err := r.Status().Patch(ctx, d, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
		return false, err
	}
	if !slices.Contains(d.Status.Reservations, entry) {
		return false, fmt.Errorf("reservation was not persisted, verify the NVMeDevice CRD")
	}
	return true, nil
}

// Revoke any in-flight authorization by changing the partition version before
// removing a pending entry. An assigned partition never reaches this path.
func (r *NVMePartitionReconciler) withdraw(ctx context.Context, p *storagev1alpha1.NVMePartition, d *storagev1alpha1.NVMeDevice, index int) error {
	pin := *p.Status.ReservationIntent
	if !pin.Cancelling {
		pin.Cancelling = true
		if err := r.setIntent(ctx, p, &pin); err != nil {
			return err
		}
	}
	base := d.DeepCopy()
	d.Status.Reservations = slices.Delete(d.Status.Reservations, index, index+1)
	if err := r.Status().Patch(ctx, d, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
		return err
	}
	return r.setIntent(ctx, p, nil)
}

func (r *NVMePartitionReconciler) publish(ctx context.Context, p *storagev1alpha1.NVMePartition, d *storagev1alpha1.NVMeDevice) (bool, error) {
	selection := p.Spec
	selection.NodeName = d.Spec.NodeName
	selection.ParentDeviceSerialNumber = d.Spec.SerialNumber
	selection.ClaimRef = d.Status.ClaimRef.DeepCopy()
	projected := p.DeepCopy()
	projected.Spec = selection
	if err := placementauth.VerifyReservation(projected, d); err != nil {
		return false, err
	}
	base := p.DeepCopy()
	p.Status.PlacementFingerprint = placementauth.Fingerprint(p.UID, selection.NodeName, selection.ParentDeviceSerialNumber, selection.ClaimRef)
	meta.SetStatusCondition(&p.Status.Conditions, metav1.Condition{
		Type: placementauth.ConditionType, Status: metav1.ConditionTrue, ObservedGeneration: p.Generation + 1,
		Reason: "ManagerSelectedPlacement", Message: "The management controller reserved this exact device and claim placement",
	})
	if err := r.Status().Patch(ctx, p, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
		return false, err
	}
	p.Spec = selection
	if err := r.Update(ctx, p); err != nil {
		return false, err
	}
	return true, nil
}

func (r *NVMePartitionReconciler) complete(ctx context.Context, p *storagev1alpha1.NVMePartition) (bool, error) {
	pin := p.Status.ReservationIntent
	var d storagev1alpha1.NVMeDevice
	err := r.reader().Get(ctx, client.ObjectKey{Name: pin.DeviceName}, &d)
	if apierrors.IsNotFound(err) || (err == nil && string(d.UID) != pin.DeviceUID) {
		return false, r.setIntent(ctx, p, nil)
	}
	if err != nil {
		return false, err
	}
	index := slices.IndexFunc(d.Status.Reservations, func(e storagev1alpha1.DeviceReservation) bool { return e.PartitionUID == string(p.UID) })
	if index < 0 {
		// Once the version changes a late admission against it must conflict.
		if d.ResourceVersion != pin.DeviceVersion {
			return false, r.setIntent(ctx, p, nil)
		}
		if pin.Cancelling {
			return false, fmt.Errorf("inconsistent withdrawal for partition %s", p.Name)
		}
		ok, err := r.admit(ctx, p, &d)
		if !ok || err != nil {
			return false, err
		}
		return r.complete(ctx, p)
	}
	owned, err := liveClaimOwnsDevice(ctx, r.reader(), &d)
	if err != nil {
		return false, err
	}
	expected, identityErr := placementauth.Reservation(p, &d)
	if pin.Cancelling || !owned || !deviceCanHostPartition(&d, p) || identityErr != nil || d.Status.Reservations[index] != expected {
		return false, r.withdraw(ctx, p, &d, index)
	}
	if ready, err := r.ready(ctx, &d); err != nil || !ready {
		return false, err
	}
	return r.publish(ctx, p, &d)
}

func (r *NVMePartitionReconciler) place(ctx context.Context, p *storagev1alpha1.NVMePartition) (bool, error) {
	if p.Spec.NodeName != "" || !p.DeletionTimestamp.IsZero() {
		return true, nil
	}
	if p.Status.ReservationIntent != nil {
		return r.complete(ctx, p)
	}
	requested, err := capacity.RoundUp(p.Spec.Size.Value())
	if err != nil {
		return false, err
	}
	candidates, err := r.placementCandidates(ctx, p, requested)
	if err != nil {
		return false, err
	}
	for _, candidate := range candidates {
		var d storagev1alpha1.NVMeDevice
		if err := r.reader().Get(ctx, candidate.key, &d); err != nil {
			return false, client.IgnoreNotFound(err)
		}
		if d.Spec.SerialNumber != candidate.serial {
			continue
		}
		ok, err := r.admit(ctx, p, &d)
		if err != nil {
			return false, err
		}
		if ok {
			return r.complete(ctx, p)
		}
	}
	return false, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *NVMePartitionReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&storagev1alpha1.NVMePartition{}).
		Named("nvmepartition").
		Complete(r)
}

// +kubebuilder:rbac:groups=storage.distort.io,resources=nvmepartitions,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=storage.distort.io,resources=nvmepartitions/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=storage.distort.io,resources=nvmepartitions/finalizers,verbs=update
// +kubebuilder:rbac:groups=storage.distort.io,resources=rdmastoragenodes,verbs=get;list;watch
// +kubebuilder:rbac:groups=storage.distort.io,resources=nvmedevices,verbs=get;list;watch
// +kubebuilder:rbac:groups=storage.distort.io,resources=nvmedeviceclaims,verbs=get;list;watch

// Reconcile assigns unassigned NVMePartitions to optimal RDMAStorageNodes based on available free capacity.
func (r *NVMePartitionReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	done := false
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var p storagev1alpha1.NVMePartition
		if err := r.reader().Get(ctx, req.NamespacedName, &p); err != nil {
			return err
		}
		var err error
		done, err = r.place(ctx, &p)
		return err
	})
	if err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !done {
		logf.FromContext(ctx).V(1).Info("Waiting for compatible NVMeDevice capacity", "partition", req.NamespacedName)
		return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
	}
	return ctrl.Result{}, nil
}
