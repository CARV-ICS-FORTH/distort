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
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	storagev1alpha1 "distort/api/v1alpha1"
	"distort/internal/agent/plugins"
	"distort/internal/placementauth"
	"distort/internal/rdmahealth"
	"distort/internal/recovery"
	"distort/internal/volumeidentity"

	corev1 "k8s.io/api/core/v1"
)

type conflictOnceClient struct {
	client.Client
	conflicts atomic.Int32
}

func (c *conflictOnceClient) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if _, ok := obj.(*storagev1alpha1.NVMePartition); ok && c.conflicts.CompareAndSwap(0, 1) {
		return apierrors.NewConflict(
			schema.GroupResource{Group: "storage.distort.io", Resource: "nvmepartitions"},
			obj.GetName(),
			errors.New("injected update conflict"),
		)
	}
	return c.Client.Update(ctx, obj, opts...)
}

type listRejectingClient struct {
	client.Client
}

func (c *listRejectingClient) List(context.Context, client.ObjectList, ...client.ListOption) error {
	return errors.New("cached list must not be used for placement")
}

// Pause after the uncached admission read, before either manager can write.
// The second list follows the initial ranking pass.
type admissionBarrier struct {
	client.Reader
	reads   int
	ready   chan<- int
	release chan struct{}
	index   int
}

func (b *admissionBarrier) List(ctx context.Context, obj client.ObjectList, opts ...client.ListOption) error {
	if err := b.Reader.List(ctx, obj, opts...); err != nil {
		return err
	}
	if _, ok := obj.(*storagev1alpha1.NVMePartitionList); ok {
		b.reads++
		if b.reads == 2 {
			b.ready <- b.index
			select {
			case <-b.release:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	return nil
}

// Simulate leadership loss after the API server commits a write, before the
// caller receives a reply. Restart with an independent, uncached client.
type interruptedManager struct {
	client.Client
	stop, writes int
}

var errLostReply = errors.New("lost reservation write reply")

func (m *interruptedManager) after(err error) error {
	if err != nil {
		return err
	}
	m.writes++
	if m.writes == m.stop {
		return errLostReply
	}
	return nil
}

func (m *interruptedManager) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	return m.after(m.Client.Update(ctx, obj, opts...))
}

func (m *interruptedManager) Status() client.SubResourceWriter {
	return interruptedStatus{SubResourceWriter: m.Client.Status(), manager: m}
}

type interruptedStatus struct {
	client.SubResourceWriter
	manager *interruptedManager
}

func (w interruptedStatus) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
	return w.manager.after(w.SubResourceWriter.Patch(ctx, obj, patch, opts...))
}

var _ = Describe("NVMePartition placement", func() {
	const (
		namespace           = "default"
		placementSuiteLabel = "placement"
	)
	ctx := context.Background()
	var reconciler *NVMePartitionReconciler

	BeforeEach(func() {
		reconciler = &NVMePartitionReconciler{
			Client:    k8sClient,
			APIReader: k8sClient,
			Scheme:    k8sClient.Scheme(),
		}
	})

	AfterEach(func() {
		var partitions storagev1alpha1.NVMePartitionList
		Expect(k8sClient.List(ctx, &partitions, client.InNamespace(namespace))).To(Succeed())
		for i := range partitions.Items {
			if partitions.Items[i].Labels["test.distort.io/suite"] == placementSuiteLabel {
				_ = k8sClient.Delete(ctx, &partitions.Items[i])
			}
		}
		var devices storagev1alpha1.NVMeDeviceList
		Expect(k8sClient.List(ctx, &devices)).To(Succeed())
		for i := range devices.Items {
			if devices.Items[i].Labels["test.distort.io/suite"] == placementSuiteLabel {
				_ = k8sClient.Delete(ctx, &devices.Items[i])
			}
		}
		var claims storagev1alpha1.NVMeDeviceClaimList
		Expect(k8sClient.List(ctx, &claims, client.InNamespace(namespace))).To(Succeed())
		for i := range claims.Items {
			if claims.Items[i].Labels["test.distort.io/suite"] == placementSuiteLabel {
				claims.Items[i].Finalizers = nil
				_ = k8sClient.Update(ctx, &claims.Items[i])
				_ = k8sClient.Delete(ctx, &claims.Items[i])
			}
		}
		var rdmaNodes storagev1alpha1.RDMAStorageNodeList
		Expect(k8sClient.List(ctx, &rdmaNodes)).To(Succeed())
		for i := range rdmaNodes.Items {
			if rdmaNodes.Items[i].Labels["test.distort.io/suite"] == placementSuiteLabel {
				_ = k8sClient.Delete(ctx, &rdmaNodes.Items[i])
			}
		}
	})

	createDeviceWithTotal := func(name, node, serial, total, free, backend string, state storagev1alpha1.NVMeDeviceState) {
		var rdmaNode storagev1alpha1.RDMAStorageNode
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: node}, &rdmaNode); apierrors.IsNotFound(err) {
			rdmaNode = storagev1alpha1.RDMAStorageNode{
				ObjectMeta: metav1.ObjectMeta{Name: node, Labels: map[string]string{"test.distort.io/suite": placementSuiteLabel}},
				Spec: storagev1alpha1.RDMAStorageNodeSpec{
					NodeName: node, RDMAIP: "192.0.2.10", Transport: storagev1alpha1.RDMATransportRoCEv2,
				},
			}
			Expect(k8sClient.Create(ctx, &rdmaNode)).To(Succeed())
			rdmaNode.Status.LastHeartbeatTime = metav1.NewTime(time.Now())
			meta.SetStatusCondition(&rdmaNode.Status.Conditions, metav1.Condition{
				Type: rdmahealth.ReadyCondition, Status: metav1.ConditionTrue, ObservedGeneration: rdmaNode.Generation, Reason: "TestReady", Message: "Test RDMA endpoint is ready",
			})
			meta.SetStatusCondition(&rdmaNode.Status.Conditions, metav1.Condition{
				Type: storagev1alpha1.NVMeInventoryReadyCondition, Status: metav1.ConditionTrue,
				ObservedGeneration: rdmaNode.Generation, Reason: "TestInventoryReady", Message: "Test NVMe inventory is fresh",
			})
			Expect(k8sClient.Status().Update(ctx, &rdmaNode)).To(Succeed())
		}
		device := &storagev1alpha1.NVMeDevice{
			ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"test.distort.io/suite": placementSuiteLabel}},
			Spec: storagev1alpha1.NVMeDeviceSpec{
				NodeName:      node,
				PCIAddress:    "0000:01:00.0",
				SerialNumber:  serial,
				TotalCapacity: resource.MustParse(total),
			},
		}
		Expect(k8sClient.Create(ctx, device)).To(Succeed())
		device.Status.State = state
		device.Status.FreeCapacity = resource.MustParse(free)
		device.Status.ActiveBackend = backend
		if state == storagev1alpha1.NVMeDeviceStateClaimed {
			claim := &storagev1alpha1.NVMeDeviceClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: name + "-claim", Namespace: namespace,
					Labels: map[string]string{"test.distort.io/suite": placementSuiteLabel},
				},
				Spec: storagev1alpha1.NVMeDeviceClaimSpec{SerialNumber: serial},
			}
			Expect(k8sClient.Create(ctx, claim)).To(Succeed())
			claim.Status.Active = true
			claim.Status.MatchedDevice = name
			claim.Status.NodeName = node
			Expect(k8sClient.Status().Update(ctx, claim)).To(Succeed())
			device.Status.ClaimRef = &storagev1alpha1.NVMeDeviceClaimReference{
				Namespace: namespace,
				Name:      claim.Name,
				UID:       claim.UID,
			}
		}
		Expect(k8sClient.Status().Update(ctx, device)).To(Succeed())
	}
	createDevice := func(name, node, serial, free, backend string, state storagev1alpha1.NVMeDeviceState) {
		createDeviceWithTotal(name, node, serial, "10Gi", free, backend, state)
	}

	createPartition := func(name, size, backend string) {
		partition := &storagev1alpha1.NVMePartition{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: namespace,
				Labels:    map[string]string{"test.distort.io/suite": placementSuiteLabel},
			},
			Spec: storagev1alpha1.NVMePartitionSpec{Size: resource.MustParse(size), TargetBackend: backend},
		}
		Expect(k8sClient.Create(ctx, partition)).To(Succeed())
	}
	createAssignedPartition := func(name, size, node, serial string, finalizers []string) {
		partition := &storagev1alpha1.NVMePartition{
			ObjectMeta: metav1.ObjectMeta{
				Name:       name,
				Namespace:  namespace,
				Labels:     map[string]string{"test.distort.io/suite": placementSuiteLabel},
				Finalizers: finalizers,
			},
			Spec: storagev1alpha1.NVMePartitionSpec{
				Size:                     resource.MustParse(size),
				NodeName:                 node,
				ParentDeviceSerialNumber: serial,
				ClaimRef: &storagev1alpha1.NVMeDeviceClaimReference{
					Namespace: namespace,
					Name:      "placement-claim",
					UID:       types.UID("placement-claim-uid"),
				},
			},
		}
		Expect(k8sClient.Create(ctx, partition)).To(Succeed())
	}

	reconcilePartition := func(name string) (reconcile.Result, error) {
		return reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: name, Namespace: namespace}})
	}

	It("preserves allocation phases and rejects changed storage identities", Label("F27", "F26"), func() {
		const kernelBackend = "kernel"
		for _, backend := range []string{kernelBackend, "spdk"} {
			key := client.ObjectKey{Namespace: namespace, Name: "f27-" + backend}
			createPartition(key.Name, "64Mi", backend)
			var part storagev1alpha1.NVMePartition
			Expect(k8sClient.Get(ctx, key, &part)).To(Succeed())
			part.Status.InitializationRequired = true
			for _, phase := range []string{"Planned", "Preparing", "Creating", "Verified", "Initializing", "Initialized", "Publishing"} {
				if phase == "Initializing" {
					skip := part.DeepCopy()
					skip.Status.AllocationPhase = "Publishing"
					Expect(apierrors.IsInvalid(k8sClient.Status().Update(ctx, skip))).To(BeTrue())
				}
				if phase == "Initialized" {
					early := part.DeepCopy()
					early.Status.NQN = "premature"
					Expect(apierrors.IsInvalid(k8sClient.Status().Update(ctx, early))).To(BeTrue())
					early = part.DeepCopy()
					early.Status.AllocationPhase = phase
					Expect(apierrors.IsInvalid(k8sClient.Status().Update(ctx, early))).To(BeTrue())
					part.Status.InitializationDurationMillis = 123
				}
				part.Status.AllocationPhase = phase
				if phase == "Creating" {
					if backend == kernelBackend {
						part.Status.KernelDiskUUID = "disk-guid"
						part.Status.KernelStartBytes = 1 << 20
						part.Status.KernelEndBytes = (65 << 20) - 1
					} else {
						part.Status.SPDKBaseBdev = "diskn1"
						part.Status.SPDKLvstoreUUID = "store-uuid"
					}
				}
				if phase == "Verified" {
					part.Status.AllocatedCapacity = resource.MustParse("64Mi")
					if backend == kernelBackend {
						part.Status.KernelPartitionUUID = "partition-guid"
					} else {
						part.Status.SPDKLvolUUID = "lvol-uuid"
					}
				}
				Expect(k8sClient.Status().Update(ctx, &part)).To(Succeed())
				var current storagev1alpha1.NVMePartition
				Expect(k8sClient.Get(ctx, key, &current)).To(Succeed())
				Expect(current.Status.AllocationPhase).To(Equal(phase))
				part = current
			}
			reset := part.DeepCopy()
			reset.Status.InitializationRequired = false
			Expect(apierrors.IsInvalid(k8sClient.Status().Update(ctx, reset))).To(BeTrue())
			reset = part.DeepCopy()
			reset.Status.AllocationPhase = "Planned"
			Expect(apierrors.IsInvalid(k8sClient.Status().Update(ctx, reset))).To(BeTrue())
			resized := part.DeepCopy()
			resized.Status.AllocatedCapacity = resource.MustParse("128Mi")
			Expect(apierrors.IsInvalid(k8sClient.Status().Update(ctx, resized))).To(BeTrue())
			cleared := part.DeepCopy()
			cleared.Status.KernelStartBytes = 0
			cleared.Status.SPDKLvstoreUUID = ""
			Expect(apierrors.IsInvalid(k8sClient.Status().Update(ctx, cleared))).To(BeTrue())
			if backend == kernelBackend {
				Expect(part.Status.KernelPartitionUUID).To(Equal("partition-guid"))
				changed := part.DeepCopy()
				changed.Status.KernelStartBytes += 512
				Expect(apierrors.IsInvalid(k8sClient.Status().Update(ctx, changed))).To(BeTrue())
				part.Status.KernelPartitionUUID = "different-guid"
			} else {
				Expect(part.Status.SPDKLvolUUID).To(Equal("lvol-uuid"))
				part.Status.SPDKLvolUUID = "replacement-uuid"
			}
			Expect(apierrors.IsInvalid(k8sClient.Status().Update(ctx, &part))).To(BeTrue())
		}
	})

	It("chooses the claimed compatible device with the most free capacity", func() {
		createDeviceWithTotal("placement-small", "node-small", "serial-small", "3Gi", "3Gi", "", storagev1alpha1.NVMeDeviceStateClaimed)
		createDeviceWithTotal("placement-large", "node-large", "serial-large", "8Gi", "8Gi", "spdk", storagev1alpha1.NVMeDeviceStateClaimed)
		createDeviceWithTotal("placement-available", "node-available", "serial-available", "10Gi", "10Gi", "", storagev1alpha1.NVMeDeviceStateAvailable)
		createDeviceWithTotal("placement-kernel", "node-kernel", "serial-kernel", "9Gi", "9Gi", "kernel", storagev1alpha1.NVMeDeviceStateClaimed)
		createPartition("placement-request", "2Gi", "spdk")

		result, err := reconcilePartition("placement-request")
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(BeZero())

		var actual storagev1alpha1.NVMePartition
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "placement-request", Namespace: namespace}, &actual)).To(Succeed())
		Expect(actual.Spec.NodeName).To(Equal("node-large"))
		Expect(actual.Spec.ParentDeviceSerialNumber).To(Equal("serial-large"))
		var claim storagev1alpha1.NVMeDeviceClaim
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "placement-large-claim", Namespace: namespace}, &claim)).To(Succeed())
		Expect(actual.Spec.ClaimRef).To(Equal(&storagev1alpha1.NVMeDeviceClaimReference{
			Namespace: namespace, Name: claim.Name, UID: claim.UID,
		}))
		Expect(placementauth.IsAuthorized(&actual)).To(BeTrue())
	})

	It("requeues without mutating when no claimed device has enough capacity", func() {
		createDeviceWithTotal("placement-small", "node-small", "serial-small", "1Gi", "1Gi", "", storagev1alpha1.NVMeDeviceStateClaimed)
		createPartition("placement-request", "2Gi", "spdk")

		result, err := reconcilePartition("placement-request")
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).NotTo(BeZero())

		var actual storagev1alpha1.NVMePartition
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "placement-request", Namespace: namespace}, &actual)).To(Succeed())
		Expect(actual.Spec.NodeName).To(BeEmpty())
		Expect(actual.Spec.ParentDeviceSerialNumber).To(BeEmpty())
		Expect(actual.Spec.ClaimRef).To(BeNil())
	})

	It("does not place storage on a node with a stale RDMA heartbeat", func() {
		createDevice("placement-stale-rdma", "node-stale-rdma", "serial-stale-rdma", "10Gi", "", storagev1alpha1.NVMeDeviceStateClaimed)
		var rdmaNode storagev1alpha1.RDMAStorageNode
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "node-stale-rdma"}, &rdmaNode)).To(Succeed())
		rdmaNode.Status.LastHeartbeatTime = metav1.NewTime(time.Now().Add(-2 * rdmahealth.FreshnessWindow))
		Expect(k8sClient.Status().Update(ctx, &rdmaNode)).To(Succeed())
		createPartition("placement-request", "1Gi", "spdk")

		result, err := reconcilePartition("placement-request")
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).NotTo(BeZero())
		var actual storagev1alpha1.NVMePartition
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "placement-request", Namespace: namespace}, &actual)).To(Succeed())
		Expect(actual.Spec.NodeName).To(BeEmpty())
	})

	It("does not place storage on a node with a materially future RDMA heartbeat", func() {
		createDevice("placement-future-rdma", "node-future-rdma", "serial-future-rdma", "10Gi", "", storagev1alpha1.NVMeDeviceStateClaimed)
		var rdmaNode storagev1alpha1.RDMAStorageNode
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "node-future-rdma"}, &rdmaNode)).To(Succeed())
		rdmaNode.Status.LastHeartbeatTime = metav1.NewTime(time.Now().Add(time.Hour))
		Expect(k8sClient.Status().Update(ctx, &rdmaNode)).To(Succeed())
		createPartition("placement-request", "1Gi", "spdk")

		result, err := reconcilePartition("placement-request")
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).NotTo(BeZero())
		var actual storagev1alpha1.NVMePartition
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "placement-request", Namespace: namespace}, &actual)).To(Succeed())
		Expect(actual.Spec.NodeName).To(BeEmpty())
	})

	It("does not place storage while NVMe inventory discovery is degraded", func() {
		createDevice("placement-stale-inventory", "node-stale-inventory", "serial-stale-inventory", "10Gi", "", storagev1alpha1.NVMeDeviceStateClaimed)
		var rdmaNode storagev1alpha1.RDMAStorageNode
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "node-stale-inventory"}, &rdmaNode)).To(Succeed())
		meta.SetStatusCondition(&rdmaNode.Status.Conditions, metav1.Condition{
			Type: storagev1alpha1.NVMeInventoryReadyCondition, Status: metav1.ConditionFalse,
			Reason: "TestDiscoveryFailed", Message: "One inventory source failed",
		})
		Expect(k8sClient.Status().Update(ctx, &rdmaNode)).To(Succeed())
		createPartition("placement-request", "1Gi", "spdk")

		result, err := reconcilePartition("placement-request")
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).NotTo(BeZero())
		var actual storagev1alpha1.NVMePartition
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "placement-request", Namespace: namespace}, &actual)).To(Succeed())
		Expect(actual.Spec.NodeName).To(BeEmpty())
	})

	It("waits for a complete current inventory before reserving space", Label("B22"), func() {
		createDevice("publication-disk", "publication-node", "serial-publication", "10Gi", "", storagev1alpha1.NVMeDeviceStateClaimed)
		createPartition("placement-request", "1Gi", "spdk")
		var node storagev1alpha1.RDMAStorageNode
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "publication-node"}, &node)).To(Succeed())
		checkPlacement := func(allowed bool) {
			GinkgoHelper()
			Expect(k8sClient.Status().Update(ctx, &node)).To(Succeed())
			result, err := reconcilePartition("placement-request")
			Expect(err).NotTo(HaveOccurred())
			var part storagev1alpha1.NVMePartition
			var disk storagev1alpha1.NVMeDevice
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "placement-request", Namespace: namespace}, &part)).To(Succeed())
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "publication-disk"}, &disk)).To(Succeed())
			if allowed {
				Expect(part.Spec.NodeName).To(Equal(node.Name))
				Expect(disk.Status.Reservations).To(HaveLen(1))
				return
			}
			Expect(result.RequeueAfter).To(BeNumerically(">", 0))
			Expect(part.Spec.NodeName).To(BeEmpty())
			Expect(part.Status.ReservationIntent).To(BeNil())
			Expect(disk.Status.Reservations).To(BeEmpty())
		}
		inventory := meta.FindStatusCondition(node.Status.Conditions, storagev1alpha1.NVMeInventoryReadyCondition)
		inventory.Status, inventory.Reason = metav1.ConditionFalse, "NVMePublicationFailed"
		checkPlacement(false)

		node.Spec.LinkSpeed = "100Gbps"
		Expect(k8sClient.Update(ctx, &node)).To(Succeed())
		meta.FindStatusCondition(node.Status.Conditions, rdmahealth.ReadyCondition).ObservedGeneration = node.Generation
		inventory = meta.FindStatusCondition(node.Status.Conditions, storagev1alpha1.NVMeInventoryReadyCondition)
		inventory.Status, inventory.Reason = metav1.ConditionTrue, "TestInventoryReady"
		Expect(inventory.ObservedGeneration).To(BeNumerically("<", node.Generation))
		checkPlacement(false)
		meta.FindStatusCondition(node.Status.Conditions, storagev1alpha1.NVMeInventoryReadyCondition).ObservedGeneration = node.Generation
		checkPlacement(true)
	})

	It("does not trust a device whose referenced live claim is inactive", func() {
		createDevice("placement-inactive-claim", "node-inactive-claim", "serial-inactive-claim", "10Gi", "", storagev1alpha1.NVMeDeviceStateClaimed)
		var claim storagev1alpha1.NVMeDeviceClaim
		claimKey := types.NamespacedName{Name: "placement-inactive-claim-claim", Namespace: namespace}
		Expect(k8sClient.Get(ctx, claimKey, &claim)).To(Succeed())
		claim.Status.Active = false
		Expect(k8sClient.Status().Update(ctx, &claim)).To(Succeed())
		createPartition("placement-request", "1Gi", "spdk")

		result, err := reconcilePartition("placement-request")
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).NotTo(BeZero())
		var actual storagev1alpha1.NVMePartition
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "placement-request", Namespace: namespace}, &actual)).To(Succeed())
		Expect(actual.Spec.NodeName).To(BeEmpty())
	})

	It("does not trust stale device ownership after the referenced claim is deleted", func() {
		createDevice("placement-missing-claim", "node-missing-claim", "serial-missing-claim", "10Gi", "", storagev1alpha1.NVMeDeviceStateClaimed)
		var claim storagev1alpha1.NVMeDeviceClaim
		claimKey := types.NamespacedName{Name: "placement-missing-claim-claim", Namespace: namespace}
		Expect(k8sClient.Get(ctx, claimKey, &claim)).To(Succeed())
		Expect(k8sClient.Delete(ctx, &claim)).To(Succeed())
		createPartition("placement-request", "1Gi", "spdk")

		result, err := reconcilePartition("placement-request")
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).NotTo(BeZero())
		var actual storagev1alpha1.NVMePartition
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "placement-request", Namespace: namespace}, &actual)).To(Succeed())
		Expect(actual.Spec.NodeName).To(BeEmpty())
	})

	It("reserves the upward-rounded allocation size", func() {
		createDeviceWithTotal("placement-rounded", "node-rounded", "serial-rounded", "1048577", "1048577", "", storagev1alpha1.NVMeDeviceStateClaimed)
		createPartition("placement-request", "1048577", "spdk")

		result, err := reconcilePartition("placement-request")
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).NotTo(BeZero())

		var actual storagev1alpha1.NVMePartition
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "placement-request", Namespace: namespace}, &actual)).To(Succeed())
		Expect(actual.Spec.NodeName).To(BeEmpty())
	})

	It("uses assigned partitions instead of stale reported free capacity", func() {
		createDevice("placement-stale-high", "node-stale", "serial-stale", "10Gi", "", storagev1alpha1.NVMeDeviceStateClaimed)
		createAssignedPartition("placement-existing", "9500Mi", "node-stale", "serial-stale", nil)
		createPartition("placement-request", "1Gi", "spdk")

		result, err := reconcilePartition("placement-request")
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).NotTo(BeZero())

		var actual storagev1alpha1.NVMePartition
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "placement-request", Namespace: namespace}, &actual)).To(Succeed())
		Expect(actual.Spec.NodeName).To(BeEmpty())
	})

	It("can reserve capacity before stale reported free capacity catches up", func() {
		createDevice("placement-stale-low", "node-stale", "serial-stale", "0", "", storagev1alpha1.NVMeDeviceStateClaimed)
		createPartition("placement-request", "1Gi", "spdk")

		result, err := reconcilePartition("placement-request")
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(BeZero())

		var actual storagev1alpha1.NVMePartition
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "placement-request", Namespace: namespace}, &actual)).To(Succeed())
		Expect(actual.Spec.ParentDeviceSerialNumber).To(Equal("serial-stale"))
	})

	It("uses the uncached API reader for placement lists", func() {
		createDevice("placement-reader", "node-reader", "serial-reader", "10Gi", "", storagev1alpha1.NVMeDeviceStateClaimed)
		createPartition("placement-request", "1Gi", "spdk")
		reconciler = &NVMePartitionReconciler{
			Client:    &listRejectingClient{Client: k8sClient},
			APIReader: k8sClient,
			Scheme:    k8sClient.Scheme(),
		}

		result, err := reconcilePartition("placement-request")
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(BeZero())

		var actual storagev1alpha1.NVMePartition
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "placement-request", Namespace: namespace}, &actual)).To(Succeed())
		Expect(actual.Spec.ParentDeviceSerialNumber).To(Equal("serial-reader"))
	})

	It("rejects client-supplied placement without an owning claim reference", func() {
		partition := &storagev1alpha1.NVMePartition{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "placement-without-claim",
				Namespace: namespace,
				Labels:    map[string]string{"test.distort.io/suite": "placement"},
			},
			Spec: storagev1alpha1.NVMePartitionSpec{
				Size:                     resource.MustParse("1Gi"),
				NodeName:                 "node-a",
				ParentDeviceSerialNumber: "unclaimed-serial",
			},
		}

		err := k8sClient.Create(ctx, partition)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("claimRef"))
	})

	It("rejects unsafe and unknown backend options at admission", func() {
		tests := []struct {
			name    string
			backend string
			options map[string]string
		}{
			{name: "shell-syntax", backend: "spdk", options: map[string]string{"spdk-core-mask": "0x1;id"}},
			{name: "zero-mask", backend: "spdk", options: map[string]string{"spdk-core-mask": "0x0000"}},
			{name: "oversized", backend: "spdk", options: map[string]string{"spdk-core-mask": "0x" + strings.Repeat("f", 257)}},
			{name: "unknown", backend: "spdk", options: map[string]string{"unknown": "value"}},
			{name: "wrong-backend", backend: "kernel", options: map[string]string{"spdk-core-mask": "0x1"}},
		}

		for _, test := range tests {
			partition := &storagev1alpha1.NVMePartition{
				ObjectMeta: metav1.ObjectMeta{Name: "f2-" + test.name, Namespace: namespace},
				Spec: storagev1alpha1.NVMePartitionSpec{
					Size:          resource.MustParse("1Gi"),
					TargetBackend: test.backend,
					TargetOptions: test.options,
				},
			}

			err := k8sClient.Create(ctx, partition)
			Expect(err).To(HaveOccurred(), test.name)
		}
	})

	getPart := func(name string) *storagev1alpha1.NVMePartition {
		var part storagev1alpha1.NVMePartition
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &part)).To(Succeed())
		return &part
	}
	getDevice := func(name string) *storagev1alpha1.NVMeDevice {
		var device storagev1alpha1.NVMeDevice
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, &device)).To(Succeed())
		return &device
	}
	recount := func(name string) *storagev1alpha1.NVMeDevice {
		manager := NVMeDeviceReconciler{Client: &listRejectingClient{Client: k8sClient}, APIReader: k8sClient}
		_, err := manager.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKey{Name: name}})
		Expect(err).NotTo(HaveOccurred())
		return getDevice(name)
	}
	interrupt := func(name string, stop int) {
		manager := &interruptedManager{Client: k8sClient, stop: stop}
		reconciler.Client = manager
		_, err := reconcilePartition(name)
		Expect(err).To(MatchError(errLostReply))
		fresh, err := client.New(cfg, client.Options{Scheme: k8sClient.Scheme()})
		Expect(err).NotTo(HaveOccurred())
		reconciler = &NVMePartitionReconciler{Client: fresh, APIReader: fresh}
	}
	const disk = "reservation-disk"
	const requestName = "reservation-request"
	createDisk := func() {
		createDeviceWithTotal(disk, "reserve-node", "reserve-serial", "1Gi", "1Gi", "", storagev1alpha1.NVMeDeviceStateClaimed)
	}

	It("quarantines stale restoration before reconciliation", Label("F50"), func() {
		createDisk()
		createPartition(requestName, "65Mi", "spdk")
		_, err := reconcilePartition(requestName)
		Expect(err).NotTo(HaveOccurred())
		d := getDevice(disk)
		p := getPart(requestName)
		d.Status.ActiveBackend = p.Spec.TargetBackend
		Expect(k8sClient.Status().Update(ctx, d)).To(Succeed())
		var claim storagev1alpha1.NVMeDeviceClaim
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: d.Status.ClaimRef.Name}, &claim)).To(Succeed())
		claim.Finalizers = []string{claimFinalizer}
		Expect(k8sClient.Update(ctx, &claim)).To(Succeed())
		p.Finalizers = []string{"storage.distort.io/partition-cleanup"}
		Expect(k8sClient.Update(ctx, p)).To(Succeed())
		id, err := volumeidentity.New(namespace, p.Name, p.UID)
		Expect(err).NotTo(HaveOccurred())
		p.Status.State = storagev1alpha1.NVMePartitionStateExported
		p.Status.AllocationPhase = "Publishing"
		p.Status.ExternalID, p.Status.VolumeID = id.ExternalID, id.VolumeHandle
		p.Status.NQN = volumeidentity.NQN(id.ExternalID)
		p.Status.PortalIP, p.Status.PortalPort = "192.0.2.10", 4420
		p.Status.AllocatedCapacity = resource.MustParse("68Mi")
		p.Status.SPDKBaseBdev, p.Status.SPDKLvstoreName, p.Status.SPDKLvstoreUUID = "diskn1", "lvs_diskn1", "store-f50"
		p.Status.SPDKLvolName, p.Status.SPDKLvolUUID = id.ExternalID, "lvol-f50"
		p.Status.BackendVolumeID = "lvs_diskn1/" + id.ExternalID
		for _, kind := range []string{"ProvisioningReady", "ClaimAuthorized"} {
			meta.SetStatusCondition(&p.Status.Conditions, metav1.Condition{
				Type: kind, Status: metav1.ConditionTrue, ObservedGeneration: p.Generation,
				Reason: "Verified", Message: "Test export",
			})
		}
		Expect(k8sClient.Status().Update(ctx, p)).To(Succeed())
		DeferCleanup(func() {
			var current storagev1alpha1.NVMePartition
			err := k8sClient.Get(ctx, client.ObjectKeyFromObject(p), &current)
			if apierrors.IsNotFound(err) {
				return
			}
			Expect(err).NotTo(HaveOccurred())
			if current.UID == p.UID {
				current.Finalizers = nil
				Expect(k8sClient.Update(ctx, &current)).To(Succeed())
			}
		})
		media := plugins.VolumeIdentity{VolumeName: id.ExternalID, VolumeUUID: "lvol-f50", BackendVolumeID: "lvs_diskn1/" + id.ExternalID, BaseBdev: "diskn1", VolumeStoreName: "lvs_diskn1", VolumeStoreUUID: "store-f50", CapacityBytes: 68 << 20}
		capture := func() *recovery.Snapshot {
			return &recovery.Snapshot{Complete: true, Devices: []storagev1alpha1.NVMeDevice{*getDevice(disk)}, Claims: []storagev1alpha1.NVMeDeviceClaim{claim},
				Partitions: []storagev1alpha1.NVMePartition{*getPart(requestName)}, Attachments: []storagev1alpha1.NVMeVolumeAttachment{}, PVs: []corev1.PersistentVolume{},
				StoreUUIDs: []string{"store-f50"}, Unknown: []string{}, Media: []recovery.Medium{{Node: d.Spec.NodeName, PCIAddress: d.Spec.PCIAddress, Serial: d.Spec.SerialNumber,
					Allocation: media, FilesystemUUID: "fs-f50", SHA256: strings.Repeat("ab", 32)}}}
		}
		backup := capture()
		for range 2 {
			Expect(recovery.Compare(backup, capture()).Problems).To(BeEmpty())
		}
		stale := capture()
		stale.StoreUUIDs = []string{}
		stale.Media = nil
		report := recovery.Compare(backup, stale)
		Expect(report.Decision).To(Equal("quarantine"))
		Expect(report.Problems).To(ContainElement("missing store store-f50"))
		// Delete just the simulated API fixture, then recreate the same name.
		p.Finalizers = nil
		Expect(k8sClient.Update(ctx, p)).To(Succeed())
		Expect(k8sClient.Delete(ctx, p)).To(Succeed())
		createPartition(requestName, "65Mi", "spdk")
		restored := capture()
		Expect(restored.Partitions[0].UID).NotTo(Equal(p.UID))
		report = recovery.Compare(backup, restored)
		Expect(report.Decision).To(Equal("quarantine"))
		Expect(report.Problems).To(ContainElement(ContainSubstring("orphan or invalid reservation")))
		Expect(getDevice(disk).ResourceVersion).To(Equal(d.ResourceVersion))
		Expect(getPart(requestName).ResourceVersion).To(Equal(restored.Partitions[0].ResourceVersion))
		GinkgoWriter.Printf("F50 quarantined %s after replacement by %s: %v\n", p.UID, restored.Partitions[0].UID, report.Problems)
	})

	DescribeTable("recovers each interrupted placement write", Label("F37"), func(stop int) {
		createDisk()
		createPartition(requestName, "65Mi", "spdk")
		interrupt(requestName, stop)
		p := getPart(requestName)
		d := getDevice(disk)
		Expect(p.Status.ReservationIntent).NotTo(BeNil())
		Expect(p.Status.ReservationIntent.DeviceUID).To(Equal(string(d.UID)))
		if stop == 4 {
			Expect(p.Spec.NodeName).To(Equal("reserve-node"))
		} else {
			Expect(p.Spec.NodeName).To(BeEmpty())
		}
		if stop >= 3 {
			Expect(p.Status.PlacementFingerprint).NotTo(BeEmpty())
		} else {
			Expect(p.Status.PlacementFingerprint).To(BeEmpty())
		}
		if stop == 1 {
			Expect(d.Status.Reservations).To(BeEmpty())
		} else {
			Expect(d.Status.Reservations).To(HaveLen(1))
			Expect(d.Status.Reservations[0].Bytes).To(Equal(int64(68 << 20)))
			Expect(recount(disk).Status.FreeCapacity.Cmp(resource.MustParse("956Mi"))).To(BeZero())
		}
		GinkgoWriter.Printf("lost write %d: device version %s, entries %v, node %q\n", stop, d.ResourceVersion, d.Status.Reservations, p.Spec.NodeName)
		for range 2 {
			result, err := reconcilePartition(requestName)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeZero())
		}
		p = getPart(requestName)
		d = recount(disk)
		Expect(placementauth.IsAuthorized(p)).To(BeTrue())
		Expect(placementauth.VerifyReservation(p, d)).To(Succeed())
		Expect(d.Status.Reservations).To(HaveLen(1))
		Expect(d.Status.FreeCapacity.Cmp(resource.MustParse("956Mi"))).To(BeZero())
		removed := p.DeepCopy()
		removed.Spec.NodeName = ""
		removed.Spec.ParentDeviceSerialNumber = ""
		removed.Spec.ClaimRef = nil
		Expect(apierrors.IsInvalid(k8sClient.Update(ctx, removed))).To(BeTrue())
	}, Entry("pin", 1), Entry("device", 2), Entry("authorization", 3), Entry("assignment", 4))

	It("rejects delayed admission after a version change and retries on a compatible disk", Label("F34", "F37"), func() {
		createDisk()
		createPartition(requestName, "65Mi", "kernel")
		interrupt(requestName, 1)
		p := getPart(requestName)
		stale := getDevice(disk)
		current := stale.DeepCopy()
		current.Status.ActiveBackend = "spdk"
		Expect(k8sClient.Status().Update(ctx, current)).To(Succeed())
		createDevice("alternate", "alternate-node", "alternate-serial", "10Gi", "", storagev1alpha1.NVMeDeviceStateClaimed)
		_, err := reconcilePartition(requestName)
		Expect(err).NotTo(HaveOccurred())
		Expect(getPart(requestName).Status.ReservationIntent).To(BeNil())
		_, err = reconcilePartition(requestName)
		Expect(err).NotTo(HaveOccurred())
		Expect(placementauth.VerifyReservation(getPart(requestName), getDevice("alternate"))).To(Succeed())
		_, err = reconciler.admit(ctx, p, stale)
		Expect(apierrors.IsConflict(err)).To(BeTrue())
		Expect(getDevice(disk).Status.Reservations).To(BeEmpty())
	})

	It("does not grant a pending reservation to a replacement claim", Label("F37"), func() {
		createDisk()
		createPartition(requestName, "64Mi", "spdk")
		interrupt(requestName, 2)
		d := getDevice(disk)
		key := client.ObjectKey{Namespace: namespace, Name: d.Status.ClaimRef.Name}
		var old storagev1alpha1.NVMeDeviceClaim
		Expect(k8sClient.Get(ctx, key, &old)).To(Succeed())
		Expect(k8sClient.Delete(ctx, &old)).To(Succeed())
		replacement := &storagev1alpha1.NVMeDeviceClaim{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: namespace, Labels: old.Labels},
			Spec:       old.Spec,
		}
		Expect(k8sClient.Create(ctx, replacement)).To(Succeed())
		replacement.Status = old.Status
		Expect(k8sClient.Status().Update(ctx, replacement)).To(Succeed())
		Expect(replacement.UID).NotTo(Equal(old.UID))
		_, err := reconcilePartition(requestName)
		Expect(err).NotTo(HaveOccurred())
		Expect(getPart(requestName).Spec.NodeName).To(BeEmpty())
		Expect(getPart(requestName).Status.ReservationIntent).To(BeNil())
		Expect(getDevice(disk).Status.Reservations).To(BeEmpty())
	})

	It("fences stale selections across devices and replacement UIDs", Label("F37"), func() {
		createDisk()
		createDevice("second-disk", "second-node", "second-serial", "10Gi", "", storagev1alpha1.NVMeDeviceStateClaimed)
		createPartition(requestName, "65Mi", "kernel")
		original := getPart(requestName)
		stale := original.DeepCopy()
		ok, err := reconciler.admit(ctx, original, getDevice(disk))
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeTrue())
		_, err = reconciler.admit(ctx, stale, getDevice("second-disk"))
		Expect(apierrors.IsConflict(err)).To(BeTrue())
		Expect(getDevice("second-disk").Status.Reservations).To(BeEmpty())
		Expect(k8sClient.Delete(ctx, original)).To(Succeed())
		createPartition(requestName, "65Mi", "spdk")
		Expect(getPart(requestName).UID).NotTo(Equal(original.UID))
		_, err = reconciler.complete(ctx, original)
		Expect(apierrors.IsConflict(err)).To(BeTrue())
		Expect(getPart(requestName).Spec.NodeName).To(BeEmpty())
		Expect(recount(disk).Status.Reservations).To(BeEmpty())
		_, err = reconcilePartition(requestName)
		Expect(err).NotTo(HaveOccurred())
		Expect(placementauth.VerifyReservation(getPart(requestName), getDevice("second-disk"))).To(Succeed())
	})

	It("withdraws an unassigned reservation before releasing a deleting claim", Label("F37", "F34"), func() {
		createDisk()
		createPartition(requestName, "64Mi", "spdk")
		interrupt(requestName, 3)
		before := getPart(requestName)
		d := getDevice(disk)
		claim := &storagev1alpha1.NVMeDeviceClaim{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: disk + "-claim", Namespace: namespace}, claim)).To(Succeed())
		claim.Finalizers = []string{claimFinalizer}
		Expect(k8sClient.Update(ctx, claim)).To(Succeed())
		Expect(k8sClient.Delete(ctx, claim)).To(Succeed())
		claims := NVMeDeviceClaimReconciler{Client: k8sClient, APIReader: k8sClient}
		req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(claim)}
		result, err := claims.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).NotTo(BeZero())
		Expect(getDevice(disk).Status.ClaimRef).NotTo(BeNil())
		interrupt(requestName, 1)
		Expect(getPart(requestName).Status.ReservationIntent.Cancelling).To(BeTrue())
		_, err = reconciler.publish(ctx, before, d)
		Expect(apierrors.IsConflict(err)).To(BeTrue())
		interrupt(requestName, 1)
		Expect(getDevice(disk).Status.Reservations).To(BeEmpty())
		_, err = reconcilePartition(requestName)
		Expect(err).NotTo(HaveOccurred())
		Expect(getPart(requestName).Status.ReservationIntent).To(BeNil())
		Expect(getPart(requestName).Spec.NodeName).To(BeEmpty())
		_, err = claims.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(getDevice(disk).Status.ClaimRef).To(BeNil())
	})

	It("holds failed and terminating reservations until cleanup and preserves SPDK binding", Label("F34", "F37"), func() {
		createDisk()
		createPartition(requestName, "65Mi", "spdk")
		interrupt(requestName, 2)
		createPartition("other-backend", "4Mi", "kernel")
		refuse := func() {
			result, err := reconcilePartition("other-backend")
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).NotTo(BeZero())
			Expect(getPart("other-backend").Spec.NodeName).To(BeEmpty())
		}
		refuse()
		_, err := reconcilePartition(requestName)
		Expect(err).NotTo(HaveOccurred())
		p := getPart(requestName)
		p.Status.State = storagev1alpha1.NVMePartitionStateFailed
		Expect(k8sClient.Status().Update(ctx, p)).To(Succeed())
		refuse()
		p.Finalizers = []string{"test.distort.io/hold"}
		Expect(k8sClient.Update(ctx, p)).To(Succeed())
		DeferCleanup(func() {
			var current storagev1alpha1.NVMePartition
			if k8sClient.Get(ctx, client.ObjectKeyFromObject(p), &current) == nil {
				current.Finalizers = nil
				Expect(k8sClient.Update(ctx, &current)).To(Succeed())
			}
		})
		Expect(k8sClient.Delete(ctx, p)).To(Succeed())
		refuse()
		createPartition("compatible", "956Mi", "spdk")
		_, err = reconcilePartition("compatible")
		Expect(err).NotTo(HaveOccurred())
		Expect(getPart("compatible").Spec.NodeName).NotTo(BeEmpty())
		Expect(recount(disk).Status.FreeCapacity.IsZero()).To(BeTrue())
		Expect(k8sClient.Delete(ctx, getPart("compatible"))).To(Succeed())
		Expect(recount(disk).Status.Reservations).To(HaveLen(1))
		p = getPart(requestName)
		p.Finalizers = nil
		Expect(k8sClient.Update(ctx, p)).To(Succeed())
		d := recount(disk)
		Expect(d.Status.Reservations).To(BeEmpty())
		d.Status.SPDKBindingFingerprint = strings.Repeat("a", 64)
		Expect(k8sClient.Status().Update(ctx, d)).To(Succeed())
		refuse()
	})

	It("seeds legacy assignments once and never reconstructs a missing new commitment", Label("F37"), func() {
		createDisk()
		createPartition(requestName, "65Mi", "spdk")
		_, err := reconcilePartition(requestName)
		Expect(err).NotTo(HaveOccurred())
		d := getDevice(disk)
		d.Status.Reservations = nil
		Expect(k8sClient.Status().Update(ctx, d)).To(Succeed())
		Expect(recount(disk).Status.Reservations).To(BeEmpty())
		p := getPart(requestName)
		p.Status.ReservationIntent = nil // pre-upgrade status
		Expect(k8sClient.Status().Update(ctx, p)).To(Succeed())
		Expect(recount(disk).Status.Reservations).To(HaveLen(1))
		d = recount(disk)
		Expect(d.Status.Reservations).To(HaveLen(1))
		Expect(placementauth.VerifyReservation(p, d)).To(Succeed())
		Expect(d.Status.FreeCapacity.Cmp(resource.MustParse("956Mi"))).To(BeZero())
	})

	DescribeTable("serializes independent managers before agent startup", func(first, second, size string) {
		createDeviceWithTotal("race-device", "race-node", "race-serial", "1Gi", "1Gi", "", storagev1alpha1.NVMeDeviceStateClaimed)
		raceCtx, stop := context.WithTimeout(ctx, 15*time.Second)
		defer stop()
		ready := make(chan int, 2)
		var gates [2]chan struct{}
		var results [2]chan error
		names := []string{"race-first", "race-second"}
		for i, backend := range []string{first, second} {
			createPartition(names[i], size, backend)
		}
		for i, name := range names {
			c, err := client.New(cfg, client.Options{Scheme: k8sClient.Scheme()})
			Expect(err).NotTo(HaveOccurred())
			gates[i] = make(chan struct{})
			results[i] = make(chan error, 1)
			reader := &admissionBarrier{Reader: c, index: i, ready: ready, release: gates[i]}
			manager := &NVMePartitionReconciler{Client: c, APIReader: reader}
			go func() {
				_, err := manager.Reconcile(raceCtx, reconcile.Request{NamespacedName: client.ObjectKey{Namespace: namespace, Name: name}})
				results[i] <- err
			}()
		}
		for range 2 {
			var index int
			Eventually(ready, 10*time.Second).Should(Receive(&index))
			GinkgoWriter.Printf("manager %d read the empty 1Gi device\n", index)
		}
		for i, name := range names {
			close(gates[i])
			var err error
			Eventually(results[i], 10*time.Second).Should(Receive(&err))
			Expect(err).NotTo(HaveOccurred())
			var part storagev1alpha1.NVMePartition
			Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &part)).To(Succeed())
			GinkgoWriter.Printf("manager %d requested %s %s, assigned %q, authorized %t\n", i, part.Spec.TargetBackend, size, part.Spec.NodeName, placementauth.IsAuthorized(&part))
			Expect(placementauth.IsAuthorized(&part)).To(Equal(i == 0))
			Expect(part.Spec.NodeName).To(Equal([]string{"race-node", ""}[i]))
			d := getDevice("race-device")
			Expect(d.Status.Reservations).To(HaveLen(1))
			Expect(d.Status.Reservations[0].PartitionUID).To(Equal(string(getPart(names[0]).UID)))
			Expect(d.Status.Reservations[0].Backend).To(Equal(first))
			Expect(d.Status.Reservations[0].Bytes).To(BeNumerically("<=", 1<<30))
			GinkgoWriter.Printf("device version %s: %v\n", d.ResourceVersion, d.Status.Reservations)
		}
	},
		Entry("kernel then SPDK", Label("F34"), "kernel", "spdk", "64Mi"),
		Entry("SPDK then kernel", Label("F34"), "spdk", "kernel", "64Mi"),
		Entry("two 700Mi requests", Label("F37"), "spdk", "spdk", "700Mi"),
	)

	It("never assigns concurrent reservations beyond device capacity", Label("release-gate", "capacity-concurrency"), func() {
		createDeviceWithTotal("placement-one-device", "node-one", "serial-one", "1Gi", "1Gi", "", storagev1alpha1.NVMeDeviceStateClaimed)
		createPartition("placement-concurrent-a", "700Mi", "spdk")
		createPartition("placement-concurrent-b", "700Mi", "spdk")

		var wg sync.WaitGroup
		errors := make(chan error, 2)
		for _, name := range []string{"placement-concurrent-a", "placement-concurrent-b"} {
			wg.Add(1)
			go func(partitionName string) {
				defer wg.Done()
				_, err := reconcilePartition(partitionName)
				errors <- err
			}(name)
		}
		wg.Wait()
		close(errors)
		for err := range errors {
			Expect(err).NotTo(HaveOccurred())
		}

		assigned := 0
		var reservedBytes int64
		for _, name := range []string{"placement-concurrent-a", "placement-concurrent-b"} {
			var actual storagev1alpha1.NVMePartition
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, &actual)).To(Succeed())
			if actual.Spec.ParentDeviceSerialNumber == "serial-one" {
				assigned++
				reservedBytes += actual.Spec.Size.Value()
			}
		}
		Expect(assigned).To(Equal(1), "exactly one of two 700Mi reservations should fit on a 1Gi device")
		capacity := resource.MustParse("1Gi")
		Expect(reservedBytes).To(BeNumerically("<=", capacity.Value()))
	})

	It("retries a conflicting partition reservation", func() {
		createDevice("placement-conflict", "node-conflict", "serial-conflict", "10Gi", "", storagev1alpha1.NVMeDeviceStateClaimed)
		createPartition("placement-request", "1Gi", "spdk")
		conflictingClient := &conflictOnceClient{Client: k8sClient}
		reconciler = &NVMePartitionReconciler{
			Client:    conflictingClient,
			APIReader: k8sClient,
			Scheme:    k8sClient.Scheme(),
		}

		result, err := reconcilePartition("placement-request")
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(BeZero())
		Expect(conflictingClient.conflicts.Load()).To(Equal(int32(1)))

		var actual storagev1alpha1.NVMePartition
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "placement-request", Namespace: namespace}, &actual)).To(Succeed())
		Expect(actual.Spec.ParentDeviceSerialNumber).To(Equal("serial-conflict"))
		Expect(placementauth.IsAuthorized(&actual)).To(BeTrue())
	})

	It("keeps terminating partitions reserved until cleanup completes", func() {
		createDevice("placement-delete", "node-delete", "serial-delete", "10Gi", "", storagev1alpha1.NVMeDeviceStateClaimed)
		createAssignedPartition("placement-terminating", "9Gi", "node-delete", "serial-delete", []string{"test.distort.io/cleanup"})
		var terminating storagev1alpha1.NVMePartition
		terminatingKey := types.NamespacedName{Name: "placement-terminating", Namespace: namespace}
		Expect(k8sClient.Get(ctx, terminatingKey, &terminating)).To(Succeed())
		Expect(k8sClient.Delete(ctx, &terminating)).To(Succeed())
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, terminatingKey, &terminating)).To(Succeed())
			g.Expect(terminating.DeletionTimestamp.IsZero()).To(BeFalse())
		}).Should(Succeed())

		createPartition("placement-request", "2Gi", "spdk")
		result, err := reconcilePartition("placement-request")
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).NotTo(BeZero())

		var actual storagev1alpha1.NVMePartition
		requestKey := types.NamespacedName{Name: "placement-request", Namespace: namespace}
		Expect(k8sClient.Get(ctx, requestKey, &actual)).To(Succeed())
		Expect(actual.Spec.NodeName).To(BeEmpty())

		terminating.Finalizers = nil
		Expect(k8sClient.Update(ctx, &terminating)).To(Succeed())
		Eventually(func() bool {
			err := k8sClient.Get(ctx, terminatingKey, &terminating)
			return apierrors.IsNotFound(err)
		}).Should(BeTrue())

		result, err = reconcilePartition("placement-request")
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(BeZero())
		Expect(k8sClient.Get(ctx, requestKey, &actual)).To(Succeed())
		Expect(actual.Spec.ParentDeviceSerialNumber).To(Equal("serial-delete"))
	})
})
