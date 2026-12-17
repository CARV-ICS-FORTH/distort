package agent

import (
	"context"
	"errors"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	storage "distort/api/v1alpha1"
	"distort/internal/agent/plugins"
	"distort/internal/attachment"
)

func TestF32ClaimDrain(t *testing.T) {
	const replacedClaim = "replacement claim"
	const outage = "target outage"
	for _, scenario := range []string{"terminating", "missing", replacedClaim, "foreign NQN", "stale UID", outage} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			p, part, b, m := guardFixture(t)
			req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(part)}
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			_, err := p.Reconcile(ctx, req)
			must(err)
			part = readPartition(t, p, req)
			ref := part.Spec.ClaimRef
			var claim storage.NVMeDeviceClaim
			must(p.Get(ctx, client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}, &claim))
			if scenario != "missing" && scenario != replacedClaim {
				claim.Finalizers = []string{"storage.distort.io/claim-cleanup"}
				must(p.Update(ctx, &claim))
			}
			must(p.Delete(ctx, &claim))
			if scenario == replacedClaim {
				claim.ObjectMeta = metav1.ObjectMeta{Name: ref.Name, Namespace: ref.Namespace, UID: "other-claim"}
				must(p.Create(ctx, &claim))
			}
			_, a := f31Objects()
			a.Name = attachment.Name(part.UID)
			a.Spec.VolumeRef = storage.NVMeVolumeReference{Name: part.Name, UID: string(part.UID)}
			a.Annotations = nil
			a.Finalizers = []string{attachment.Finalizer}
			must(p.Create(ctx, a))
			part.Annotations = map[string]string{attachment.GrantAnnotation: string(a.UID)}
			if scenario == "stale UID" {
				part.Annotations[attachment.GrantAnnotation] = "previous"
			}
			must(p.Update(ctx, part))
			if scenario == "foreign NQN" {
				part.Status.NQN = "nqn.test:foreign"
				must(p.Status().Update(ctx, part))
			}
			_, err = p.Reconcile(ctx, req)
			must(err)
			if b.accessCalls.Load() != 0 || b.exportCalls.Load() != 1 || m.createCalls.Load() != 1 {
				t.Fatal("claim drain changed active access or storage")
			}
			must(p.Delete(ctx, a))
			if scenario == outage {
				b.healthErr = errors.New("target unavailable")
			}
			result, err := p.Reconcile(ctx, req)
			must(err)
			current, err := p.attachmentForPartition(ctx, part)
			must(err)
			if scenario == "foreign NQN" || scenario == "stale UID" || scenario == outage {
				if current == nil || result.RequeueAfter <= 0 || b.accessCalls.Load() != 0 {
					t.Fatal("unverified revocation released protection")
				}
				if scenario != outage {
					return
				}
				b.healthErr = nil
				_, err = p.Reconcile(ctx, req)
				must(err)
			}
			if err := p.Get(ctx, client.ObjectKeyFromObject(a), &storage.NVMeVolumeAttachment{}); !apierrors.IsNotFound(err) || b.accessCalls.Load() != 1 {
				t.Fatalf("detach stalled: attachment=%v revocations=%d", err, b.accessCalls.Load())
			}
			_, err = p.Reconcile(ctx, req)
			must(err)
			if m.createCalls.Load() != 1 || b.exportCalls.Load() != 1 || b.accessCalls.Load() != 1 {
				t.Fatal("drain repeated storage or access mutation")
			}
		})
	}
}

func (b *countingBackend) RevokeHost(ctx context.Context, r plugins.Revocation) error {
	if b.healthErr != nil {
		return b.healthErr
	}
	return b.ReconcileHostAccess(ctx, r.NQN, "")
}

func TestF32ClaimDeletionCancelsPendingRequests(t *testing.T) {
	ctx := t.Context()
	p, part, b, m := guardFixture(t)
	ref := part.Spec.ClaimRef
	var claim storage.NVMeDeviceClaim
	if err := p.Get(ctx, client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}, &claim); err != nil {
		t.Fatal(err)
	}
	claim.Finalizers = []string{"storage.distort.io/claim-cleanup"}
	if err := p.Update(ctx, &claim); err != nil {
		t.Fatal(err)
	}
	if err := p.Delete(ctx, &claim); err != nil {
		t.Fatal(err)
	}
	_, a := f31Objects()
	a.Name = attachment.Name(part.UID)
	a.Spec.VolumeRef = storage.NVMeVolumeReference{Name: part.Name, UID: string(part.UID)}
	a.Annotations[attachment.FingerprintAnnotation] = part.Spec.RequestFingerprint
	if err := p.Create(ctx, a); err != nil {
		t.Fatal(err)
	}
	requests := p.partitionsForClaim(ctx, &claim)
	if len(requests) != 1 || requests[0].NamespacedName != client.ObjectKeyFromObject(part) {
		t.Fatalf("claim watch returned %v", requests)
	}
	if _, err := p.Reconcile(ctx, requests[0]); err != nil {
		t.Fatal(err)
	}
	if current, err := p.attachmentForPartition(ctx, part); err != nil || current != nil {
		t.Fatalf("pending owner remains: %v %v", current, err)
	}
	if b.setupCalls.Load() != 0 || b.exportCalls.Load() != 0 || b.accessCalls.Load() != 0 || m.createCalls.Load() != 0 {
		t.Fatal("drain allowed provisioning")
	}
}
