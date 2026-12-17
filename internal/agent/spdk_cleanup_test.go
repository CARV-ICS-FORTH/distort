package agent

import (
	"context"
	"errors"
	"os"
	"slices"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	storage "distort/api/v1alpha1"
	"distort/internal/agent/plugins"
	"distort/internal/attachment"
	"distort/internal/volumeidentity"
)

const swappedController = "swapped"
const cleanupManagerName = "spdk-lvol"

// Only the simulated provider survives a restart. The embedded nil interfaces
// make unexpected allocation, setup, export or grant calls fail the test.
type coldTarget struct {
	plugins.TargetBackend
	id                           plugins.VolumeIdentity
	live                         []HardwareNVMe
	calls                        []string
	fail                         string
	revoked, unexported, deleted bool
}

func (b *coldTarget) Name() string { return spdkTargetBackend }
func (b *coldTarget) record(step string) error {
	b.calls = append(b.calls, step)
	if b.fail == step {
		b.fail = ""
		return errors.New("lost " + step + " reply")
	}
	return nil
}
func (b *coldTarget) OpenForCleanup(ctx context.Context, binding plugins.DeviceBinding, _ map[string]string, id plugins.VolumeIdentity) error {
	if _, ok := ctx.Deadline(); !ok || !binding.Userspace || binding.Name != "disk" || binding.PCIAddress != testPCI || id != b.id {
		return errors.New("unsafe controller recovery")
	}
	if err := binding.Recheck(); err != nil {
		return err
	}
	b.live = []HardwareNVMe{{SPDK: true, Name: "diskn1", SerialNumber: testSerial, PCIAddress: testPCI, TotalBytes: 1 << 30}}
	if b.fail == swappedController {
		b.live[0].SerialNumber = "wrong"
	}
	return b.record("open")
}
func (b *coldTarget) RevokeHost(_ context.Context, r plugins.Revocation) error {
	if r.Volume != b.id || r.NQN != volumeidentity.NQN(b.id.VolumeName) || r.HostNQN != attachment.HostNQN("node-a") {
		return errors.New("wrong revocation")
	}
	if b.revoked {
		return nil
	}
	b.revoked = true
	return b.record("revoke")
}
func (b *coldTarget) UnexportVolume(_ context.Context, nqn string) error {
	if !b.revoked || nqn != volumeidentity.NQN(b.id.VolumeName) {
		return errors.New("unverified detach")
	}
	if b.unexported {
		return nil
	}
	b.unexported = true
	return b.record("unexport")
}
func (b *coldTarget) VerifyCleanup(_ context.Context, id plugins.VolumeIdentity) error {
	if !b.deleted || !b.unexported || id != b.id {
		return errors.New("cleanup incomplete")
	}
	return b.record("verify")
}

type coldStore struct {
	plugins.VolumeManager
	target *coldTarget
}

func (m coldStore) Name() string { return cleanupManagerName }
func (m coldStore) DeleteVolume(_ context.Context, path, base, name string, id plugins.VolumeIdentity) error {
	b := m.target
	if !b.unexported || path != b.id.BaseBdev || base != path || name != b.id.VolumeName || id != b.id {
		return errors.New("wrong lvol")
	}
	if b.deleted {
		return nil
	}
	b.deleted = true
	return b.record("delete")
}

func coldFixture(t *testing.T) (*PartitionManager, *storage.NVMePartition, *coldTarget) {
	t.Helper()
	ctx := t.Context()
	p, part, _, _ := guardFixture(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	device, err := p.verifyProvisioningAuthorization(ctx, part)
	must(err)
	device.Status.ActiveBackend = spdkTargetBackend
	device.Status.Reservations[0].Backend = spdkTargetBackend
	must(p.Status().Update(ctx, device))
	must(p.Get(ctx, client.ObjectKeyFromObject(part), part))
	part.Spec.TargetBackend = spdkTargetBackend
	part.Spec.VolumeManager = cleanupManagerName
	part.Finalizers = []string{partitionFinalizer}
	must(p.Update(ctx, part))
	part.Status.ExternalID, part.Status.VolumeID = identitiesForPartition(part)
	part.Status.NQN = volumeidentity.NQN(part.Status.ExternalID)
	part.Status.AllocationPhase = allocationPublishing
	part.Status.State = storage.NVMePartitionStateExported
	b := &coldTarget{id: plugins.VolumeIdentity{BaseBdev: "diskn1", VolumeStoreName: "lvs_diskn1", VolumeStoreUUID: "original-store",
		VolumeName: part.Status.ExternalID, VolumeUUID: "original-uuid", CapacityBytes: part.Spec.Size.Value(), BackendVolumeID: "lvs_diskn1/" + part.Status.ExternalID}}
	storeIdentity(&part.Status, b.id)
	must(p.Status().Update(ctx, part))
	oldBackend, err := plugins.GetTargetBackend(b.Name())
	must(err)
	oldManager, err := plugins.GetVolumeManager(cleanupManagerName)
	must(err)
	t.Cleanup(func() { plugins.RegisterTargetBackend(oldBackend); plugins.RegisterVolumeManager(oldManager) })
	plugins.RegisterTargetBackend(b)
	plugins.RegisterVolumeManager(coldStore{target: b})
	writeDiscoveryFile(t, p.probe.usage.proc+"/sys/kernel/random/boot_id", "original-boot")
	p.probe.driver = func(string) (string, error) { return vfioDriver, nil }
	p.probe.driverLink = func(string) (os.FileInfo, error) { return os.Lstat(p.probe.usage.block + "/nvme0n1/device") }
	p.probe.scan = func(discoveryPolicy) ([]HardwareNVMe, error) { return b.live, nil }
	b.live = []HardwareNVMe{{SPDK: true, Name: "diskn1", SerialNumber: testSerial, PCIAddress: testPCI, TotalBytes: 1 << 30}}
	observed, err := p.checkController(ctx, part, device, spdkTargetBackend, true)
	must(err)
	must(p.recordBackend(ctx, device, spdkTargetBackend, observed))
	b.live = nil
	must(p.Delete(ctx, part))
	return restartAgent(p), part, b
}

func TestF33RestartAtCleanupBoundaries(t *testing.T) {
	ctx := t.Context()
	p, part, b := coldFixture(t)
	req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(part)}
	_, a := f31Objects()
	a.Name = attachment.Name(part.UID)
	a.Spec.VolumeRef = storage.NVMeVolumeReference{Name: part.Name, UID: string(part.UID)}
	a.Annotations = nil
	a.Finalizers = []string{attachment.Finalizer}
	if err := p.Create(ctx, a); err != nil {
		t.Fatal(err)
	}
	if err := p.Delete(ctx, a); err != nil {
		t.Fatal(err)
	}
	for i, fault := range []string{"revoke", "", "unexport", "delete", "verify", "finalizer", ""} {
		p = restartAgent(p)
		b.live = nil
		b.fail = fault
		original := p.Client
		if fault == "finalizer" {
			p.Client = failedFinalizerWrite{original}
		}
		_, err := p.Reconcile(ctx, req)
		p.Client = original
		if i == 6 {
			if err != nil || !apierrors.IsNotFound(p.Get(ctx, req.NamespacedName, &storage.NVMePartition{})) {
				t.Fatalf("final verification failed: %v", err)
			}
			break
		}
		got := readPartition(t, p, req)
		if !slices.Contains(got.Finalizers, partitionFinalizer) || backendVolumeIdentity(got.Status) != b.id || got.Spec.Size.Value() != b.id.CapacityBytes {
			t.Fatalf("lost allocation after %s", fault)
		}
		if i > 1 && err == nil {
			t.Fatalf("ignored lost %s reply", fault)
		}
		if fault != "" && !meta.IsStatusConditionTrue(got.Status.Conditions, "CleanupBlocked") {
			t.Fatalf("missing blocked status at %s: %v", fault, err)
		}
		current, err := p.attachmentForPartition(ctx, part)
		if err != nil || (current != nil) != (i == 0) {
			t.Fatalf("attachment at %s: %v %v", fault, current, err)
		}
	}
	want := []string{"open", "revoke", "open", "open", "unexport", "open", "delete", "open", "verify", "open", "verify", "open", "verify"}
	if !slices.Equal(b.calls, want) {
		t.Fatalf("unsafe recovery sequence: %v", b.calls)
	}
	t.Logf("restarted before every pass, provider calls %v", b.calls)
}

func TestF33ColdCleanupGuards(t *testing.T) {
	for _, fault := range []string{"reboot", "changed link", "kernel", "missing hardware", "excluded", "missing device", "replaced claim", "partial", "creating", swappedController, allocationPlanned} {
		t.Run(fault, func(t *testing.T) {
			ctx := t.Context()
			p, part, b := coldFixture(t)
			b.revoked = true
			req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(part)}
			switch fault {
			case "reboot":
				writeDiscoveryFile(t, p.probe.usage.proc+"/sys/kernel/random/boot_id", "new-boot")
			case "changed link":
				p.probe.driverLink = func(string) (os.FileInfo, error) { return os.Lstat(p.probe.usage.block + "/nvme0n2/device") }
			case "kernel":
				p.probe.driver = func(string) (string, error) { return nvmeDriver, nil }
			case "missing hardware":
				p.probe.driver = func(string) (string, error) { return "", os.ErrNotExist }
			case "excluded":
				t.Setenv("NVME_EXCLUDE_DEVICES", testPCI)
			case "missing device", "replaced claim":
				var d storage.NVMeDevice
				if err := p.Get(ctx, client.ObjectKey{Name: "disk"}, &d); err != nil {
					t.Fatal(err)
				}
				if fault == "missing device" {
					if err := p.Delete(ctx, &d); err != nil {
						t.Fatal(err)
					}
				} else {
					d.Status.ClaimRef.UID = "other"
					if err := p.Status().Update(ctx, &d); err != nil {
						t.Fatal(err)
					}
				}
			case "partial", "creating", allocationPlanned:
				part = readPartition(t, p, req)
				part.Status.SPDKLvolUUID = ""
				if fault == "creating" {
					part.Status.AllocationPhase = allocationCreating
				}
				if fault == allocationPlanned {
					part.Status = storage.NVMePartitionStatus{AllocationPhase: allocationPlanned, ExternalID: part.Status.ExternalID, VolumeID: part.Status.VolumeID, InitializationRequired: true}
				}
				if err := p.Status().Update(ctx, part); err != nil {
					t.Fatal(err)
				}
			case swappedController:
				b.fail = fault
			}
			_, err := p.Reconcile(ctx, req)
			if fault == allocationPlanned {
				if err != nil || !apierrors.IsNotFound(p.Get(ctx, req.NamespacedName, &storage.NVMePartition{})) || len(b.calls) != 0 {
					t.Fatal("never-allocated request required storage cleanup")
				}
				return
			}
			got := readPartition(t, p, req)
			if err == nil || len(got.Finalizers) == 0 || !meta.IsStatusConditionTrue(got.Status.Conditions, "CleanupBlocked") || len(b.calls) > 0 && (fault != swappedController || !slices.Equal(b.calls, []string{"open"})) {
				t.Fatalf("unsafe cleanup: err=%v calls=%v", err, b.calls)
			}
		})
	}
}

type failedFinalizerWrite struct{ client.Client }

func (c failedFinalizerWrite) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	if _, ok := obj.(*storage.NVMePartition); ok && !slices.Contains(obj.GetFinalizers(), partitionFinalizer) {
		return errors.New("API unavailable before finalizer release")
	}
	return c.Client.Patch(ctx, obj, patch, opts...)
}
