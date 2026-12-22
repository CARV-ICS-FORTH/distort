package agent

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	storage "distort/api/v1alpha1"
	"distort/internal/agent/plugins"
	"distort/internal/attachment"
	"distort/internal/placementauth"
	"distort/internal/rdmahealth"
	"distort/internal/volumeidentity"
)

// Only the provider and consumer data path are simulated. No creation,
// formatting, initialization or deletion method is available to recovery.
type recoveryTarget struct {
	plugins.TargetBackend
	backend string
	offline bool
	exports map[string]string
	hosts   map[string]string
}

func (b *recoveryTarget) Name() string { return b.backend }
func (b *recoveryTarget) CheckExport(_ context.Context, nqn, path, ip string, port int, _ map[string]string) error {
	if b.offline {
		return &plugins.ExportObservationError{Err: errors.New("target unreachable")}
	}
	if b.exports[nqn] != path || ip != testRDMAIPv4 || port != 4420 {
		return errors.New("wrong export")
	}
	return nil
}
func (b *recoveryTarget) ReconcileHostAccess(_ context.Context, nqn, host string) error {
	if b.offline || host != attachment.HostNQN("remote") || b.exports[nqn] == "" {
		return errors.New("invalid grant")
	}
	b.hosts[nqn] = host
	return nil
}

func (b *recoveryTarget) RevokeHost(_ context.Context, req plugins.Revocation) error {
	if b.offline || b.hosts[req.NQN] != req.HostNQN || b.exports[req.NQN] != req.Volume.BackendVolumeID {
		return errors.New("cannot verify original session")
	}
	delete(b.hosts, req.NQN)
	return nil
}

type recoveryStore struct {
	plugins.VolumeManager
	ids map[string]plugins.VolumeIdentity
}

func (s recoveryStore) Name() string { return "recovery-store" }
func (s recoveryStore) InspectVolume(_ context.Context, _, _, name string, _ int64) (plugins.VolumeIdentity, error) {
	return s.ids[name], nil
}

func TestF44RecoverAcknowledgedWrites(t *testing.T) {
	const recoveryBase = "diskn1"
	for _, backend := range []string{"kernel", "spdk"} {
		t.Run(backend, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			p, first, _, _ := guardFixture(t)
			target := &recoveryTarget{backend: backend, exports: map[string]string{}, hosts: map[string]string{}}
			store := recoveryStore{ids: map[string]plugins.VolumeIdentity{}}
			previous, err := plugins.GetTargetBackend(backend)
			must(err)
			t.Cleanup(func() { plugins.RegisterTargetBackend(previous) })
			plugins.RegisterTargetBackend(target)
			plugins.RegisterVolumeManager(store)
			if backend == spdkTargetBackend {
				writeDiscoveryFile(t, p.probe.usage.proc+"/sys/kernel/random/boot_id", "initial")
				p.probe.driver = func(string) (string, error) { return vfioDriver, nil }
				p.probe.driverLink = func(string) (os.FileInfo, error) { return os.Lstat(p.probe.usage.block + "/nvme0n1/device") }
				p.probe.scan = func(discoveryPolicy) ([]HardwareNVMe, error) {
					return []HardwareNVMe{{SPDK: true, Name: recoveryBase, SerialNumber: testSerial, PCIAddress: testPCI, TotalBytes: 1 << 30}}, nil
				}
			}
			var device storage.NVMeDevice
			must(p.Get(ctx, client.ObjectKey{Name: "disk"}, &device))
			device.Status.Reservations = nil
			device.Status.ActiveBackend = backend
			parts := make([]*storage.NVMePartition, 0, 2)
			for i := range 2 {
				part := first.DeepCopy()
				if i == 1 {
					part.ObjectMeta = metav1.ObjectMeta{Name: "sibling", Namespace: first.Namespace, UID: "sibling-uid", Generation: 1}
					authorizeTestPlacement(part)
					must(p.Create(ctx, part))
				}
				part.Spec.TargetBackend = backend
				part.Spec.VolumeManager = store.Name()
				part.Finalizers = []string{partitionFinalizer}
				must(p.Update(ctx, part))
				part.Status.ExternalID, part.Status.VolumeID = identitiesForPartition(part)
				part.Status.NQN = volumeidentity.NQN(part.Status.ExternalID)
				part.Status.PortalIP, part.Status.PortalPort = testRDMAIPv4, 4420
				part.Status.State, part.Status.AllocationPhase = storage.NVMePartitionStateExported, allocationPublishing
				id := plugins.VolumeIdentity{VolumeName: part.Status.ExternalID, CapacityBytes: part.Spec.Size.Value()}
				if backend == "kernel" {
					id.DiskUUID, id.PartitionUUID = "disk-guid", string(part.UID)
					id.BackendVolumeID = fmt.Sprintf("/dev/nvme0n1p%d", i+1)
					id.StartBytes = 1<<20 + int64(i)*id.CapacityBytes
					id.EndBytes = id.StartBytes + id.CapacityBytes - 1
				} else {
					id.BaseBdev, id.VolumeStoreName, id.VolumeStoreUUID = recoveryBase, "lvs_diskn1", "store-guid"
					id.VolumeUUID, id.BackendVolumeID = string(part.UID), id.VolumeStoreName+"/"+id.VolumeName
				}
				store.ids[id.VolumeName] = id
				target.exports[part.Status.NQN] = id.BackendVolumeID
				storeIdentity(&part.Status, id)
				authorizeTestPlacement(part)
				must(p.Status().Update(ctx, part))
				entry, err := placementauth.Reservation(part, &device)
				must(err)
				device.Status.Reservations = append(device.Status.Reservations, entry)
				_, a := f31Objects()
				a.Name, a.UID = attachment.Name(part.UID), types.UID("attachment-"+part.Name)
				a.Spec.VolumeRef = storage.NVMeVolumeReference{Name: part.Name, UID: string(part.UID)}
				a.Spec.NodeID, a.Spec.HostNQN, a.Spec.AttachmentID = "remote", attachment.HostNQN("remote"), string(a.UID)
				a.Annotations[attachment.FingerprintAnnotation] = part.Spec.RequestFingerprint
				must(p.Create(ctx, a))
				parts = append(parts, part)
			}
			must(p.Status().Update(ctx, &device))
			reconcileBoth := func(ready bool) {
				t.Helper()
				p = restartAgent(p)
				for _, part := range parts {
					req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(part)}
					result, err := p.Reconcile(ctx, req)
					must(err)
					current := readPartition(t, p, req)
					a, err := p.attachmentForPartition(ctx, current)
					must(err)
					if a == nil || string(a.UID) != "attachment-"+part.Name || !sameAllocation(part.Status, current.Status) || current.UID != part.UID ||
						meta.IsStatusConditionTrue(current.Status.Conditions, partitionProvisioningCondition) != ready ||
						(a.Status.ObservedAttachmentID == a.Spec.AttachmentID) != ready || (!ready && (result.RequeueAfter <= 0 || !meta.IsStatusConditionFalse(current.Status.Conditions, partitionProvisioningCondition))) {
						t.Fatalf("unexpected recovery state: %+v %+v", current.Status, a)
					}
				}
				var d storage.NVMeDevice
				must(p.Get(ctx, client.ObjectKeyFromObject(&device), &d))
				if !slices.Equal(d.Status.Reservations, device.Status.Reservations) {
					t.Fatal("outage changed commitments")
				}
			}
			media := t.TempDir()
			receipts := map[string][32]byte{}
			path := func(part *storage.NVMePartition, seq int) string {
				return filepath.Join(media, filepath.Base(target.exports[part.Status.NQN]), fmt.Sprint(seq))
			}
			syncRecords := func(seq int) {
				for _, part := range parts {
					if target.offline || target.hosts[part.Status.NQN] != attachment.HostNQN("remote") {
						t.Fatal("no verified writer")
					}
					record := fmt.Appendf(nil, "%s/%d", part.UID, seq)
					name := path(part, seq)
					must(os.MkdirAll(filepath.Dir(name), 0700))
					f, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
					must(err)
					_, err = f.Write(record)
					must(err)
					must(f.Sync())
					must(f.Close())
					receipts[string(record)] = sha256.Sum256(record)
				}
			}
			var node storage.RDMAStorageNode
			must(p.Get(ctx, client.ObjectKey{Name: p.NodeName}, &node))
			inventory := meta.FindStatusCondition(node.Status.Conditions, storage.NVMeInventoryReadyCondition)
			inventory.Status, inventory.Reason = metav1.ConditionFalse, publicationFailedReason
			must(p.Status().Update(ctx, &node))
			reconcileBoth(false)
			if len(target.hosts) != 0 {
				t.Fatal("granted host access during a partial inventory publication")
			}
			inventory = meta.FindStatusCondition(node.Status.Conditions, storage.NVMeInventoryReadyCondition)
			inventory.Status, inventory.Reason = metav1.ConditionTrue, "Verified"
			must(p.Status().Update(ctx, &node))
			reconcileBoth(true)
			syncRecords(1)
			target.offline = true
			reconcileBoth(false)
			target.offline = false
			target.hosts = map[string]string{}
			reconcileBoth(true)
			syncRecords(2)
			must(p.Get(ctx, client.ObjectKey{Name: p.NodeName}, &node))
			ready := meta.FindStatusCondition(node.Status.Conditions, rdmahealth.ReadyCondition)
			ready.Status = metav1.ConditionFalse
			must(p.Status().Update(ctx, &node))
			reconcileBoth(false)
			meta.FindStatusCondition(node.Status.Conditions, rdmahealth.ReadyCondition).Status = metav1.ConditionTrue
			must(p.Status().Update(ctx, &node))
			meta.FindStatusCondition(node.Status.Conditions, storage.NVMeInventoryReadyCondition).Status = metav1.ConditionUnknown
			must(p.Status().Update(ctx, &node))
			reconcileBoth(false)
			meta.FindStatusCondition(node.Status.Conditions, storage.NVMeInventoryReadyCondition).Status = metav1.ConditionTrue
			must(p.Status().Update(ctx, &node))
			node.Spec.RDMAIP = "192.0.2.20"
			must(p.Update(ctx, &node))
			reconcileBoth(false)
			node.Spec.RDMAIP = testRDMAIPv4
			must(p.Update(ctx, &node))
			reconcileBoth(true)
			syncRecords(3)
			for _, part := range parts {
				for seq := 1; seq <= 3; seq++ {
					record, err := os.ReadFile(path(part, seq))
					must(err)
					if sha256.Sum256(record) != receipts[fmt.Sprintf("%s/%d", part.UID, seq)] {
						t.Fatal("acknowledged record lost or crossed volumes")
					}
				}
			}
			checkInterruptedDetach(ctx, t, p, target, parts, &device)
			t.Log("verified six synced records, two ownership lifetimes, interrupted detach and both reservations")
		})
	}
}

func checkInterruptedDetach(ctx context.Context, t *testing.T, p *PartitionManager, target *recoveryTarget,
	parts []*storage.NVMePartition, device *storage.NVMeDevice,
) {
	t.Helper()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	// A detach during target failure must retain the fencing finalizer
	// until the original session can be positively revoked.
	req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(parts[0])}
	a, err := p.attachmentForPartition(ctx, parts[0])
	must(err)
	must(p.Delete(ctx, a))
	target.offline = true
	p = restartAgent(p)
	result, err := p.Reconcile(ctx, req)
	must(err)
	held, err := p.attachmentForPartition(ctx, parts[0])
	must(err)
	if held == nil || held.UID != a.UID || !slices.Contains(held.Finalizers, attachment.Finalizer) || result.RequeueAfter <= 0 ||
		!meta.IsStatusConditionTrue(readPartition(t, p, req).Status.Conditions, "CleanupBlocked") {
		t.Fatal("unverified detach released ownership")
	}
	target.offline = false
	_, err = restartAgent(p).Reconcile(ctx, req)
	must(err)
	held, err = p.attachmentForPartition(ctx, parts[0])
	must(err)
	var retained storage.NVMeDevice
	must(p.Get(ctx, client.ObjectKeyFromObject(device), &retained))
	if held != nil || target.hosts[parts[0].Status.NQN] != "" || target.hosts[parts[1].Status.NQN] != attachment.HostNQN("remote") ||
		!slices.Equal(retained.Status.Reservations, device.Status.Reservations) {
		t.Fatal("recovered detach changed sibling or released capacity")
	}
}
