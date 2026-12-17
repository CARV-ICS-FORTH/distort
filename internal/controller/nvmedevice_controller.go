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
	"slices"

	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	storagev1alpha1 "distort/api/v1alpha1"
)

// NVMeDeviceReconciler reconciles a NVMeDevice object
type NVMeDeviceReconciler struct {
	client.Client
	APIReader client.Reader
	Scheme    *runtime.Scheme
}

// +kubebuilder:rbac:groups=storage.distort.io,resources=nvmedevices,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=storage.distort.io,resources=nvmedevices/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=storage.distort.io,resources=nvmedevices/finalizers,verbs=update
// +kubebuilder:rbac:groups=storage.distort.io,resources=nvmepartitions,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch

// Reconcile reads the device BEFORE the uncached partition list. A reservation
// can be collected only after the UID disappears (including cleanup finalizers).
// A concurrent admission changes the device version and fences this entire write.
func (r *NVMeDeviceReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := logf.FromContext(ctx)

	var device storagev1alpha1.NVMeDevice
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	if err := reader.Get(ctx, req.NamespacedName, &device); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	var partitionList storagev1alpha1.NVMePartitionList
	if err := reader.List(ctx, &partitionList); err != nil {
		logger.Error(err, "Unable to list NVMePartitions for free capacity calculation")
		return ctrl.Result{}, err
	}

	base := device.DeepCopy()
	live := make(map[string]bool, len(partitionList.Items))
	for i := range partitionList.Items {
		live[string(partitionList.Items[i].UID)] = true
	}
	device.Status.Reservations = slices.DeleteFunc(device.Status.Reservations, func(e storagev1alpha1.DeviceReservation) bool { return !live[e.PartitionUID] })
	usage, err := inspectUsage(&device, partitionList.Items)
	if err != nil {
		return ctrl.Result{}, err
	}
	free := device.Spec.TotalCapacity.Value() - usage.used
	if !usage.blocked && free >= 0 && len(device.Status.Reservations)+len(usage.seed) <= storagev1alpha1.MaxDeviceReservations {
		device.Status.Reservations = append(device.Status.Reservations, usage.seed...)
	}
	device.Status.FreeCapacity = *resource.NewQuantity(max(free, 0), resource.BinarySI)
	if device.Status.FreeCapacity.Cmp(base.Status.FreeCapacity) != 0 || !slices.Equal(device.Status.Reservations, base.Status.Reservations) {
		if err := r.Status().Patch(ctx, &device, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
			return ctrl.Result{}, err
		}
	}

	return ctrl.Result{}, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *NVMeDeviceReconciler) SetupWithManager(mgr ctrl.Manager) error {
	// Map changes in NVMePartition to the corresponding NVMeDevice parent
	mapFn := func(ctx context.Context, obj client.Object) []reconcile.Request {
		partition, ok := obj.(*storagev1alpha1.NVMePartition)
		if !ok {
			return nil
		}
		if pin := partition.Status.ReservationIntent; pin != nil {
			return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: pin.DeviceName}}}
		}
		if partition.Spec.ParentDeviceSerialNumber == "" {
			return nil
		}
		var deviceList storagev1alpha1.NVMeDeviceList
		if err := r.List(ctx, &deviceList); err == nil {
			for _, dev := range deviceList.Items {
				if dev.Spec.SerialNumber == partition.Spec.ParentDeviceSerialNumber {
					return []reconcile.Request{
						{NamespacedName: types.NamespacedName{Name: dev.Name, Namespace: dev.Namespace}},
					}
				}
			}
		}
		return nil
	}

	return ctrl.NewControllerManagedBy(mgr).
		For(&storagev1alpha1.NVMeDevice{}).
		Watches(
			&storagev1alpha1.NVMePartition{},
			handler.EnqueueRequestsFromMapFunc(mapFn),
		).
		Named("nvmedevice").
		Complete(r)
}
