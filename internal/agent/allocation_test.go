package agent

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	storagev1alpha1 "distort/api/v1alpha1"
	"distort/internal/agent/plugins"
)

const replacementPartitionUUID = "replacement"

func TestF27MissingAllocationNeverCreatesReplacement(t *testing.T) {
	p, part, b, m := guardFixture(t)
	part.Status.BackendVolumeID = "/dev/nvme0n1p2"
	part.Status.ExternalID, part.Status.VolumeID = identitiesForPartition(part)
	part.Status.NQN = testNQN
	part.Status.State = storagev1alpha1.NVMePartitionStateFailed
	if err := p.Status().Update(t.Context(), part); err != nil {
		t.Fatal(err)
	}
	req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(part)}
	_, _ = p.Reconcile(t.Context(), req)
	var got storagev1alpha1.NVMePartition
	if err := p.Get(t.Context(), req.NamespacedName, &got); err != nil {
		t.Fatal(err)
	}
	if m.setupCalls.Load() != 0 || m.createCalls.Load() != 0 || b.exportCalls.Load() != 0 || got.Status.BackendVolumeID != part.Status.BackendVolumeID {
		t.Fatalf("recovery attempted setup=%d create=%d export=%d, backend changed from %q to %q", m.setupCalls.Load(), m.createCalls.Load(), b.exportCalls.Load(), part.Status.BackendVolumeID, got.Status.BackendVolumeID)
	}
}

func restartAgent(p *PartitionManager) *PartitionManager {
	return &PartitionManager{Client: p.Client, NodeName: p.NodeName, probe: p.probe}
}

func readPartition(t *testing.T, p *PartitionManager, req reconcile.Request) *storagev1alpha1.NVMePartition {
	t.Helper()
	var got storagev1alpha1.NVMePartition
	if err := p.Get(t.Context(), req.NamespacedName, &got); err != nil {
		t.Fatal(err)
	}
	return &got
}

func TestF27RecoveryVerifiesOriginalBeforeExportOrAccess(t *testing.T) {
	for _, fault := range []string{"missing storage", "missing partition", "changed disk", "changed guid", "changed extent", "capacity drift", "io error", "healthy export wrong media", "new linux path", "lost export"} {
		t.Run(fault, func(t *testing.T) {
			p, part, b, m := guardFixture(t)
			req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(part)}
			if _, err := p.Reconcile(t.Context(), req); err != nil {
				t.Fatal(err)
			}
			original := m.observed
			b.healthErr = errors.New("missing export")
			switch fault {
			case "missing storage":
				m.inspectErr = plugins.ErrStorageAbsent
			case "missing partition":
				m.inspectErr = plugins.ErrVolumeAbsent
			case "changed disk":
				m.observed.DiskUUID = "other-disk"
			case "changed guid":
				m.observed.PartitionUUID = replacementPartitionUUID
			case "changed extent":
				m.observed.StartBytes += 512
				m.observed.EndBytes += 512
			case "capacity drift":
				m.observed.CapacityBytes += 512
			case "io error":
				m.inspectErr = errors.New("I/O failure")
			case "healthy export wrong media":
				b.healthErr = nil
				m.observed.PartitionUUID = replacementPartitionUUID
			case "new linux path":
				m.observed.BackendVolumeID = "/dev/nvme7n1p1"
			}
			p = restartAgent(p)
			_, err := p.Reconcile(t.Context(), req)
			got := readPartition(t, p, req)
			ok := fault == "lost export" || fault == "new linux path"
			if ok {
				if err != nil || b.exportCalls.Load() != 2 || backendVolumeIdentity(got.Status) != m.observed {
					t.Fatalf("expected verified recovery, got %v %+v", err, got.Status)
				}
			} else {
				cond := meta.FindStatusCondition(got.Status.Conditions, partitionProvisioningCondition)
				if err == nil || cond == nil || cond.Reason != "RetryableStorageUnverified" || got.Status.State != storagev1alpha1.NVMePartitionStateFailed ||
					b.exportCalls.Load() != 1 || b.accessCalls.Load() != 0 || backendVolumeIdentity(got.Status) != original {
					t.Fatalf("unsafe recovery: %v %+v", err, got.Status)
				}
				m.observed, m.inspectErr = original, nil
				if _, err := p.Reconcile(t.Context(), req); err != nil {
					t.Fatal(err)
				}
				if b.exportCalls.Load() != 2 || backendVolumeIdentity(readPartition(t, p, req).Status) != original {
					t.Fatal("original media did not recover")
				}
			}
			if m.setupCalls.Load() != 1 || m.createCalls.Load() != 1 {
				t.Fatal("recovery repeated a storage mutation")
			}
		})
	}
}

func TestF27LostBackendResponses(t *testing.T) {
	for _, step := range []string{"setup", "create", "export"} {
		t.Run(step, func(t *testing.T) {
			p, part, b, m := guardFixture(t)
			req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(part)}
			fault := errors.New("lost acknowledgement")
			switch step {
			case "setup":
				m.setupErr = fault
			case "create":
				m.createErr = fault
			case "export":
				b.exportErr = fault
			}
			if _, err := p.Reconcile(t.Context(), req); !errors.Is(err, fault) {
				t.Fatalf("fault not observed: %v", err)
			}
			m.setupErr, m.createErr, b.exportErr = nil, nil, nil
			recorded := readPartition(t, p, req).Status
			want := map[string]string{"setup": allocationPreparing, "create": allocationCreating, "export": allocationPublishing}[step]
			if recorded.AllocationPhase != want {
				t.Fatalf("phase=%s want %s", recorded.AllocationPhase, want)
			}
			p = restartAgent(p)
			if _, err := p.Reconcile(t.Context(), req); err != nil {
				t.Fatal(err)
			}
			got := readPartition(t, p, req)
			if got.Status.State != storagev1alpha1.NVMePartitionStateExported || backendVolumeIdentity(got.Status) != m.observed || m.setupCalls.Load() != 1 || m.createCalls.Load() != 1 {
				t.Fatalf("restarted into unsafe state: %+v", got.Status)
			}
		})
	}
}

// Drop a status patch before the API receives it, or lose its successful
// response. In both cases restart without the first reconciler's memory.
type statusFaultClient struct {
	client.Client
	step       string
	after, hit bool
}

func (c *statusFaultClient) Status() client.SubResourceWriter {
	return &statusFaultWriter{SubResourceWriter: c.Client.Status(), fault: c}
}

type statusFaultWriter struct {
	client.SubResourceWriter
	fault *statusFaultClient
}

func (w *statusFaultWriter) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
	step := "backend"
	if part, ok := obj.(*storagev1alpha1.NVMePartition); ok {
		step = part.Status.AllocationPhase
		if step == "" {
			step = "authorization"
		}
		if part.Status.State == storagev1alpha1.NVMePartitionStateExported {
			step = "exported"
		}
	}
	fault := w.fault
	if fault.hit || step != fault.step {
		return w.SubResourceWriter.Patch(ctx, obj, patch, opts...)
	}
	fault.hit = true
	if fault.after {
		if err := w.SubResourceWriter.Patch(ctx, obj, patch, opts...); err != nil {
			return err
		}
	}
	return errors.New("injected status failure")
}

func TestF27RestartAtStatusBoundaries(t *testing.T) {
	for _, step := range []string{"authorization", allocationPlanned, "backend", allocationPreparing, allocationCreating, allocationVerified, allocationInitializing, allocationInitialized, allocationPublishing, "exported"} {
		for _, after := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s-after-%v", step, after), func(t *testing.T) {
				p, part, b, m := guardFixture(t)
				fault := &statusFaultClient{Client: p.Client, step: step, after: after}
				p.Client = fault
				req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(part)}
				if _, err := p.Reconcile(t.Context(), req); err == nil || !fault.hit {
					t.Fatalf("status fault not reached: %v", err)
				}
				p = restartAgent(p)
				p.Client = fault.Client
				_, err := p.Reconcile(t.Context(), req)
				got := readPartition(t, p, req)
				if m.setupCalls.Load() > 1 || m.createCalls.Load() > 1 {
					t.Fatal("repeated allocation after restart")
				}
				if after && (step == allocationPreparing || step == allocationCreating) {
					if err == nil || m.createCalls.Load() != 0 || b.exportCalls.Load() != 0 || got.Status.AllocationPhase != step {
						t.Fatalf("uncertain operation was replayed: %v %+v", err, got.Status)
					}
					return
				}
				want := int32(1)
				if step == allocationInitialized && !after {
					// Completion did not reach the API. Only a never-published
					// allocation may restart a full pass.
					want++
				}
				if got.Status.InitializationDurationMillis < 1 || m.initializeCalls.Load() != want {
					t.Fatalf("initialization count %d want %d: %+v", m.initializeCalls.Load(), want, got.Status)
				}
				if err != nil || got.Status.State != storagev1alpha1.NVMePartitionStateExported || m.createCalls.Load() != 1 || backendVolumeIdentity(got.Status) != m.observed {
					t.Fatalf("could not resume verified operation: %v %+v", err, got.Status)
				}
			})
		}
	}
}

func TestF27MissingSiblingStillReservesItsExtent(t *testing.T) {
	p, part, b, m := guardFixture(t)
	// The disk is initialized but the sibling no longer appears in GPT.
	m.setupCalls.Add(1)
	sibling := part.DeepCopy()
	sibling.ResourceVersion, sibling.Name, sibling.UID = "", "sibling", "sibling-uid"
	if err := p.Create(t.Context(), sibling); err != nil {
		t.Fatal(err)
	}
	sibling.Status.ExternalID, sibling.Status.VolumeID = identitiesForPartition(sibling)
	sibling.Status.AllocationPhase = allocationPublishing
	size := sibling.Spec.Size.Value()
	storeIdentity(&sibling.Status, plugins.VolumeIdentity{
		DiskUUID: "original-disk", PartitionUUID: "sibling-part", BackendVolumeID: "/dev/nvme0n1p1",
		CapacityBytes: size, StartBytes: 1 << 20, EndBytes: (1 << 20) + size - 1,
	})
	if err := p.Status().Update(t.Context(), sibling); err != nil {
		t.Fatal(err)
	}
	req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(part)}
	_, err := p.Reconcile(t.Context(), req)
	if !errors.Is(err, plugins.ErrVolumeAbsent) || m.setupCalls.Load() != 1 || m.createCalls.Load() != 0 || b.exportCalls.Load() != 0 {
		t.Fatalf("missing sibling did not block new allocation: %v", err)
	}
}

func TestF27IncompleteIdentityRequiresActiveClaim(t *testing.T) {
	for _, path := range []string{"", "/dev/nvme0n1p2"} {
		t.Run("backend="+path, func(t *testing.T) {
			p, part, b, m := guardFixture(t)
			part.Status.ExternalID, part.Status.VolumeID = identitiesForPartition(part)
			part.Status.BackendVolumeID = path
			if err := p.Status().Update(t.Context(), part); err != nil {
				t.Fatal(err)
			}
			var claim storagev1alpha1.NVMeDeviceClaim
			ref := part.Spec.ClaimRef
			if err := p.Get(t.Context(), client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}, &claim); err != nil {
				t.Fatal(err)
			}
			claim.Status.Active = false
			if err := p.Update(t.Context(), &claim); err != nil {
				t.Fatal(err)
			}
			req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(part)}
			if _, err := p.Reconcile(t.Context(), req); err != nil {
				t.Fatal(err)
			}
			got := readPartition(t, p, req)
			if !meta.IsStatusConditionFalse(got.Status.Conditions, claimAuthorizationCondition) ||
				m.inspectCalls.Load() != 0 || m.setupCalls.Load() != 0 || m.createCalls.Load() != 0 || b.exportCalls.Load() != 0 {
				t.Fatalf("incomplete allocation bypassed authorization: %+v", got.Status)
			}
		})
	}
}

func TestF27SPDKRecoveryRequiresOriginalLvol(t *testing.T) {
	_, part, _, m := guardFixture(t)
	part.Spec.TargetBackend = spdkTargetBackend
	part.Status.ExternalID, part.Status.VolumeID = identitiesForPartition(part)
	part.Status.AllocationPhase = allocationPublishing
	size := part.Spec.Size.Value()
	original := plugins.VolumeIdentity{
		BaseBdev: "base", VolumeStoreName: "lvs_base", VolumeStoreUUID: "store-id",
		VolumeName: part.Status.ExternalID, VolumeUUID: "lvol-id",
		BackendVolumeID: "lvs_base/" + part.Status.ExternalID, CapacityBytes: size,
	}
	storeIdentity(&part.Status, original)
	op := allocation{part: part, controller: HardwareNVMe{SPDK: true, Name: "base"}, volume: m, size: size}
	for _, fault := range []string{"missing store", "replaced store", "reused alias", "resized", "unobservable", "original"} {
		t.Run(fault, func(t *testing.T) {
			m.observed, m.inspectErr = original, nil
			switch fault {
			case "missing store":
				m.inspectErr = plugins.ErrStorageAbsent
			case "replaced store":
				m.observed.VolumeStoreUUID = "new-store"
			case "reused alias":
				m.observed.VolumeUUID = "new-lvol"
			case "resized":
				m.observed.CapacityBytes *= 2
			case "unobservable":
				m.inspectErr = errors.New("RPC unavailable")
			}
			err := op.resolve(t.Context())
			if (err == nil) != (fault == "original") || backendVolumeIdentity(part.Status) != original ||
				m.setupCalls.Load() != 0 || m.createCalls.Load() != 0 {
				t.Fatalf("unsafe SPDK recovery: %v %+v", err, part.Status)
			}
		})
	}
}

type replacedAfterCreate struct{ *countingVolumeManager }

func (m replacedAfterCreate) CreateVolume(ctx context.Context, path, device, name string, size int64) (plugins.VolumeIdentity, error) {
	created, err := m.countingVolumeManager.CreateVolume(ctx, path, device, name, size)
	m.observed.PartitionUUID = replacementPartitionUUID
	return created, err
}

func TestF27PinFirstVerifiedIdentityAcrossRestart(t *testing.T) {
	p, part, b, m := guardFixture(t)
	plugins.RegisterVolumeManager(replacedAfterCreate{m})
	req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(part)}
	for range 2 {
		_, err := p.Reconcile(t.Context(), req)
		got := readPartition(t, p, req)
		if err == nil || got.Status.AllocationPhase != allocationVerified || got.Status.KernelPartitionUUID != "original-part" ||
			m.createCalls.Load() != 1 || b.exportCalls.Load() != 0 {
			t.Fatalf("replaced allocation accepted: %v %+v", err, got.Status)
		}
		p = restartAgent(p)
	}
}

func TestF27UncertainCreationRetainsFinalizer(t *testing.T) {
	p, part, b, m := guardFixture(t)
	req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(part)}
	m.createErr = errors.New("lost acknowledgement")
	if _, err := p.Reconcile(t.Context(), req); !errors.Is(err, m.createErr) {
		t.Fatal(err)
	}
	p = restartAgent(p)
	m.observed.DiskUUID = "different-parent"
	if _, err := p.Reconcile(t.Context(), req); err == nil {
		t.Fatal("adopted a child on a different parent after interruption")
	}
	if err := p.Delete(t.Context(), readPartition(t, p, req)); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Reconcile(t.Context(), req); err == nil {
		t.Fatal("uncertain allocation unexpectedly deleted")
	}
	got := readPartition(t, p, req)
	if got.Status.AllocationPhase != allocationCreating || len(got.Finalizers) == 0 ||
		m.createCalls.Load() != 1 || b.exportCalls.Load() != 0 {
		t.Fatalf("lost original reservation or repeated a mutation: %+v", got)
	}
}
