package csi

import (
	"testing"
	"time"

	csipb "github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	storage "distort/api/v1alpha1"
	"distort/internal/attachment"
	"distort/internal/rdmahealth"
)

const testPortalIP = "192.0.2.10"

func readyProvider() *storage.RDMAStorageNode {
	return &storage.RDMAStorageNode{
		ObjectMeta: metav1.ObjectMeta{Name: "provider"},
		Spec:       storage.RDMAStorageNodeSpec{NodeName: "provider", RDMAIP: testPortalIP, Transport: storage.RDMATransportRoCEv2},
		Status: storage.RDMAStorageNodeStatus{LastHeartbeatTime: metav1.Now(), Conditions: []metav1.Condition{
			{Type: rdmahealth.ReadyCondition, Status: metav1.ConditionTrue, Reason: "Ready", Message: "Ready", LastTransitionTime: metav1.Now()},
			{Type: storage.NVMeInventoryReadyCondition, Status: metav1.ConditionTrue, Reason: "Verified", Message: "Verified", LastTransitionTime: metav1.Now()},
		}},
	}
}

func verifiedExport(generation int64) []metav1.Condition {
	ready := metav1.Condition{Type: "ProvisioningReady", Status: metav1.ConditionTrue, ObservedGeneration: generation, Reason: "Verified", Message: "Verified", LastTransitionTime: metav1.Now()}
	authorized := ready
	authorized.Type = "ClaimAuthorized"
	return []metav1.Condition{ready, authorized}
}

func TestF44ProviderOutage(t *testing.T) {
	for _, fault := range []string{"provider offline", "agent stalled", "link lost", "inventory unavailable", "publication failed", "portal changed", "target unverified", "missing verification", "old inventory", "claim unverified"} {
		t.Run(fault, func(t *testing.T) {
			ctx := t.Context()
			cs, c := newControllerTestServer(t)
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			req := validCreateRequest("outage", "default")
			v, err := cs.CreateVolume(ctx, req)
			must(err)
			publish := func(node string) (string, error) {
				r, err := cs.ControllerPublishVolume(ctx, &csipb.ControllerPublishVolumeRequest{VolumeId: v.Volume.VolumeId, VolumeCapability: req.VolumeCapabilities[0], NodeId: node})
				return r.GetPublishContext()[publishContextAttachmentID], err
			}
			first, err := publish("a")
			must(err)
			p, err := cs.partitionForVolumeHandle(ctx, v.Volume.VolumeId)
			must(err)
			var a storage.NVMeVolumeAttachment
			key := client.ObjectKey{Namespace: p.Namespace, Name: attachment.Name(p.UID)}
			must(c.Get(ctx, key, &a))
			a.Annotations[attachment.ForceDetachAnnotation] = "a"
			must(c.Update(ctx, &a))
			var provider storage.RDMAStorageNode
			must(c.Get(ctx, client.ObjectKey{Name: "provider"}, &provider))
			saved := provider.DeepCopy()
			switch fault {
			case "provider offline":
				must(c.Delete(ctx, &provider))
			case "agent stalled":
				provider.Status.LastHeartbeatTime = metav1.NewTime(time.Now().Add(-time.Hour))
				must(c.Status().Update(ctx, &provider))
			case "link lost":
				provider.Status.Conditions[0].Status = metav1.ConditionFalse
				must(c.Status().Update(ctx, &provider))
			case "publication failed":
				provider.Status.Conditions[1].Status = metav1.ConditionFalse
				provider.Status.Conditions[1].Reason = "NVMePublicationFailed"
				must(c.Status().Update(ctx, &provider))
			case "inventory unavailable":
				provider.Status.Conditions = provider.Status.Conditions[:1]
				must(c.Status().Update(ctx, &provider))
			case "portal changed":
				provider.Spec.RDMAIP = "192.0.2.20"
				must(c.Update(ctx, &provider))
			case "old inventory":
				provider.Status.Conditions[1].ObservedGeneration++
				must(c.Status().Update(ctx, &provider))
			case "missing verification":
				p.Status.Conditions = nil
				must(c.Status().Update(ctx, p))
			case "claim unverified":
				p.Status.Conditions[1].Status = metav1.ConditionFalse
				must(c.Status().Update(ctx, p))
			case "target unverified":
				p.Status.Conditions[0].Status = metav1.ConditionFalse
				must(c.Status().Update(ctx, p))
			}
			if _, err := cs.CreateVolume(ctx, req); status.Code(err) != codes.Unavailable {
				t.Errorf("replayed create during outage: %v", err)
			}
			for _, node := range []string{"a", "b"} {
				if _, err := publish(node); status.Code(err) != codes.Unavailable {
					t.Errorf("publish %s during outage: %v", node, err)
				}
			}
			var held storage.NVMeVolumeAttachment
			must(c.Get(ctx, key, &held))
			if held.UID != a.UID || held.ResourceVersion != a.ResourceVersion {
				t.Fatal("outage changed owner")
			}
			if fault == "provider offline" {
				return
			}
			provider.Spec = saved.Spec
			must(c.Update(ctx, &provider))
			provider.Status = saved.Status
			must(c.Status().Update(ctx, &provider))
			p.Status.Conditions = verifiedExport(p.Generation)
			must(c.Status().Update(ctx, p))
			retry, err := publish("a")
			must(err)
			if retry != first {
				t.Fatal("lost attachment lifetime")
			}
		})
	}
}

func TestF44StaleVolumeContext(t *testing.T) {
	cs, c := newControllerTestServer(t)
	req := validCreateRequest("stale-context", "default")
	v, err := cs.CreateVolume(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	for key := range v.Volume.VolumeContext {
		capability := mountCapability(csipb.VolumeCapability_AccessMode_SINGLE_NODE_WRITER)
		value := "obsolete"
		if key == filesystemParameter {
			// Use a supported, internally consistent request for a different filesystem.
			value = "xfs"
			capability.GetMount().FsType = value
		}
		_, err = cs.ControllerPublishVolume(t.Context(), &csipb.ControllerPublishVolumeRequest{
			VolumeId: v.Volume.VolumeId, NodeId: "a", VolumeCapability: capability,
			VolumeContext: map[string]string{key: value},
		})
		if status.Code(err) != codes.FailedPrecondition {
			t.Fatalf("accepted stale %s: %v", key, err)
		}
	}
	var owners storage.NVMeVolumeAttachmentList
	if err := c.List(t.Context(), &owners); err != nil || len(owners.Items) > 0 {
		t.Fatalf("expected no pending attachment: %v %v", owners.Items, err)
	}
}
