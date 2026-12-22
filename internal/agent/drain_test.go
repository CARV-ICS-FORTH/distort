package agent

import (
	"context"
	"errors"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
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

type takeoverTarget struct {
	*countingBackend
	host, session string
	afterGrant    func()
	loseReply     bool
}

func (b *takeoverTarget) ReconcileHostAccess(_ context.Context, _, host string) error {
	if (b.host != "" && b.host != host) || (b.session != "" && b.session != host) {
		return errors.New("competing owner")
	}
	b.host = host
	if b.afterGrant != nil {
		b.afterGrant()
	}
	return nil
}

func (b *takeoverTarget) RevokeHost(_ context.Context, r plugins.Revocation) error {
	if b.host != "" && b.host != r.HostNQN {
		return errors.New("wrong owner")
	}
	b.host = ""
	if b.loseReply {
		b.loseReply = false
		return errors.New("lost remove response")
	}
	if b.session != "" {
		return errors.New("old session still active")
	}
	return nil
}

func TestF36TakeoverAcrossAgentRestart(t *testing.T) {
	ctx := t.Context()
	p, part, base, _ := guardFixture(t)
	target := &takeoverTarget{countingBackend: base, loseReply: true}
	plugins.RegisterTargetBackend(target)
	t.Cleanup(func() { plugins.RegisterTargetBackend(base) })
	req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(part)}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	step := func() {
		t.Helper()
		p = restartAgent(p)
		p.hostLockDir = p.probe.usage.block
		_, err := p.Reconcile(ctx, req)
		must(err)
		part = readPartition(t, p, req)
	}
	step()
	newOwner := func(node string) *storage.NVMeVolumeAttachment {
		_, a := f31Objects()
		a.Name = attachment.Name(part.UID)
		a.UID = types.UID(node + "-uid")
		a.Spec.VolumeRef = storage.NVMeVolumeReference{Name: part.Name, UID: string(part.UID)}
		a.Spec.NodeID = node
		a.Spec.HostNQN = attachment.HostNQN(node)
		a.Spec.AttachmentID = node + "-id"
		a.Annotations[attachment.FingerprintAnnotation] = part.Spec.RequestFingerprint
		return a
	}
	read := func() *storage.NVMeVolumeAttachment {
		a, err := p.attachmentForPartition(ctx, part)
		must(err)
		return a
	}
	a, b := newOwner("a"), newOwner("b")
	must(p.Create(ctx, a))
	step()
	if read().Status.ObservedAttachmentID != a.Spec.AttachmentID || target.host != a.Spec.HostNQN {
		t.Fatal("A not ready")
	}
	target.session = target.host
	must(p.Delete(ctx, a))
	for range 2 {
		step()
		current := read()
		if current == nil || current.UID != a.UID || len(current.Finalizers) != 1 || target.host != "" || target.session != a.Spec.HostNQN {
			t.Fatal("unverified detach released protection")
		}
		if err := p.Create(ctx, b.DeepCopy()); !apierrors.IsAlreadyExists(err) {
			t.Fatalf("created replacement before drain: %v", err)
		}
	}
	target.session = ""
	step()
	if read() != nil {
		t.Fatal("verified drain did not release A")
	}
	must(p.Create(ctx, b))
	target.afterGrant = func() {
		target.afterGrant = nil
		if lock, err := lockHostSerial(p.hostLockDir, "access", part.Spec.ParentDeviceSerialNumber); err == nil {
			_ = lock.Close()
			t.Fatal("overlapping agent acquired grant lock")
		}
		live := readPartition(t, p, req)
		live.Annotations["test.distort.io/changed"] = "true"
		must(p.Update(ctx, live))
	}
	if _, err := p.Reconcile(ctx, req); err == nil || read().Status.ObservedAttachmentID != "" {
		t.Fatal("published stale success after partition change")
	}
	step()
	if read().Status.ObservedAttachmentID != b.Spec.AttachmentID || target.host != b.Spec.HostNQN {
		t.Fatal("B not ready after recheck")
	}
	target.healthErr = &plugins.ExportObservationError{Err: errors.New("target unreachable")}
	step()
	if read().Status.ObservedAttachmentID != "" {
		t.Fatal("stale readiness survived failed inspection")
	}
	target.healthErr = nil
	step()
	if read().Status.ObservedAttachmentID != b.Spec.AttachmentID || target.host != b.Spec.HostNQN {
		t.Fatal("lost B during restart")
	}
}
