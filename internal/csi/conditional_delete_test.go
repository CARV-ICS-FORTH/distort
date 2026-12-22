package csi

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	csipb "github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/uuid"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	storage "distort/api/v1alpha1"
	"distort/internal/attachment"
	"distort/internal/volumeidentity"
)

// Run the competing writer synchronously inside Delete, after all CSI reads.
type deleteGap struct {
	client.Client
	before func(client.Object)
	t      *testing.T
}

func (c *deleteGap) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	options := (&client.DeleteOptions{}).ApplyOptions(opts)
	pre := options.Preconditions
	if pre == nil || pre.UID == nil || *pre.UID != obj.GetUID() || pre.ResourceVersion == nil || *pre.ResourceVersion != obj.GetResourceVersion() {
		c.t.Errorf("unconditional delete of %T UID %s", obj, obj.GetUID())
	}
	if c.before == nil {
		c.t.Fatalf("unexpected second delete of %s", obj.GetUID())
	}
	before := c.before
	c.before = nil
	before(obj)
	err := c.Client.Delete(ctx, obj, opts...)
	c.t.Logf("delete UID=%s rv=%s result=%v", obj.GetUID(), obj.GetResourceVersion(), err)
	return err
}

func TestF30F31ConditionalDelete(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := storage.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	t.Run("fake", func(t *testing.T) {
		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&storage.NVMePartition{}, &storage.NVMeVolumeAttachment{}, &storage.NVMeDeviceClaim{}, &storage.RDMAStorageNode{}).Build()
		checkConditionalDelete(t, c, c, true)
	})
	t.Run("envtest", func(t *testing.T) {
		reader, writer := attachmentClients(t)
		checkConditionalDelete(t, reader, writer, false)
	})
}

func attachmentClients(t *testing.T) (client.Client, client.Client) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := storage.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("run make test for API server enforcement")
	}
	env := &envtest.Environment{CRDDirectoryPaths: []string{filepath.Join("..", "..", "config", "crd", "bases")}, ErrorIfCRDPathMissing: true}
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Error(err)
		}
	})
	newClient := func() client.Client {
		c, err := client.New(cfg, client.Options{Scheme: scheme})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	return newClient(), newClient()
}

func checkConditionalDelete(t *testing.T, reader, writer client.Client, simulated bool) {
	providerSpec := seedProvider(t, writer, simulated)
	const legacyDelete = "legacy"
	const grantFirst = "grant-first"
	for _, scenario := range []string{"partition", legacyDelete, "unpublish", "empty-node", "force", "withdraw", grantFirst, "delete-first", "during-wait"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			create := func(obj client.Object) {
				if simulated {
					obj.SetUID(uuid.NewUUID())
				}
				must(writer.Create(ctx, obj))
			}
			part := &storage.NVMePartition{ObjectMeta: metav1.ObjectMeta{Name: "test-" + scenario, Namespace: "default"}, Spec: providerSpec}
			create(part)
			part.Status.PortalIP, part.Status.PortalPort = testPortalIP, 4420
			part.Status.State = storage.NVMePartitionStateExported
			part.Status.Conditions = verifiedExport(part.Generation)
			if scenario == legacyDelete {
				part.Status.ExternalID = part.Name
			}
			must(writer.Status().Update(ctx, part))
			id, err := volumeidentity.New(part.Namespace, part.Name, part.UID)
			must(err)
			a := &storage.NVMeVolumeAttachment{
				ObjectMeta: metav1.ObjectMeta{
					Name: attachment.Name(part.UID), Namespace: part.Namespace,
					Annotations: map[string]string{attachment.ForceDetachAnnotation: "old"},
				},
				Spec: storage.NVMeVolumeAttachmentSpec{
					VolumeRef: storage.NVMeVolumeReference{Name: part.Name, UID: string(part.UID)},
					NodeID:    "old", HostNQN: attachment.HostNQN("old"), AttachmentID: "a",
				},
			}
			var survivor client.Object
			gap := &deleteGap{Client: reader, t: t}
			gap.before = func(old client.Object) {
				switch scenario {
				case grantFirst, "delete-first":
					create(a)
					if scenario == grantFirst {
						must(attachment.Reserve(ctx, writer, part, a))
					}
					survivor = part
				case "withdraw":
					a.Annotations = nil
					must(writer.Update(ctx, a))
					survivor = a
				default:
					must(writer.Delete(ctx, old))
					switch obj := old.(type) {
					case *storage.NVMePartition:
						survivor = &storage.NVMePartition{ObjectMeta: metav1.ObjectMeta{Name: obj.Name, Namespace: obj.Namespace}, Spec: obj.Spec}
					case *storage.NVMeVolumeAttachment:
						b := &storage.NVMeVolumeAttachment{ObjectMeta: metav1.ObjectMeta{Name: obj.Name, Namespace: obj.Namespace, Finalizers: []string{attachment.Finalizer}}, Spec: obj.Spec}
						b.Spec.AttachmentID = "b"
						b.Spec.NodeID = "other"
						b.Spec.HostNQN = attachment.HostNQN("other")
						survivor = b
					}
					create(survivor)
					// The fake API only checks resource versions and restarts at
					// one on recreation. Give B a distinct version like real etcd.
					if simulated && survivor.GetResourceVersion() == old.GetResourceVersion() {
						must(writer.Update(ctx, survivor))
					}
				}
				t.Logf("observed UID=%s rv=%s, competing write UID=%s rv=%s", old.GetUID(), old.GetResourceVersion(), survivor.GetUID(), survivor.GetResourceVersion())
			}
			cs := &ControllerServer{k8sClient: gap, attachmentPollInterval: time.Millisecond, attachmentReadyTimeout: time.Second, partitionDeleteTimeout: time.Second}
			switch scenario {
			case grantFirst:
				_, err = cs.DeleteVolume(ctx, &csipb.DeleteVolumeRequest{VolumeId: id.VolumeHandle})
				requireCode(t, err, codes.Aborted)
				_, err = cs.DeleteVolume(ctx, &csipb.DeleteVolumeRequest{VolumeId: id.VolumeHandle})
				requireCode(t, err, codes.FailedPrecondition)
			case "delete-first":
				_, err = cs.DeleteVolume(ctx, &csipb.DeleteVolumeRequest{VolumeId: id.VolumeHandle})
				must(err)
				if err := attachment.Reserve(ctx, writer, part, a); !apierrors.IsNotFound(err) {
					t.Fatalf("stale grant after deletion: %v", err)
				}
				return
			case "during-wait":
				create(a)
				gap.before(a)
				must(cs.waitForAttachmentDeleted(ctx, client.ObjectKeyFromObject(a), a))
				requireCode(t, cs.waitForAttachmentReady(ctx, client.ObjectKeyFromObject(a), a, part), codes.Aborted)
			case "partition", legacyDelete:
				handle := id.VolumeHandle
				if scenario == legacyDelete {
					handle = part.Name
				}
				_, err = cs.DeleteVolume(ctx, &csipb.DeleteVolumeRequest{VolumeId: handle})
				must(err)
			case "unpublish", "empty-node":
				create(a)
				node := "old"
				if scenario == "empty-node" {
					node = ""
				}
				_, err = cs.ControllerUnpublishVolume(ctx, &csipb.ControllerUnpublishVolumeRequest{VolumeId: id.VolumeHandle, NodeId: node})
				must(err)
			default:
				create(a)
				_, err = cs.ControllerPublishVolume(ctx, &csipb.ControllerPublishVolumeRequest{VolumeId: id.VolumeHandle, NodeId: "new", VolumeCapability: mountCapability(csipb.VolumeCapability_AccessMode_SINGLE_NODE_WRITER)})
				if status.Code(err) != codes.FailedPrecondition && status.Code(err) != codes.Aborted {
					t.Fatalf("unsafe takeover: %v", err)
				}
			}
			if survivor == nil {
				t.Fatal("did not reach delete")
			}
			after := survivor.DeepCopyObject().(client.Object)
			must(writer.Get(ctx, client.ObjectKeyFromObject(survivor), after))
			if after.GetUID() != survivor.GetUID() || after.GetResourceVersion() != survivor.GetResourceVersion() || after.GetDeletionTimestamp() != nil {
				t.Fatalf("changed survivor: %v", after)
			}
		})
	}
}

// Intercept creation before the first readiness read.
type afterCreate struct {
	client.Client
	after func(client.Object)
}

func (c afterCreate) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if err := c.Client.Create(ctx, obj, opts...); err != nil {
		return err
	}
	c.after(obj)
	return nil
}

func TestF30CreateVolumePinsLifetime(t *testing.T) {
	for _, scenario := range []string{"replacement", "fingerprint", "terminating", "handle"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			server, c := newControllerTestServer(t)
			server.k8sClient = afterCreate{Client: c, after: func(obj client.Object) {
				var p storage.NVMePartition
				if err := c.Get(ctx, client.ObjectKeyFromObject(obj), &p); err != nil {
					t.Fatal(err)
				}
				switch scenario {
				case "replacement":
					if err := c.Delete(ctx, &p); err != nil {
						t.Fatal(err)
					}
					p.ObjectMeta = metav1.ObjectMeta{Name: p.Name, Namespace: p.Namespace}
					if err := c.Create(ctx, &p); err != nil {
						t.Fatal(err)
					}
				case "fingerprint":
					p.Spec.RequestFingerprint = "different"
					if err := c.Update(ctx, &p); err != nil {
						t.Fatal(err)
					}
				case "terminating":
					p.Finalizers = []string{"test.distort.io/hold"}
					if err := c.Update(ctx, &p); err != nil {
						t.Fatal(err)
					}
					if err := c.Delete(ctx, &p); err != nil {
						t.Fatal(err)
					}
				case "handle":
					p.Status.VolumeID = "other"
					if err := c.Status().Update(ctx, &p); err != nil {
						t.Fatal(err)
					}
				}
			}}
			_, err := server.CreateVolume(ctx, validCreateRequest("lifetime", "default"))
			requireCode(t, err, codes.Aborted)
		})
	}
}

func TestF30PublishRejectsTerminatingPartition(t *testing.T) {
	ctx := t.Context()
	server, c := newControllerTestServer(t)
	volume, err := server.CreateVolume(ctx, validCreateRequest("deleting", "default"))
	if err != nil {
		t.Fatal(err)
	}
	var p storage.NVMePartition
	if err := c.Get(ctx, client.ObjectKey{Name: "deleting", Namespace: "default"}, &p); err != nil {
		t.Fatal(err)
	}
	p.Finalizers = []string{"test.distort.io/hold"}
	if err := c.Update(ctx, &p); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(ctx, &p); err != nil {
		t.Fatal(err)
	}
	_, err = server.ControllerPublishVolume(ctx, &csipb.ControllerPublishVolumeRequest{VolumeId: volume.Volume.VolumeId, NodeId: "new", VolumeCapability: mountCapability(csipb.VolumeCapability_AccessMode_SINGLE_NODE_WRITER)})
	requireCode(t, err, codes.FailedPrecondition)
	var list storage.NVMeVolumeAttachmentList
	if err := c.List(ctx, &list); err != nil || len(list.Items) != 0 {
		t.Fatalf("unexpected attachment on deleting partition: %v %v", list.Items, err)
	}
}

func TestF32PublishDeniedDuringClaimDrain(t *testing.T) {
	ctx := t.Context()
	cs, c := newControllerTestServer(t)
	volume, err := cs.CreateVolume(ctx, validCreateRequest("draining", "default"))
	if err != nil {
		t.Fatal(err)
	}
	var part storage.NVMePartition
	if err := c.Get(ctx, client.ObjectKey{Namespace: "default", Name: "draining"}, &part); err != nil {
		t.Fatal(err)
	}
	claim := &storage.NVMeDeviceClaim{ObjectMeta: metav1.ObjectMeta{Name: "draining", Namespace: "default", Finalizers: []string{"test.distort.io/hold"}}}
	if err := c.Create(ctx, claim); err != nil {
		t.Fatal(err)
	}
	claim.Status.Active = true
	if err := c.Update(ctx, claim); err != nil {
		t.Fatal(err)
	}
	part.Spec.ClaimRef = &storage.NVMeDeviceClaimReference{Namespace: claim.Namespace, Name: claim.Name, UID: claim.UID}
	if err := c.Update(ctx, &part); err != nil {
		t.Fatal(err)
	}
	req := &csipb.ControllerPublishVolumeRequest{VolumeId: volume.Volume.VolumeId, NodeId: "owner", VolumeCapability: mountCapability(csipb.VolumeCapability_AccessMode_SINGLE_NODE_WRITER)}
	if _, err := cs.ControllerPublishVolume(ctx, req); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(ctx, claim); err != nil {
		t.Fatal(err)
	}
	key := client.ObjectKey{Namespace: part.Namespace, Name: attachment.Name(part.UID)}
	var a storage.NVMeVolumeAttachment
	if err := c.Get(ctx, key, &a); err != nil {
		t.Fatal(err)
	}
	a.Annotations[attachment.ForceDetachAnnotation] = req.NodeId
	if err := c.Update(ctx, &a); err != nil {
		t.Fatal(err)
	}
	req.NodeId = "new"
	_, err = cs.ControllerPublishVolume(ctx, req)
	requireCode(t, err, codes.FailedPrecondition)
	after := &storage.NVMeVolumeAttachment{}
	if err := c.Get(ctx, key, after); err != nil || after.UID != a.UID || after.ResourceVersion != a.ResourceVersion {
		t.Fatalf("owner changed: %v %v", after, err)
	}
	if _, err := cs.ControllerUnpublishVolume(ctx, &csipb.ControllerUnpublishVolumeRequest{VolumeId: req.VolumeId, NodeId: "owner"}); err != nil {
		t.Fatal(err)
	}
	_, err = cs.ControllerPublishVolume(ctx, req)
	requireCode(t, err, codes.FailedPrecondition)
	if err := c.Get(ctx, key, after); !apierrors.IsNotFound(err) {
		t.Fatalf("created pending attachment while draining: %v", err)
	}
}

// Two uncached clients exercise the real UID, status and finalizer barriers.
// The second client drives the provider acknowledgements explicitly.
func TestF36TakeoverBarrier(t *testing.T) {
	reader, writer := attachmentClients(t)
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	p := &storage.NVMePartition{ObjectMeta: metav1.ObjectMeta{Name: "f36", Namespace: "default"}, Spec: seedProvider(t, writer, false)}
	must(writer.Create(ctx, p))
	id, err := volumeidentity.New(p.Namespace, p.Name, p.UID)
	must(err)
	p.Status.State = storage.NVMePartitionStateExported
	p.Status.Conditions = verifiedExport(p.Generation)
	p.Status.PortalIP, p.Status.PortalPort = testPortalIP, 4420
	p.Status.VolumeID = id.VolumeHandle
	must(writer.Status().Update(ctx, p))
	key := client.ObjectKey{Namespace: p.Namespace, Name: attachment.Name(p.UID)}
	cs := &ControllerServer{k8sClient: reader, attachmentReadyTimeout: 50 * time.Millisecond, attachmentPollInterval: time.Millisecond}
	publish := func(node string) (string, error) {
		resp, err := cs.ControllerPublishVolume(ctx, &csipb.ControllerPublishVolumeRequest{VolumeId: id.VolumeHandle, NodeId: node, VolumeCapability: mountCapability(csipb.VolumeCapability_AccessMode_SINGLE_NODE_WRITER)})
		return resp.GetPublishContext()[publishContextAttachmentID], err
	}
	read := func() *storage.NVMeVolumeAttachment {
		var a storage.NVMeVolumeAttachment
		must(writer.Get(ctx, key, &a))
		return &a
	}
	ack := func(a *storage.NVMeVolumeAttachment, generation int64) {
		a.Status.ObservedAttachmentID = a.Spec.AttachmentID
		a.Status.Conditions = []metav1.Condition{{Type: attachment.AccessReadyCondition, Status: metav1.ConditionTrue, ObservedGeneration: generation, Reason: "Verified", Message: "Simulated target readback", LastTransitionTime: metav1.Now()}}
		must(writer.Status().Update(ctx, a))
	}
	reserve := func(a *storage.NVMeVolumeAttachment) {
		must(attachment.Reserve(ctx, writer, p, a))
		a.Finalizers = []string{attachment.Finalizer}
		must(writer.Update(ctx, a))
	}
	_, err = publish("a")
	requireCode(t, err, codes.DeadlineExceeded)
	a := read()
	reserve(a)
	ack(a, a.Generation-1)
	_, err = publish("a")
	requireCode(t, err, codes.DeadlineExceeded)
	ack(a, a.Generation)
	first, err := publish("a")
	must(err)
	a.Annotations[attachment.ForceDetachAnnotation] = "stale"
	must(writer.Update(ctx, a))
	_, err = publish("b")
	requireCode(t, err, codes.FailedPrecondition)
	t.Logf("1 A uid=%s id=%s retained after stale approval", a.UID, first)
	a.Annotations[attachment.ForceDetachAnnotation] = "a"
	must(writer.Update(ctx, a))
	p.Annotations[attachment.GrantAnnotation] = "previous"
	must(writer.Update(ctx, p))
	_, err = publish("b")
	requireCode(t, err, codes.Aborted)
	if !read().DeletionTimestamp.IsZero() {
		t.Fatal("stale reservation authorized forced deletion")
	}
	must(attachment.Reserve(ctx, writer, p, a))
	for range 2 {
		_, err = publish("b")
		requireCode(t, err, codes.DeadlineExceeded)
		held := read()
		if held.UID != a.UID || held.DeletionTimestamp.IsZero() || len(held.Finalizers) != 1 {
			t.Fatal("B crossed revocation barrier")
		}
	}
	t.Log("2 A deleting, B blocked across retries")
	held := read()
	held.Finalizers = nil
	must(writer.Update(ctx, held))
	_, err = publish("b")
	requireCode(t, err, codes.DeadlineExceeded)
	b := read()
	if b.UID == a.UID || b.Spec.AttachmentID == first || b.Spec.NodeID != "b" || b.Annotations[attachment.ForceDetachAnnotation] != "" {
		t.Fatal("reused previous lifetime")
	}
	reserve(b)
	ack(b, b.Generation)
	for range 2 {
		_, err = cs.ControllerUnpublishVolume(ctx, &csipb.ControllerUnpublishVolumeRequest{VolumeId: id.VolumeHandle, NodeId: "a"})
		must(err)
		second, err := publish("b")
		must(err)
		if second != b.Spec.AttachmentID || read().UID != b.UID {
			t.Fatal("delayed unpublish changed B")
		}
	}
	t.Logf("3 B uid=%s id=%s survived delayed A unpublish", b.UID, b.Spec.AttachmentID)
	original := p.DeepCopy()
	p.Status.NQN = "foreign"
	must(writer.Status().Update(ctx, p))
	requireCode(t, cs.waitForAttachmentReady(ctx, key, b, original), codes.Aborted)
}

func seedProvider(t *testing.T, c client.Client, simulated bool) storage.NVMePartitionSpec {
	t.Helper()
	ctx := t.Context()
	node := readyProvider()
	claim := &storage.NVMeDeviceClaim{ObjectMeta: metav1.ObjectMeta{Name: "claim", Namespace: "default"}, Spec: storage.NVMeDeviceClaimSpec{SerialNumber: "serial"}}
	for _, obj := range []client.Object{node, claim} {
		if simulated {
			obj.SetUID(uuid.NewUUID())
		}
		if err := c.Create(ctx, obj); err != nil {
			t.Fatal(err)
		}
	}
	node.Status = readyProvider().Status
	for i := range node.Status.Conditions {
		node.Status.Conditions[i].ObservedGeneration = node.Generation
	}
	claim.Status.Active = true
	for _, obj := range []client.Object{node, claim} {
		if err := c.Status().Update(ctx, obj); err != nil {
			t.Fatal(err)
		}
	}
	return storage.NVMePartitionSpec{Size: resource.MustParse("64Mi"), NodeName: node.Name, ParentDeviceSerialNumber: claim.Spec.SerialNumber,
		ClaimRef: &storage.NVMeDeviceClaimReference{Namespace: claim.Namespace, Name: claim.Name, UID: claim.UID}}
}
