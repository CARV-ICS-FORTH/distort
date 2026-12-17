package controller

import (
	"context"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	storage "distort/api/v1alpha1"
	"distort/internal/agent"
	"distort/internal/agent/plugins"
	"distort/internal/attachment"
	"distort/internal/volumeidentity"
)

func traceDrain(format string, args ...any) {
	GinkgoWriter.Printf("%s %s\n", time.Now().UTC().Format(time.RFC3339Nano), fmt.Sprintf(format, args...))
}

// Only the storage boundary is simulated. Unexpected provisioning calls
// fail the test instead of starting SPDK or touching a host device.
type drainTarget struct {
	plugins.TargetBackend
	hosts     map[string]string
	exports   map[string]string
	loseReply bool
}

func (d *drainTarget) Name() string { return "spdk" }
func (d *drainTarget) RevokeHost(_ context.Context, r plugins.Revocation) error {
	Expect(d.exports[r.NQN]).To(Equal(r.Volume.VolumeUUID))
	if host, ok := d.hosts[r.NQN]; ok {
		Expect(host).To(Equal(r.HostNQN))
	}
	delete(d.hosts, r.NQN)
	traceDrain("revoked %s on %s", r.HostNQN, r.NQN)
	if d.loseReply {
		d.loseReply = false
		return fmt.Errorf("lost revocation response")
	}
	return nil
}
func (d *drainTarget) UnexportVolume(_ context.Context, nqn string) error {
	Expect(d.hosts).NotTo(HaveKey(nqn))
	delete(d.exports, nqn)
	return nil
}

type drainStore struct {
	plugins.VolumeManager
	target    *drainTarget
	volumes   map[string]string
	loseReply bool
}

func (d *drainStore) Name() string { return "spdk-lvol" }
func (d *drainStore) DeleteVolume(_ context.Context, _, _, name string, id plugins.VolumeIdentity) error {
	Expect(d.target.exports).NotTo(HaveKey(volumeidentity.NQN(name)))
	if uuid, ok := d.volumes[name]; ok {
		Expect(uuid).To(Equal(id.VolumeUUID))
	}
	delete(d.volumes, name)
	traceDrain("deleted lvol %s", id.VolumeUUID)
	if d.loseReply {
		d.loseReply = false
		return fmt.Errorf("lost lvol deletion response")
	}
	return nil
}

func newDrainVolume(namespace string, ref *storage.NVMeDeviceClaimReference, store *drainStore) (*storage.NVMePartition, *storage.NVMeVolumeAttachment) {
	part := &storage.NVMePartition{ObjectMeta: metav1.ObjectMeta{Name: "f32-volume", Namespace: namespace, Finalizers: []string{"storage.distort.io/partition-cleanup"}},
		Spec: storage.NVMePartitionSpec{NodeName: "provider", ClaimRef: ref, ParentDeviceSerialNumber: "serial-f32", Size: resource.MustParse("64Mi"), TargetBackend: "spdk"}}
	Expect(k8sClient.Create(ctx, part)).To(Succeed())
	id, err := volumeidentity.New(namespace, part.Name, part.UID)
	Expect(err).NotTo(HaveOccurred())
	nqn := volumeidentity.NQN(id.ExternalID)
	part.Status = storage.NVMePartitionStatus{State: storage.NVMePartitionStateExported, ExternalID: id.ExternalID, VolumeID: id.VolumeHandle, NQN: nqn,
		AllocatedCapacity: part.Spec.Size, PortalIP: "192.0.2.10", PortalPort: 4420, BackendVolumeID: "lvs_base/" + id.ExternalID, SPDKBaseBdev: "base", SPDKLvstoreName: "lvs_base", SPDKLvstoreUUID: "store-id", SPDKLvolName: id.ExternalID, SPDKLvolUUID: string(part.UID)}
	Expect(k8sClient.Status().Update(ctx, part)).To(Succeed())
	a := &storage.NVMeVolumeAttachment{ObjectMeta: metav1.ObjectMeta{Name: attachment.Name(part.UID), Namespace: namespace, Finalizers: []string{attachment.Finalizer}},
		Spec: storage.NVMeVolumeAttachmentSpec{VolumeRef: storage.NVMeVolumeReference{Name: part.Name, UID: string(part.UID)}, NodeID: "consumer", HostNQN: attachment.HostNQN("consumer"), AttachmentID: string(part.UID)}}
	Expect(k8sClient.Create(ctx, a)).To(Succeed())
	Expect(attachment.Reserve(ctx, k8sClient, part, a)).To(Succeed())
	store.target.hosts[nqn] = a.Spec.HostNQN
	store.target.exports[nqn] = part.Status.SPDKLvolUUID
	store.volumes[id.ExternalID] = part.Status.SPDKLvolUUID
	return part, a
}

var _ = Describe("Claim-first drain", Label("F32"), func() {
	var pm *agent.PartitionManager
	var target *drainTarget
	var store *drainStore
	BeforeEach(func() {
		provider, err := client.New(cfg, client.Options{Scheme: k8sClient.Scheme()})
		Expect(err).NotTo(HaveOccurred())
		oldTarget, err := plugins.GetTargetBackend("spdk")
		Expect(err).NotTo(HaveOccurred())
		oldStore, err := plugins.GetVolumeManager("spdk-lvol")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { plugins.RegisterTargetBackend(oldTarget); plugins.RegisterVolumeManager(oldStore) })
		target = &drainTarget{hosts: map[string]string{}, exports: map[string]string{}, loseReply: true}
		store = &drainStore{target: target, volumes: map[string]string{}, loseReply: true}
		plugins.RegisterTargetBackend(target)
		plugins.RegisterVolumeManager(store)
		pm = &agent.PartitionManager{Client: provider, APIReader: provider, NodeName: "provider"}
	})
	It("retains ownership across namespaces until verified detach and backing cleanup", func() {
		claims := &NVMeDeviceClaimReconciler{Client: k8sClient, APIReader: k8sClient}
		device := &storage.NVMeDevice{ObjectMeta: metav1.ObjectMeta{Name: "f32-device"}, Spec: storage.NVMeDeviceSpec{
			SerialNumber: "serial-f32", NodeName: pm.NodeName, PCIAddress: "0000:01:00.0", TotalCapacity: resource.MustParse("1Gi")}}
		Expect(k8sClient.Create(ctx, device)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, device)).To(Succeed()) })
		claim := &storage.NVMeDeviceClaim{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "f32-claim"}, Spec: storage.NVMeDeviceClaimSpec{SerialNumber: device.Spec.SerialNumber}}
		Expect(k8sClient.Create(ctx, claim)).To(Succeed())
		claimKey := client.ObjectKeyFromObject(claim)
		reconcileClaim := func() {
			_, err := claims.Reconcile(ctx, reconcile.Request{NamespacedName: claimKey})
			Expect(err).NotTo(HaveOccurred())
		}
		reconcileClaim()
		Expect(k8sClient.Get(ctx, claimKey, claim)).To(Succeed())
		Expect(claim.Status.Active).To(BeTrue())
		ref := &storage.NVMeDeviceClaimReference{Namespace: claim.Namespace, Name: claim.Name, UID: claim.UID}
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "f32-"}}
		Expect(k8sClient.Create(ctx, ns)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, ns)).To(Succeed()) })
		parts := make([]*storage.NVMePartition, 0, 2)
		owners := make([]*storage.NVMeVolumeAttachment, 0, 2)
		for _, namespace := range []string{"default", ns.Name} {
			part, a := newDrainVolume(namespace, ref, store)
			parts = append(parts, part)
			owners = append(owners, a)
		}
		Expect(k8sClient.Delete(ctx, claim)).To(Succeed())
		checkHeld := func() {
			reconcileClaim()
			Expect(k8sClient.Get(ctx, claimKey, claim)).To(Succeed())
			Expect(claim.Finalizers).To(ContainElement(claimFinalizer))
			Expect(claim.Status.Active).To(BeFalse())
			Expect(meta.FindStatusCondition(claim.Status.Conditions, claimBoundCondition).Reason).To(Equal("WaitingForPartitions"))
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(device), device)).To(Succeed())
			Expect(device.Status.ClaimRef).To(Equal(ref))
			traceDrain("claim %s held at version %s WaitingForPartitions", claim.UID, claim.ResourceVersion)
		}
		checkHeld()
		for i, part := range parts {
			key := client.ObjectKeyFromObject(part)
			step := func() error { _, err := pm.Reconcile(ctx, reconcile.Request{NamespacedName: key}); return err }
			checkBlocked := func(reason string) {
				Expect(k8sClient.Get(ctx, key, part)).To(Succeed())
				Expect(part.Finalizers).To(ContainElement("storage.distort.io/partition-cleanup"))
				blocked := meta.FindStatusCondition(part.Status.Conditions, "CleanupBlocked")
				Expect(blocked).NotTo(BeNil())
				Expect(blocked.Status).To(Equal(metav1.ConditionTrue))
				Expect(blocked.Reason).To(Equal(reason))
				traceDrain("partition %s held at version %s %s", part.UID, part.ResourceVersion, reason)
			}
			a := owners[i]
			if i == 1 {
				Expect(k8sClient.Delete(ctx, part)).To(Succeed())
			}
			Expect(step()).To(Succeed())
			Expect(target.hosts).To(HaveKey(part.Status.NQN))
			if i == 1 {
				checkBlocked("WaitingForDetach")
			}
			Expect(k8sClient.Delete(ctx, a)).To(Succeed())
			Expect(step()).To(Succeed())
			if i == 0 {
				Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(a), a)).To(Succeed())
				Expect(a.Finalizers).To(ContainElement(attachment.Finalizer))
				checkBlocked("RevocationUnverified")
				checkHeld()
				Expect(step()).To(Succeed())
			}
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(a), a))).To(BeTrue())
			traceDrain("attachment %s released", a.UID)
			Expect(store.volumes).To(HaveKey(part.Status.ExternalID))
			if i == 0 {
				Expect(k8sClient.Delete(ctx, part)).To(Succeed())
				Expect(step()).To(HaveOccurred())
				checkBlocked("TeardownUnverified")
				checkHeld()
			}
			Expect(step()).To(Succeed())
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, part))).To(BeTrue())
			traceDrain("partition %s released", part.UID)
			if i == 0 {
				checkHeld()
				Expect(target.hosts).To(HaveKey(parts[1].Status.NQN))
				Expect(store.volumes).To(HaveKey(parts[1].Status.ExternalID))
			}
		}
		reconcileClaim()
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, claimKey, claim))).To(BeTrue())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(device), device)).To(Succeed())
		Expect(device.Status.ClaimRef).To(BeNil())
		traceDrain("claim %s gone, device %s released at version %s", ref.UID, device.UID, device.ResourceVersion)
		Expect(store.volumes).To(BeEmpty())
		Expect(target.exports).To(BeEmpty())
	})

	It("revokes the original export with a missing or replaced claim without touching the replacement", func() {
		target.loseReply, store.loseReply = false, false
		for _, replace := range []bool{false, true} {
			claim := &storage.NVMeDeviceClaim{ObjectMeta: metav1.ObjectMeta{GenerateName: "former-", Namespace: "default"}, Spec: storage.NVMeDeviceClaimSpec{SerialNumber: "serial-f32"}}
			Expect(k8sClient.Create(ctx, claim)).To(Succeed())
			ref := &storage.NVMeDeviceClaimReference{Namespace: claim.Namespace, Name: claim.Name, UID: claim.UID}
			part, a := newDrainVolume("default", ref, store)
			Expect(k8sClient.Delete(ctx, claim)).To(Succeed())
			if replace {
				claim.ObjectMeta = metav1.ObjectMeta{Name: ref.Name, Namespace: ref.Namespace}
				Expect(k8sClient.Create(ctx, claim)).To(Succeed())
				Expect(claim.UID).NotTo(Equal(ref.UID))
			}
			step := func() {
				_, err := pm.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(part)})
				Expect(err).NotTo(HaveOccurred())
			}
			step()
			Expect(target.hosts).To(HaveKey(part.Status.NQN))
			Expect(k8sClient.Delete(ctx, a)).To(Succeed())
			step()
			Expect(target.hosts).To(BeEmpty())
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(a), a))).To(BeTrue())
			Expect(k8sClient.Delete(ctx, part)).To(Succeed())
			step()
			Expect(store.volumes).To(BeEmpty())
			if replace {
				version := claim.ResourceVersion
				Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(claim), claim)).To(Succeed())
				Expect(claim.ResourceVersion).To(Equal(version))
				Expect(k8sClient.Delete(ctx, claim)).To(Succeed())
			}
		}
	})
})
