package agent

import (
	"context"
	"errors"
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"distort/internal/agent/plugins"
)

func TestF26InitializationFailureBlocksExposure(t *testing.T) {
	p, part, b, m := guardFixture(t)
	req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(part)}
	m.initializeErr = errors.New("initialization I/O error")
	_, err := p.Reconcile(t.Context(), req)
	if !errors.Is(err, m.initializeErr) || b.exportCalls.Load() != 0 || b.accessCalls.Load() != 0 {
		t.Fatalf("uninitialized allocation escaped: err=%v initialized=%d exported=%d", err, m.initializeCalls.Load(), b.exportCalls.Load())
	}
}

func (m *countingVolumeManager) InitializeVolume(ctx context.Context, path string, id plugins.VolumeIdentity) error {
	m.initializeCalls.Add(1)
	if id != m.observed || path != "/dev/nvme0n1" {
		return errors.New("wrong initialization target")
	}
	if m.onInitialize != nil {
		m.onInitialize()
	}
	if m.initializeErr != nil {
		return m.initializeErr
	}
	return ctx.Err()
}

func checkInitialization(t *testing.T, p *PartitionManager, req reconcile.Request, m *countingVolumeManager, b *countingBackend) func() {
	return func() {
		got := readPartition(t, p, req)
		if !got.Status.InitializationRequired || got.Status.AllocationPhase != allocationInitializing || got.Status.InitializationDurationMillis != 0 ||
			backendVolumeIdentity(got.Status) != m.observed || b.exportCalls.Load() != 0 || b.accessCalls.Load() != 0 {
			t.Fatalf("clear before durable authorization or after exposure: %+v", got.Status)
		}
		lock, err := restartAgent(p).lockInitialization(got.Spec.ParentDeviceSerialNumber)
		if err == nil {
			_ = lock.Close()
			t.Fatal("second agent acquired active initialization lock")
		}
	}
}

func TestF26RestartDuringAndAfterInitialization(t *testing.T) {
	const legacyVolume = "legacy"
	const lostExport = "lost export"
	const priorPublication = "prior publication"
	for _, fault := range []string{"interrupted", "replacement", "prior exposure", "unmarked", "wrong capacity", "identity lost after write", lostExport, legacyVolume, priorPublication} {
		t.Run(fault, func(t *testing.T) {
			p, part, b, m := guardFixture(t)
			req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(part)}
			m.onInitialize = checkInitialization(t, p, req, m, b)
			switch fault {
			case legacyVolume, priorPublication:
			case lostExport:
				b.exportErr = errors.New(lostExport)
			case "identity lost after write":
				hook := m.onInitialize
				m.onInitialize = func() { hook(); m.observed.PartitionUUID = replacementPartitionUUID }
			default:
				m.initializeErr = context.Canceled
			}
			_, err := p.Reconcile(t.Context(), req)
			if (err == nil) != (fault == legacyVolume || fault == priorPublication) {
				t.Fatalf("first attempt: %v", err)
			}
			got := readPartition(t, p, req)
			if got.Status.AllocationPhase != allocationPublishing && (b.exportCalls.Load() != 0 || b.accessCalls.Load() != 0 || got.Status.InitializationDurationMillis != 0) {
				t.Fatalf("early publication: %+v", got.Status)
			}
			m.initializeErr, b.exportErr = nil, nil
			wantCalls := int32(1)
			blocked := true
			switch fault {
			case "interrupted":
				wantCalls = 2
				blocked = false
			case "replacement":
				m.observed.PartitionUUID = replacementPartitionUUID
			case "wrong capacity":
				m.observed.CapacityBytes++
			case "prior exposure":
				got.Status.PortalIP = "192.0.2.10"
			case "unmarked":
				got.Status.InitializationRequired = false
			case lostExport, priorPublication:
				blocked = false
			case legacyVolume:
				got.Status.AllocationPhase = ""
				got.Status.InitializationRequired = false
				got.Status.InitializationDurationMillis = 0
				blocked = false
			}
			if err := p.Status().Update(t.Context(), got); err != nil {
				t.Fatal(err)
			}
			b.healthErr = errors.New("missing export")
			p = restartAgent(p)
			_, err = p.Reconcile(t.Context(), req)
			got = readPartition(t, p, req)
			if (err != nil) != blocked || m.initializeCalls.Load() != wantCalls || m.createCalls.Load() != 1 || b.accessCalls.Load() != 0 {
				t.Fatalf("restart: err=%v attempts=%d status=%+v", err, m.initializeCalls.Load(), got.Status)
			}
			if blocked {
				if b.exportCalls.Load() != 0 {
					t.Fatal("unverified storage exported")
				}
			} else if got.Status.AllocationPhase != allocationPublishing || b.exportCalls.Load() == 0 {
				t.Fatal("verified allocation not published")
			}
		})
	}
}

func TestF26DeleteDuringInitialization(t *testing.T) {
	p, part, b, m := guardFixture(t)
	req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(part)}
	m.onInitialize = func() {
		if err := p.Delete(t.Context(), readPartition(t, p, req)); err != nil {
			t.Fatal(err)
		}
	}
	_, _ = p.Reconcile(t.Context(), req)
	got := readPartition(t, p, req)
	if got.DeletionTimestamp == nil || len(got.Finalizers) == 0 || got.Status.AllocationPhase != allocationInitializing ||
		b.exportCalls.Load() != 0 || b.accessCalls.Load() != 0 || got.Status.InitializationDurationMillis != 0 {
		t.Fatalf("deletion raced publication: %+v", got)
	}
}
