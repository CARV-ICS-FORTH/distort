package agent

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	storagev1alpha1 "distort/api/v1alpha1"
	"distort/internal/agent/plugins"
	attachmentidentity "distort/internal/attachment"
	"distort/internal/placementauth"
	"distort/internal/rdmahealth"
	"distort/internal/volumeidentity"
)

const testNQN = "nqn.test"

type countingBackend struct {
	healthErr   error
	exportErr   error
	accessCalls atomic.Int32

	exportCalls atomic.Int32
	setupError  error
	setupCalls  atomic.Int32
}

func (b *countingBackend) Name() string { return "claim-counting-backend" }
func (b *countingBackend) SetupDevice(context.Context, plugins.DeviceBinding, map[string]string) error {
	b.setupCalls.Add(1)
	return b.setupError
}
func (b *countingBackend) ExportVolume(_ context.Context, name, _, _ string, _ int, _ map[string]string) (string, error) {
	b.exportCalls.Add(1)
	return volumeidentity.NQN(name), b.exportErr
}
func (b *countingBackend) UnexportVolume(context.Context, string) error { return nil }
func (b *countingBackend) ReconcileHostAccess(context.Context, string, string) error {
	b.accessCalls.Add(1)
	return nil
}
func (b *countingBackend) CheckExport(context.Context, string, string, string, int, map[string]string) error {
	return b.healthErr
}

type transientSetupBackend struct {
	setupCalls atomic.Int32
}

type unavailableExportBackend struct{}

func (b *unavailableExportBackend) Name() string { return "unavailable-export-backend" }
func (b *unavailableExportBackend) SetupDevice(context.Context, plugins.DeviceBinding, map[string]string) error {
	return nil
}
func (b *unavailableExportBackend) ExportVolume(context.Context, string, string, string, int, map[string]string) (string, error) {
	return "", errors.New("unexpected export mutation")
}
func (b *unavailableExportBackend) UnexportVolume(context.Context, string) error { return nil }
func (b *unavailableExportBackend) ReconcileHostAccess(context.Context, string, string) error {
	return nil
}
func (b *unavailableExportBackend) CheckExport(context.Context, string, string, string, int, map[string]string) error {
	return &plugins.ExportObservationError{Err: errors.New("temporary SPDK timeout")}
}

func (b *transientSetupBackend) Name() string { return "transient-setup-backend" }
func (b *transientSetupBackend) SetupDevice(context.Context, plugins.DeviceBinding, map[string]string) error {
	if b.setupCalls.Add(1) == 1 {
		return errors.New("temporary driver binding failure")
	}
	return nil
}
func (b *transientSetupBackend) ExportVolume(context.Context, string, string, string, int, map[string]string) (string, error) {
	return testNQN, nil
}
func (b *transientSetupBackend) UnexportVolume(context.Context, string) error { return nil }
func (b *transientSetupBackend) ReconcileHostAccess(context.Context, string, string) error {
	return nil
}

type countingVolumeManager struct {
	initializeErr       error
	initializeCalls     atomic.Int32
	onInitialize        func()
	setupErr, createErr error
	inspectErr          error
	observed            plugins.VolumeIdentity
	inspectCalls        atomic.Int32

	createCalls atomic.Int32
	setupCalls  atomic.Int32
}

func (m *countingVolumeManager) Name() string { return "claim-counting-manager" }
func (m *countingVolumeManager) InspectVolume(_ context.Context, _, _, name string, size int64) (plugins.VolumeIdentity, error) {
	m.inspectCalls.Add(1)
	if m.inspectErr != nil {
		return plugins.VolumeIdentity{}, m.inspectErr
	}
	if m.observed.BackendVolumeID != "" {
		return m.observed, nil
	}
	if m.setupCalls.Load() == 0 {
		return plugins.VolumeIdentity{}, plugins.ErrStorageAbsent
	}
	return plugins.VolumeIdentity{DiskUUID: "original-disk", VolumeName: name, StartBytes: 1 << 20, EndBytes: (1 << 20) + size - 1}, plugins.ErrVolumeAbsent
}
func (m *countingVolumeManager) SetupStorage(context.Context, string, string) error {
	m.setupCalls.Add(1)
	return m.setupErr
}
func (m *countingVolumeManager) CreateVolume(_ context.Context, _, _, name string, size int64) (plugins.VolumeIdentity, error) {
	m.createCalls.Add(1)
	m.observed = plugins.VolumeIdentity{BackendVolumeID: "/dev/test", CapacityBytes: size, DiskUUID: "original-disk", PartitionUUID: "original-part", VolumeName: name, StartBytes: 1 << 20, EndBytes: (1 << 20) + size - 1}
	return m.observed, m.createErr
}
func (m *countingVolumeManager) DeleteVolume(context.Context, string, string, string, plugins.VolumeIdentity) error {
	return nil
}

type namedTestBackend struct {
	name          string
	unexportCalls atomic.Int32
}

func (b *namedTestBackend) Name() string { return b.name }
func (b *namedTestBackend) SetupDevice(context.Context, plugins.DeviceBinding, map[string]string) error {
	return nil
}
func (b *namedTestBackend) ExportVolume(context.Context, string, string, string, int, map[string]string) (string, error) {
	return testNQN, nil
}
func (b *namedTestBackend) UnexportVolume(context.Context, string) error {
	b.unexportCalls.Add(1)
	return nil
}
func (b *namedTestBackend) ReconcileHostAccess(context.Context, string, string) error { return nil }

type recordingDeleteManager struct {
	countingVolumeManager
	devicePath      string
	deviceName      string
	volumeName      string
	backendVolumeID string
	identity        plugins.VolumeIdentity
}

type retryDeleteManager struct {
	countingVolumeManager
	calls atomic.Int32
}

func (m *retryDeleteManager) Name() string { return "retry-delete-manager" }
func (m *retryDeleteManager) SetupStorage(context.Context, string, string) error {
	return nil
}
func (m *retryDeleteManager) CreateVolume(context.Context, string, string, string, int64) (plugins.VolumeIdentity, error) {
	return plugins.VolumeIdentity{}, nil
}
func (m *retryDeleteManager) DeleteVolume(context.Context, string, string, string, plugins.VolumeIdentity) error {
	if m.calls.Add(1) == 1 {
		return errors.New("simulated crash after unexport")
	}
	return nil
}

func (m *recordingDeleteManager) Name() string { return "teardown-recording-manager" }
func (m *recordingDeleteManager) SetupStorage(context.Context, string, string) error {
	return nil
}
func (m *recordingDeleteManager) CreateVolume(context.Context, string, string, string, int64) (plugins.VolumeIdentity, error) {
	return plugins.VolumeIdentity{}, nil
}
func (m *recordingDeleteManager) DeleteVolume(_ context.Context, devicePath, deviceName, volumeName string, identity plugins.VolumeIdentity) error {
	m.devicePath = devicePath
	m.deviceName = deviceName
	m.volumeName = volumeName
	m.backendVolumeID = identity.BackendVolumeID
	m.identity = identity
	return nil
}

func TestPartitionIdentityUsesUIDAndPreservesLegacyExports(t *testing.T) {
	first := &storagev1alpha1.NVMePartition{ObjectMeta: metav1.ObjectMeta{
		Namespace: "team-a", Name: "same-name", UID: types.UID("11111111-1111-1111-1111-111111111111"),
	}}
	second := &storagev1alpha1.NVMePartition{ObjectMeta: metav1.ObjectMeta{
		Namespace: "team-b", Name: "same-name", UID: types.UID("22222222-2222-2222-2222-222222222222"),
	}}
	firstExternalID, firstVolumeID := identitiesForPartition(first)
	secondExternalID, secondVolumeID := identitiesForPartition(second)
	if firstExternalID == secondExternalID || firstVolumeID == secondVolumeID {
		t.Fatalf("same-named partitions received colliding identities: %q/%q and %q/%q", firstExternalID, firstVolumeID, secondExternalID, secondVolumeID)
	}

	legacy := first.DeepCopy()
	legacy.Status.NQN = "nqn.2026-02.io.distort:volume-same-name"
	legacyExternalID, _ := identitiesForPartition(legacy)
	if legacyExternalID != "same-name" {
		t.Fatalf("legacy external ID = %q, want same-name", legacyExternalID)
	}
}

func newPartitionManagerClient(t *testing.T, objects ...client.Object) client.Client {
	t.Helper()
	testScheme := runtime.NewScheme()
	if err := corev1.AddToScheme(testScheme); err != nil {
		t.Fatal(err)
	}
	if err := storagev1alpha1.AddToScheme(testScheme); err != nil {
		t.Fatal(err)
	}
	hasRDMANode := false
	for _, object := range objects {
		if object.GetUID() == "" {
			object.SetUID(types.UID("test-" + object.GetName() + "-uid"))
		}
		if node, ok := object.(*storagev1alpha1.RDMAStorageNode); ok && node.Name == "node-a" {
			hasRDMANode = true
		}
	}
	// Model the manager's persisted reservation for existing placement fixtures.
	for _, obj := range objects {
		device, ok := obj.(*storagev1alpha1.NVMeDevice)
		if !ok || device.Status.Reservations != nil {
			continue
		}
		for _, other := range objects {
			part, ok := other.(*storagev1alpha1.NVMePartition)
			if !ok || part.Spec.ParentDeviceSerialNumber != device.Spec.SerialNumber ||
				(!placementauth.IsAuthorized(part) && !recordedAllocation(part)) {
				continue
			}
			if entry, err := placementauth.Reservation(part, device); err == nil {
				device.Status.Reservations = append(device.Status.Reservations, entry)
			}
		}
	}
	if !hasRDMANode {
		rdmaNode := &storagev1alpha1.RDMAStorageNode{
			ObjectMeta: metav1.ObjectMeta{Name: "node-a"},
			Spec: storagev1alpha1.RDMAStorageNodeSpec{
				NodeName: "node-a", RDMAIP: "192.0.2.10", Transport: storagev1alpha1.RDMATransportRoCEv2,
			},
			Status: storagev1alpha1.RDMAStorageNodeStatus{LastHeartbeatTime: metav1.NewTime(time.Now())},
		}
		meta.SetStatusCondition(&rdmaNode.Status.Conditions, metav1.Condition{
			Type: rdmahealth.ReadyCondition, Status: metav1.ConditionTrue, Reason: "TestReady", Message: "Test RDMA endpoint is ready",
		})
		meta.SetStatusCondition(&rdmaNode.Status.Conditions, metav1.Condition{
			Type: storagev1alpha1.NVMeInventoryReadyCondition, Status: metav1.ConditionTrue, Reason: "TestReady", Message: "Inventory is ready",
		})
		objects = append(objects, rdmaNode)
	}
	return fake.NewClientBuilder().WithScheme(testScheme).
		WithStatusSubresource(&storagev1alpha1.NVMeDevice{}, &storagev1alpha1.NVMePartition{}, &storagev1alpha1.NVMeVolumeAttachment{}, &storagev1alpha1.RDMAStorageNode{}).
		WithObjects(objects...).Build()
}

func authorizeTestPlacement(partition *storagev1alpha1.NVMePartition) {
	if partition.UID == "" {
		partition.UID = types.UID("test-" + partition.Name + "-uid")
	}
	partition.Status.PlacementFingerprint = placementauth.Fingerprint(
		partition.UID,
		partition.Spec.NodeName,
		partition.Spec.ParentDeviceSerialNumber,
		partition.Spec.ClaimRef,
	)
	meta.SetStatusCondition(&partition.Status.Conditions, metav1.Condition{
		Type:               placementauth.ConditionType,
		Status:             metav1.ConditionTrue,
		ObservedGeneration: partition.Generation,
		Reason:             "TestManagerSelectedPlacement",
		Message:            "Test placement authorization",
	})
}

type recordingHostAccessBackend struct {
	hosts    []string
	onAccess func()
}

func (b *recordingHostAccessBackend) Name() string { return "host-access-test" }
func (b *recordingHostAccessBackend) SetupDevice(context.Context, plugins.DeviceBinding, map[string]string) error {
	return nil
}
func (b *recordingHostAccessBackend) ExportVolume(context.Context, string, string, string, int, map[string]string) (string, error) {
	return testNQN, nil
}
func (b *recordingHostAccessBackend) UnexportVolume(context.Context, string) error { return nil }
func (b *recordingHostAccessBackend) ReconcileHostAccess(_ context.Context, _ string, host string) error {
	b.hosts = append(b.hosts, host)
	if b.onAccess != nil {
		b.onAccess()
	}
	return nil
}

func (b *recordingHostAccessBackend) RevokeHost(ctx context.Context, r plugins.Revocation) error {
	if len(b.hosts) == 0 || b.hosts[len(b.hosts)-1] != r.HostNQN {
		return errors.New("wrong host")
	}
	return b.ReconcileHostAccess(ctx, r.NQN, "")
}

func TestPartitionManagerAuthorizesAndRevokesAttachmentHost(t *testing.T) {
	manager, partition, _, _ := guardFixture(t)
	req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(partition)}
	if _, err := manager.Reconcile(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	partition = readPartition(t, manager, req)
	attachment := &storagev1alpha1.NVMeVolumeAttachment{
		ObjectMeta: metav1.ObjectMeta{
			Name: attachmentidentity.Name(partition.UID), Namespace: partition.Namespace,
			Finalizers: []string{attachmentidentity.Finalizer},
		},
		Spec: storagev1alpha1.NVMeVolumeAttachmentSpec{
			VolumeRef:    storagev1alpha1.NVMeVolumeReference{Name: partition.Name, UID: string(partition.UID)},
			NodeID:       "consumer-a",
			HostNQN:      attachmentidentity.HostNQN("consumer-a"),
			AttachmentID: "attachment-a",
		},
	}
	attachment.UID = "consumer-uid"
	testClient := manager.Client
	if err := testClient.Create(t.Context(), attachment); err != nil {
		t.Fatal(err)
	}
	backend := &recordingHostAccessBackend{}
	if err := manager.reconcileAttachmentAccess(context.Background(), partition, backend); err != nil {
		t.Fatalf("authorizing attachment: %v", err)
	}
	var ready storagev1alpha1.NVMeVolumeAttachment
	key := client.ObjectKeyFromObject(attachment)
	if err := testClient.Get(context.Background(), key, &ready); err != nil {
		t.Fatal(err)
	}
	condition := meta.FindStatusCondition(ready.Status.Conditions, attachmentidentity.AccessReadyCondition)
	if ready.Status.ObservedAttachmentID != attachment.Spec.AttachmentID || condition == nil || condition.Status != metav1.ConditionTrue {
		t.Fatalf("attachment was not marked ready: %#v", ready.Status)
	}

	if err := testClient.Delete(context.Background(), &ready); err != nil {
		t.Fatal(err)
	}
	if err := testClient.Get(context.Background(), key, &ready); err != nil {
		t.Fatal(err)
	}
	if ready.DeletionTimestamp.IsZero() {
		t.Fatal("attachment did not enter deletion while fencing finalizer was present")
	}
	partition = readPartition(t, manager, req)
	if err := manager.reconcileAttachmentAccess(context.Background(), partition, backend); err != nil {
		t.Fatalf("revoking attachment: %v", err)
	}
	if len(backend.hosts) != 2 || backend.hosts[0] != attachment.Spec.HostNQN || backend.hosts[1] != "" {
		t.Fatalf("host access transitions = %#v, want authorize then revoke", backend.hosts)
	}
	if err := testClient.Get(context.Background(), key, &ready); !apierrors.IsNotFound(err) {
		t.Fatalf("attachment still exists after access revocation: %v", err)
	}
}

func TestPartitionManagerRejectsUnclaimedDeviceBeforePluginCalls(t *testing.T) {
	backend := &countingBackend{}
	manager := &countingVolumeManager{}
	plugins.RegisterTargetBackend(backend)
	plugins.RegisterVolumeManager(manager)

	device := &storagev1alpha1.NVMeDevice{
		ObjectMeta: metav1.ObjectMeta{Name: "node-a-unclaimed-serial"},
		Spec: storagev1alpha1.NVMeDeviceSpec{
			NodeName:      "node-a",
			PCIAddress:    "0000:01:00.0",
			SerialNumber:  "UNCLAIMED-SERIAL",
			TotalCapacity: resource.MustParse("1Gi"),
		},
		Status: storagev1alpha1.NVMeDeviceStatus{State: storagev1alpha1.NVMeDeviceStateAvailable},
	}
	partition := &storagev1alpha1.NVMePartition{
		ObjectMeta: metav1.ObjectMeta{Name: "unclaimed-volume", Namespace: "default"},
		Spec: storagev1alpha1.NVMePartitionSpec{
			Size:                     resource.MustParse("100Mi"),
			NodeName:                 "node-a",
			ParentDeviceSerialNumber: "UNCLAIMED-SERIAL",
			TargetBackend:            backend.Name(),
			VolumeManager:            manager.Name(),
		},
	}
	testClient := newPartitionManagerClient(t, device, partition)
	reconciler := &PartitionManager{Client: testClient, NodeName: "node-a"}
	_, _ = reconciler.Reconcile(context.Background(), reconcile.Request{
		NamespacedName: types.NamespacedName{Name: partition.Name, Namespace: partition.Namespace},
	})

	if calls := backend.setupCalls.Load(); calls != 0 {
		t.Fatalf("backend SetupDevice was called %d times for an unclaimed device", calls)
	}
	if calls := manager.setupCalls.Load(); calls != 0 {
		t.Fatalf("volume manager SetupStorage was called %d times for an unclaimed device", calls)
	}
	var actual storagev1alpha1.NVMePartition
	if err := testClient.Get(context.Background(), types.NamespacedName{Name: partition.Name, Namespace: partition.Namespace}, &actual); err != nil {
		t.Fatal(err)
	}
	condition := meta.FindStatusCondition(actual.Status.Conditions, claimAuthorizationCondition)
	if condition == nil || condition.Status != metav1.ConditionFalse || condition.Reason != placementNotAuthorizedReason {
		t.Fatalf("authorization condition = %#v, want False/PlacementNotAuthorized", condition)
	}
}

func TestPartitionManagerRejectsMismatchedClaimUIDBeforePluginCalls(t *testing.T) {
	backend := &countingBackend{}
	manager := &countingVolumeManager{}
	plugins.RegisterTargetBackend(backend)
	plugins.RegisterVolumeManager(manager)

	claim := &storagev1alpha1.NVMeDeviceClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "device-owner", Namespace: "default", UID: types.UID("claim-uid")},
		Spec:       storagev1alpha1.NVMeDeviceClaimSpec{SerialNumber: "CLAIMED-SERIAL"},
		Status: storagev1alpha1.NVMeDeviceClaimStatus{
			Active:        true,
			MatchedDevice: "node-a-claimed-serial",
			NodeName:      "node-a",
		},
	}
	deviceClaimRef := &storagev1alpha1.NVMeDeviceClaimReference{
		Namespace: claim.Namespace,
		Name:      claim.Name,
		UID:       claim.UID,
	}
	device := &storagev1alpha1.NVMeDevice{
		ObjectMeta: metav1.ObjectMeta{Name: claim.Status.MatchedDevice},
		Spec: storagev1alpha1.NVMeDeviceSpec{
			NodeName:      "node-a",
			PCIAddress:    "0000:01:00.0",
			SerialNumber:  claim.Spec.SerialNumber,
			TotalCapacity: resource.MustParse("1Gi"),
		},
		Status: storagev1alpha1.NVMeDeviceStatus{
			State:    storagev1alpha1.NVMeDeviceStateClaimed,
			ClaimRef: deviceClaimRef,
		},
	}
	partition := &storagev1alpha1.NVMePartition{
		ObjectMeta: metav1.ObjectMeta{Name: "wrong-owner", Namespace: "default"},
		Spec: storagev1alpha1.NVMePartitionSpec{
			Size:                     resource.MustParse("100Mi"),
			NodeName:                 "node-a",
			ParentDeviceSerialNumber: claim.Spec.SerialNumber,
			ClaimRef: &storagev1alpha1.NVMeDeviceClaimReference{
				Namespace: claim.Namespace,
				Name:      claim.Name,
				UID:       types.UID("replacement-claim-uid"),
			},
			TargetBackend: backend.Name(),
			VolumeManager: manager.Name(),
		},
	}
	authorizeTestPlacement(partition)
	testClient := newPartitionManagerClient(t, claim, device, partition)
	reconciler := &PartitionManager{Client: testClient, NodeName: "node-a"}
	_, _ = reconciler.Reconcile(context.Background(), reconcile.Request{
		NamespacedName: types.NamespacedName{Name: partition.Name, Namespace: partition.Namespace},
	})

	if calls := backend.setupCalls.Load(); calls != 0 {
		t.Fatalf("backend SetupDevice was called %d times for a mismatched claim UID", calls)
	}
	if calls := manager.setupCalls.Load(); calls != 0 {
		t.Fatalf("volume manager SetupStorage was called %d times for a mismatched claim UID", calls)
	}
}

func TestPartitionManagerRequiresManagerAuthorizationForMatchingLiveClaim(t *testing.T) {
	backend := &countingBackend{}
	manager := &countingVolumeManager{}
	plugins.RegisterTargetBackend(backend)
	plugins.RegisterVolumeManager(manager)

	claim := &storagev1alpha1.NVMeDeviceClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "device-owner", Namespace: "default", UID: types.UID("claim-uid")},
		Spec:       storagev1alpha1.NVMeDeviceClaimSpec{SerialNumber: "CLAIMED-SERIAL"},
		Status: storagev1alpha1.NVMeDeviceClaimStatus{
			Active:        true,
			MatchedDevice: "node-a-8ccd10f0f1fc67e8a20b124d7f41ac70",
			NodeName:      "node-a",
		},
	}
	claimRef := &storagev1alpha1.NVMeDeviceClaimReference{
		Namespace: claim.Namespace,
		Name:      claim.Name,
		UID:       claim.UID,
	}
	device := &storagev1alpha1.NVMeDevice{
		ObjectMeta: metav1.ObjectMeta{Name: claim.Status.MatchedDevice},
		Spec: storagev1alpha1.NVMeDeviceSpec{
			NodeName:      "node-a",
			PCIAddress:    "0000:01:00.0",
			SerialNumber:  claim.Spec.SerialNumber,
			TotalCapacity: resource.MustParse("1Gi"),
		},
		Status: storagev1alpha1.NVMeDeviceStatus{
			State:    storagev1alpha1.NVMeDeviceStateClaimed,
			ClaimRef: claimRef,
		},
	}
	partition := &storagev1alpha1.NVMePartition{
		ObjectMeta: metav1.ObjectMeta{Name: "authorized-volume", Namespace: "default", UID: types.UID("authorized-volume-uid")},
		Spec: storagev1alpha1.NVMePartitionSpec{
			Size:                     resource.MustParse("100Mi"),
			NodeName:                 "node-a",
			ParentDeviceSerialNumber: claim.Spec.SerialNumber,
			ClaimRef: &storagev1alpha1.NVMeDeviceClaimReference{
				Namespace: claimRef.Namespace,
				Name:      claimRef.Name,
				UID:       claimRef.UID,
			},
			TargetBackend: backend.Name(),
			VolumeManager: manager.Name(),
		},
	}
	testClient := newPartitionManagerClient(t, claim, device, partition)
	reconciler := &PartitionManager{Client: testClient, NodeName: "node-a", probe: testControllerProbe(t, claim.Spec.SerialNumber)}
	_, _ = reconciler.Reconcile(context.Background(), reconcile.Request{
		NamespacedName: types.NamespacedName{Name: partition.Name, Namespace: partition.Namespace},
	})

	if calls := backend.setupCalls.Load(); calls != 0 {
		t.Fatalf("backend SetupDevice was called %d times without manager placement authorization", calls)
	}
	var actual storagev1alpha1.NVMePartition
	if err := testClient.Get(context.Background(), types.NamespacedName{Name: partition.Name, Namespace: partition.Namespace}, &actual); err != nil {
		t.Fatal(err)
	}
	condition := meta.FindStatusCondition(actual.Status.Conditions, claimAuthorizationCondition)
	if condition == nil || condition.Status != metav1.ConditionFalse || condition.Reason != placementNotAuthorizedReason {
		t.Fatalf("authorization condition = %#v, want False/PlacementNotAuthorized", condition)
	}

	entry, err := placementauth.Reservation(&actual, device)
	if err != nil {
		t.Fatal(err)
	}
	if err := testClient.Get(t.Context(), client.ObjectKeyFromObject(device), device); err != nil {
		t.Fatal(err)
	}
	device.Status.Reservations = []storagev1alpha1.DeviceReservation{entry}
	if err := testClient.Status().Update(t.Context(), device); err != nil {
		t.Fatal(err)
	}
	authorizeTestPlacement(&actual)
	if err := testClient.Status().Update(context.Background(), &actual); err != nil {
		t.Fatal(err)
	}
	_, _ = reconciler.Reconcile(context.Background(), reconcile.Request{
		NamespacedName: types.NamespacedName{Name: partition.Name, Namespace: partition.Namespace},
	})
	if calls := backend.setupCalls.Load(); calls != 1 {
		t.Fatalf("backend SetupDevice was called %d times after manager authorization, want 1", calls)
	}
	if err := testClient.Get(context.Background(), types.NamespacedName{Name: partition.Name, Namespace: partition.Namespace}, &actual); err != nil {
		t.Fatal(err)
	}
	condition = meta.FindStatusCondition(actual.Status.Conditions, claimAuthorizationCondition)
	if condition == nil || condition.Status != metav1.ConditionTrue || condition.Reason != "ClaimOwnershipVerified" {
		t.Fatalf("authorization condition = %#v, want True/ClaimOwnershipVerified", condition)
	}
}

func TestPartitionManagerRecoversExistingAllocationWhileDeviceIsTemporarilyUnavailable(t *testing.T) {
	backend := &countingBackend{}
	manager := &countingVolumeManager{}
	plugins.RegisterTargetBackend(backend)
	plugins.RegisterVolumeManager(manager)

	claim := &storagev1alpha1.NVMeDeviceClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "recovery-owner", Namespace: "default", UID: types.UID("recovery-claim-uid")},
		Spec:       storagev1alpha1.NVMeDeviceClaimSpec{SerialNumber: "RECOVERY-SERIAL"},
		Status: storagev1alpha1.NVMeDeviceClaimStatus{
			Active: false, MatchedDevice: "node-a-recovery-serial", NodeName: "node-a",
		},
	}
	claimRef := &storagev1alpha1.NVMeDeviceClaimReference{
		Namespace: claim.Namespace, Name: claim.Name, UID: claim.UID,
	}
	device := &storagev1alpha1.NVMeDevice{
		ObjectMeta: metav1.ObjectMeta{Name: claim.Status.MatchedDevice},
		Spec: storagev1alpha1.NVMeDeviceSpec{
			NodeName: "node-a", PCIAddress: "0000:01:00.0", SerialNumber: claim.Spec.SerialNumber,
			TotalCapacity: resource.MustParse("1Gi"),
		},
		Status: storagev1alpha1.NVMeDeviceStatus{
			State: storagev1alpha1.NVMeDeviceStateUnavailable, ClaimRef: claimRef,
		},
	}
	partition := &storagev1alpha1.NVMePartition{
		ObjectMeta: metav1.ObjectMeta{Name: "recovering-volume", Namespace: "default", UID: "recovery-uid"},
		Spec: storagev1alpha1.NVMePartitionSpec{
			Size: resource.MustParse("100Mi"), NodeName: "node-a",
			ParentDeviceSerialNumber: claim.Spec.SerialNumber, ClaimRef: claimRef,
			TargetBackend: backend.Name(), VolumeManager: manager.Name(),
		},
	}
	partition.Status.ExternalID, partition.Status.VolumeID = identitiesForPartition(partition)
	manager.observed = plugins.VolumeIdentity{VolumeName: partition.Status.ExternalID, BackendVolumeID: "/dev/nvme0n1p1", DiskUUID: "original-disk", PartitionUUID: "original-part", StartBytes: 1 << 20, EndBytes: (101 << 20) - 1, CapacityBytes: 100 << 20}
	storeIdentity(&partition.Status, manager.observed)
	testClient := newPartitionManagerClient(t, claim, device, partition)
	reconciler := &PartitionManager{Client: testClient, NodeName: "node-a", probe: testControllerProbe(t, claim.Spec.SerialNumber)}
	_, err := reconciler.Reconcile(context.Background(), reconcile.Request{
		NamespacedName: types.NamespacedName{Name: partition.Name, Namespace: partition.Namespace},
	})

	if err != nil || backend.exportCalls.Load() != 1 || manager.createCalls.Load() != 0 || manager.setupCalls.Load() != 0 {
		t.Fatalf("verified allocation recovery failed or repeated creation: %v", err)
	}
}

func TestInvalidPluginConfigurationBecomesTerminalStatus(t *testing.T) {
	partition := &storagev1alpha1.NVMePartition{
		ObjectMeta: metav1.ObjectMeta{Name: "invalid-plugin", Namespace: "default"},
		Spec: storagev1alpha1.NVMePartitionSpec{
			Size:          resource.MustParse("100Mi"),
			NodeName:      "node-a",
			TargetBackend: "not-registered",
		},
	}
	testClient := newPartitionManagerClient(t, partition)
	reconciler := &PartitionManager{Client: testClient, NodeName: "node-a"}
	result, err := reconciler.Reconcile(context.Background(), reconcile.Request{
		NamespacedName: types.NamespacedName{Name: partition.Name, Namespace: partition.Namespace},
	})
	if err != nil || result.RequeueAfter != 0 {
		t.Fatalf("permanent configuration error should be terminal, got result=%#v err=%v", result, err)
	}
	var actual storagev1alpha1.NVMePartition
	if getErr := testClient.Get(context.Background(), types.NamespacedName{Name: partition.Name, Namespace: partition.Namespace}, &actual); getErr != nil {
		t.Fatal(getErr)
	}
	if actual.Status.State != storagev1alpha1.NVMePartitionStateFailed {
		t.Fatalf("state = %q, want Failed", actual.Status.State)
	}
	condition := meta.FindStatusCondition(actual.Status.Conditions, partitionProvisioningCondition)
	if condition == nil || condition.Status != metav1.ConditionFalse || condition.Reason != "TerminalInvalidBackend" || condition.ObservedGeneration != actual.Generation {
		t.Fatalf("provisioning condition = %#v, want terminal invalid-backend condition for the observed generation", condition)
	}
	result, err = reconciler.Reconcile(context.Background(), reconcile.Request{
		NamespacedName: types.NamespacedName{Name: partition.Name, Namespace: partition.Namespace},
	})
	if err != nil || result.RequeueAfter != 0 {
		t.Fatalf("persisted terminal failure hot-looped, got result=%#v err=%v", result, err)
	}
}

func TestRetryablePartitionFailureIsAttemptedAgain(t *testing.T) {
	backend := &transientSetupBackend{}
	manager := &countingVolumeManager{}
	plugins.RegisterTargetBackend(backend)
	plugins.RegisterVolumeManager(manager)
	claim := &storagev1alpha1.NVMeDeviceClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "retry-owner", Namespace: "default", UID: types.UID("retry-claim-uid")},
		Spec:       storagev1alpha1.NVMeDeviceClaimSpec{SerialNumber: "RETRY-SERIAL"},
		Status: storagev1alpha1.NVMeDeviceClaimStatus{
			Active: true, MatchedDevice: "node-a-retry-serial", NodeName: "node-a",
		},
	}
	claimRef := &storagev1alpha1.NVMeDeviceClaimReference{Namespace: claim.Namespace, Name: claim.Name, UID: claim.UID}
	device := &storagev1alpha1.NVMeDevice{
		ObjectMeta: metav1.ObjectMeta{Name: claim.Status.MatchedDevice},
		Spec: storagev1alpha1.NVMeDeviceSpec{
			NodeName: "node-a", PCIAddress: "0000:01:00.0", SerialNumber: claim.Spec.SerialNumber,
			TotalCapacity: resource.MustParse("1Gi"),
		},
		Status: storagev1alpha1.NVMeDeviceStatus{State: storagev1alpha1.NVMeDeviceStateClaimed, ClaimRef: claimRef},
	}
	partition := &storagev1alpha1.NVMePartition{
		ObjectMeta: metav1.ObjectMeta{Name: "retry-volume", Namespace: "default"},
		Spec: storagev1alpha1.NVMePartitionSpec{
			Size: resource.MustParse("100Mi"), NodeName: "node-a", ParentDeviceSerialNumber: claim.Spec.SerialNumber,
			ClaimRef: claimRef, TargetBackend: backend.Name(), VolumeManager: manager.Name(),
		},
	}
	authorizeTestPlacement(partition)
	testClient := newPartitionManagerClient(t, claim, device, partition)
	reconciler := &PartitionManager{Client: testClient, NodeName: "node-a"}
	reconciler.probe = testControllerProbe(t, claim.Spec.SerialNumber)
	scan := reconciler.probe.scan
	reconciler.probe.scan = func(policy discoveryPolicy) ([]HardwareNVMe, error) {
		if backend.setupCalls.Load() >= 2 {
			return nil, errors.New("temporary device rediscovery failure")
		}
		return scan(policy)
	}
	request := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(partition)}
	if _, err := reconciler.Reconcile(context.Background(), request); err == nil {
		t.Fatal("temporary SetupDevice failure unexpectedly returned nil")
	}
	var failed storagev1alpha1.NVMePartition
	if err := testClient.Get(context.Background(), request.NamespacedName, &failed); err != nil {
		t.Fatal(err)
	}
	condition := meta.FindStatusCondition(failed.Status.Conditions, partitionProvisioningCondition)
	if condition == nil || condition.Reason != "RetryableDeviceSetupFailed" {
		t.Fatalf("provisioning condition = %#v, want retryable setup failure", condition)
	}
	_, _ = reconciler.Reconcile(context.Background(), request)
	if calls := backend.setupCalls.Load(); calls != 2 {
		t.Fatalf("SetupDevice calls = %d, want retry after transient failure", calls)
	}
	var actualDevice storagev1alpha1.NVMeDevice
	if err := testClient.Get(context.Background(), client.ObjectKeyFromObject(device), &actualDevice); err != nil {
		t.Fatal(err)
	}
	if actualDevice.Status.ActiveBackend != "" {
		t.Fatalf("active backend = %q after device rediscovery failure, want empty", actualDevice.Status.ActiveBackend)
	}
	if calls := manager.setupCalls.Load(); calls != 0 {
		t.Fatalf("volume SetupStorage calls = %d after rediscovery failure, want 0", calls)
	}
}

func TestExportObservationFailureRequeuesWithoutReprovisioning(t *testing.T) {
	partition := &storagev1alpha1.NVMePartition{
		ObjectMeta: metav1.ObjectMeta{Name: "existing-export", Namespace: "default"},
		Status: storagev1alpha1.NVMePartitionStatus{
			State:           storagev1alpha1.NVMePartitionStateExported,
			NQN:             testNQN,
			BackendVolumeID: "store/volume-id",
			PortalPort:      4420,
		},
	}
	reconciler := &PartitionManager{Client: newPartitionManagerClient(t, partition), NodeName: "node-a"}
	handled, result, err := reconciler.reconcileExportedPartition(context.Background(), partition, &unavailableExportBackend{})
	if err != nil || !handled {
		t.Fatalf("observation failure returned handled=%t result=%#v err=%v", handled, result, err)
	}
	if result.RequeueAfter != 5*time.Second {
		t.Fatalf("requeue = %s, want 5s non-mutating retry", result.RequeueAfter)
	}
}

func TestSPDKTeardownPassesThePersistedLvolIdentity(t *testing.T) {
	originalSPDK, err := plugins.GetTargetBackend("spdk")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { plugins.RegisterTargetBackend(originalSPDK) })
	plugins.RegisterTargetBackend(&namedTestBackend{name: "spdk"})
	manager := &recordingDeleteManager{}
	plugins.RegisterVolumeManager(manager)

	now := metav1.Now()
	partition := &storagev1alpha1.NVMePartition{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "spdk-delete",
			Namespace:         "default",
			Finalizers:        []string{partitionFinalizer},
			DeletionTimestamp: &now,
		},
		Spec: storagev1alpha1.NVMePartitionSpec{
			Size:                     resource.MustParse("100Mi"),
			NodeName:                 "node-a",
			ParentDeviceSerialNumber: "SERIAL-1",
			TargetBackend:            "spdk",
			VolumeManager:            manager.Name(),
		},
		Status: storagev1alpha1.NVMePartitionStatus{
			NQN: volumeidentity.NQN("volume-id"), ExternalID: "volume-id", AllocatedCapacity: resource.MustParse("100Mi"),
			BackendVolumeID: "lvs_node-a-serial-1n1/volume-id",
			SPDKBaseBdev:    "node-a-serial-1n1",
			SPDKLvstoreName: "lvs_node-a-serial-1n1",
			SPDKLvstoreUUID: "store-uuid",
			SPDKLvolName:    "volume-id",
			SPDKLvolUUID:    "lvol-uuid",
		},
	}
	testClient := newPartitionManagerClient(t, partition)
	reconciler := &PartitionManager{Client: testClient, NodeName: "node-a"}
	_, err = reconciler.Reconcile(context.Background(), reconcile.Request{
		NamespacedName: types.NamespacedName{Name: partition.Name, Namespace: partition.Namespace},
	})
	if err != nil {
		t.Fatalf("Reconcile returned error: %v", err)
	}
	wantIdentity := plugins.VolumeIdentity{
		BackendVolumeID: "lvs_node-a-serial-1n1/volume-id",
		CapacityBytes:   100 << 20,
		BaseBdev:        "node-a-serial-1n1",
		VolumeStoreName: "lvs_node-a-serial-1n1",
		VolumeStoreUUID: "store-uuid",
		VolumeName:      "volume-id",
		VolumeUUID:      "lvol-uuid",
	}
	if manager.identity != wantIdentity {
		t.Fatalf("teardown identity = %#v, want %#v", manager.identity, wantIdentity)
	}
}

func TestSPDKTeardownRetriesAfterUnexportBeforeLvolDeletion(t *testing.T) {
	originalSPDK, err := plugins.GetTargetBackend("spdk")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { plugins.RegisterTargetBackend(originalSPDK) })
	backend := &namedTestBackend{name: "spdk"}
	plugins.RegisterTargetBackend(backend)
	manager := &retryDeleteManager{}
	plugins.RegisterVolumeManager(manager)

	now := metav1.Now()
	partition := &storagev1alpha1.NVMePartition{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "retry-spdk-delete",
			Namespace:         "default",
			Finalizers:        []string{partitionFinalizer},
			DeletionTimestamp: &now,
		},
		Spec: storagev1alpha1.NVMePartitionSpec{
			Size: resource.MustParse("64Mi"), NodeName: "node-a",
			ParentDeviceSerialNumber: "SERIAL-1",
			TargetBackend:            "spdk",
			VolumeManager:            manager.Name(),
		},
		Status: storagev1alpha1.NVMePartitionStatus{
			NQN:             volumeidentity.NQN("volume"),
			BackendVolumeID: "store/volume", ExternalID: "volume", AllocatedCapacity: resource.MustParse("64Mi"),
			SPDKBaseBdev: "diskn1", SPDKLvstoreName: "store", SPDKLvstoreUUID: "store-id", SPDKLvolName: "volume", SPDKLvolUUID: "volume-id",
		},
	}
	testClient := newPartitionManagerClient(t, partition)
	reconciler := &PartitionManager{Client: testClient, NodeName: "node-a"}
	request := reconcile.Request{NamespacedName: types.NamespacedName{Name: partition.Name, Namespace: partition.Namespace}}

	if _, err := reconciler.Reconcile(context.Background(), request); err == nil {
		t.Fatal("first teardown unexpectedly succeeded after simulated lvol deletion crash")
	}
	var retained storagev1alpha1.NVMePartition
	if err := testClient.Get(context.Background(), request.NamespacedName, &retained); err != nil {
		t.Fatal(err)
	}
	if len(retained.Finalizers) != 1 || retained.Finalizers[0] != partitionFinalizer {
		t.Fatalf("cleanup finalizer was removed after partial failure: %v", retained.Finalizers)
	}

	if _, err := reconciler.Reconcile(context.Background(), request); err != nil {
		t.Fatalf("retry teardown returned error: %v", err)
	}
	if manager.calls.Load() != 2 || backend.unexportCalls.Load() != 2 {
		t.Fatalf("retry calls: delete=%d unexport=%d, want 2 each", manager.calls.Load(), backend.unexportCalls.Load())
	}
	var cleaned storagev1alpha1.NVMePartition
	if err := testClient.Get(context.Background(), request.NamespacedName, &cleaned); err == nil {
		if len(cleaned.Finalizers) != 0 {
			t.Fatalf("cleanup finalizer remains after verified retry: %v", cleaned.Finalizers)
		}
	} else if !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
}

func f31Objects() (*storagev1alpha1.NVMePartition, *storagev1alpha1.NVMeVolumeAttachment) {
	part := &storagev1alpha1.NVMePartition{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "f31-volume", UID: "part-uid", Finalizers: []string{partitionFinalizer}},
		Spec:       storagev1alpha1.NVMePartitionSpec{RequestFingerprint: "test-fingerprint"},
		Status:     storagev1alpha1.NVMePartitionStatus{State: storagev1alpha1.NVMePartitionStateExported, NQN: testNQN},
	}
	a := &storagev1alpha1.NVMeVolumeAttachment{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: part.Namespace, Name: attachmentidentity.Name(part.UID), UID: "a-uid",
			Annotations: map[string]string{attachmentidentity.FingerprintAnnotation: part.Spec.RequestFingerprint},
		},
		Spec: storagev1alpha1.NVMeVolumeAttachmentSpec{
			VolumeRef: storagev1alpha1.NVMeVolumeReference{Name: part.Name, UID: string(part.UID)},
			NodeID:    "node-a", HostNQN: attachmentidentity.HostNQN("node-a"), AttachmentID: "lifetime-a",
		},
	}
	return part, a
}

func checkDegradedGrant(t *testing.T, manager *PartitionManager, part *storagev1alpha1.NVMePartition, during bool) {
	t.Helper()
	ctx := t.Context()
	backend := &recordingHostAccessBackend{}
	degrade := func() {
		var node storagev1alpha1.RDMAStorageNode
		if err := manager.Get(ctx, client.ObjectKey{Name: manager.NodeName}, &node); err != nil {
			t.Fatal(err)
		}
		inventory := meta.FindStatusCondition(node.Status.Conditions, storagev1alpha1.NVMeInventoryReadyCondition)
		inventory.Status, inventory.Reason = metav1.ConditionFalse, publicationFailedReason
		if err := manager.Status().Update(ctx, &node); err != nil {
			t.Fatal(err)
		}
	}
	wantCalls := 0
	if during {
		backend.onAccess = degrade
		wantCalls = 1
	} else {
		degrade()
	}
	err := manager.reconcileAttachmentAccess(ctx, part, backend)
	current, readErr := manager.attachmentForPartition(ctx, part)
	if err == nil || readErr != nil || current == nil || current.Status.ObservedAttachmentID != "" || len(backend.hosts) != wantCalls {
		t.Fatalf("unexpected grant result: %v, %v, %v, %v", err, readErr, current, backend.hosts)
	}
}

func TestF30AgentSerializesGrants(t *testing.T) {
	const duringGrant = "during grant"
	for _, scenario := range []string{"grant", "terminating", "changed fingerprint", "stale request", "before grant", duringGrant} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			part, a := f31Objects()
			manager, placed, _, _ := guardFixture(t)
			part.Spec.Size = placed.Spec.Size
			part.Spec.TargetBackend = placed.Spec.TargetBackend
			part.Spec.ClaimRef = placed.Spec.ClaimRef
			part.Spec.NodeName = placed.Spec.NodeName
			part.Spec.ParentDeviceSerialNumber = placed.Spec.ParentDeviceSerialNumber
			var d storagev1alpha1.NVMeDevice
			if err := manager.Get(ctx, client.ObjectKey{Name: "disk"}, &d); err != nil {
				t.Fatal(err)
			}
			entry, err := placementauth.Reservation(part, &d)
			if err != nil {
				t.Fatal(err)
			}
			d.Status.Reservations = append(d.Status.Reservations, entry)
			if err := manager.Status().Update(ctx, &d); err != nil {
				t.Fatal(err)
			}
			live := part.DeepCopy()
			switch scenario {
			case "changed fingerprint":
				live.Spec.RequestFingerprint = "changed"
			case "stale request":
				a.Annotations[attachmentidentity.FingerprintAnnotation] = "stale"
			}
			if err := manager.Create(ctx, live); err != nil {
				t.Fatal(err)
			}
			live.Status = part.Status
			if err := manager.Status().Update(ctx, live); err != nil {
				t.Fatal(err)
			}
			if scenario == "terminating" {
				if err := manager.Delete(ctx, live); err != nil {
					t.Fatal(err)
				}
			}
			if err := manager.Create(ctx, a); err != nil {
				t.Fatal(err)
			}
			switch scenario {
			case "before grant", duringGrant:
				checkDegradedGrant(t, manager, part, scenario == duringGrant)
				return
			}
			backend := &recordingHostAccessBackend{}
			err = manager.reconcileAttachmentAccess(ctx, part, backend)
			if scenario != "grant" {
				for _, host := range backend.hosts {
					if host != "" {
						t.Fatalf("granted stale host %s", host)
					}
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var stored storagev1alpha1.NVMePartition
			if err := manager.Get(ctx, client.ObjectKeyFromObject(part), &stored); err != nil {
				t.Fatal(err)
			}
			current, err := manager.attachmentForPartition(ctx, part)
			if err != nil || current == nil || stored.Annotations[attachmentidentity.GrantAnnotation] != string(current.UID) ||
				len(current.Finalizers) != 1 || current.Finalizers[0] != attachmentidentity.Finalizer ||
				current.Status.ObservedAttachmentID != a.Spec.AttachmentID || len(backend.hosts) != 1 || backend.hosts[0] != a.Spec.HostNQN {
				t.Fatalf("reservation=%v attachment=%v hosts=%v err=%v", stored.Annotations, current, backend.hosts, err)
			}
		})
	}
}

type replaceAfterDelete struct {
	client.Client
	replacement *storagev1alpha1.NVMeVolumeAttachment
	t           *testing.T
}

func (c replaceAfterDelete) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	pre := (&client.DeleteOptions{}).ApplyOptions(opts).Preconditions
	if pre == nil || pre.UID == nil || *pre.UID != obj.GetUID() || pre.ResourceVersion == nil || *pre.ResourceVersion != obj.GetResourceVersion() {
		c.t.Fatal("agent cleanup omitted attachment preconditions")
	}
	if err := c.Client.Delete(ctx, obj, opts...); err != nil {
		return err
	}
	return c.Create(ctx, c.replacement)
}

func TestF31AgentPreservesReplacement(t *testing.T) {
	ctx := t.Context()
	part, old := f31Objects()
	next := old.DeepCopy()
	next.UID = "replacement-uid"
	next.Finalizers = []string{attachmentidentity.Finalizer}
	// Deliberately reuse AttachmentID to independently exercise the UID check.
	c := newPartitionManagerClient(t, part, old)
	manager := &PartitionManager{Client: replaceAfterDelete{Client: c, replacement: next, t: t}}
	if err := manager.removePendingBeforeTeardown(ctx, part); err == nil {
		t.Fatal("cleanup continued against replacement")
	}
	if err := manager.setAttachmentCondition(ctx, old, metav1.ConditionTrue, "Stale", "late grant"); err == nil {
		t.Fatal("stale status write accepted")
	}
	current, err := manager.attachmentForPartition(ctx, part)
	if err != nil || current == nil || current.UID != next.UID || current.ResourceVersion != next.ResourceVersion ||
		len(current.Finalizers) != 1 || current.Status.ObservedAttachmentID != "" || current.DeletionTimestamp != nil {
		t.Fatalf("replacement changed: %v, %v", current, err)
	}
}
