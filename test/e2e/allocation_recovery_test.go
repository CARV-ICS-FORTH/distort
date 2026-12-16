//go:build e2e

package e2e

import (
	"encoding/json"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	storagev1alpha1 "distort/api/v1alpha1"
	"distort/internal/attachment"
	"distort/internal/volumeidentity"
)

// F27 is opt-in within the existing guarded two-backend persistence tests.
// Only change runtime export state after the consumer has detached.
type recoveryFixture struct {
	pv, provider, consumer string
	part                   storagev1alpha1.NVMePartition
	digest, fsUUID         string
}

func recoveryAgent(node string) string {
	pod, err := kubectl("get", "pod", "-n", "distort-system", "-l", "app.kubernetes.io/component=agent",
		"--field-selector", "spec.nodeName="+node+",status.phase=Running", "-o", "jsonpath={.items[*].metadata.name}")
	Expect(err).NotTo(HaveOccurred())
	Expect(strings.Fields(pod)).To(HaveLen(1))
	return strings.TrimSpace(pod)
}

func (f recoveryFixture) partition() storagev1alpha1.NVMePartition {
	out, err := kubectl("get", "nvmepartition", f.pv, "-o", "json")
	Expect(err).NotTo(HaveOccurred())
	var part storagev1alpha1.NVMePartition
	Expect(json.Unmarshal([]byte(out), &part)).To(Succeed())
	Expect(part.DeletionTimestamp).To(BeNil())
	Expect(part.Status.AllocationPhase).To(Equal("Publishing"))
	Expect(part.Status.State).To(Equal(storagev1alpha1.NVMePartitionStateExported))
	return part
}

func (f recoveryFixture) filesystemUUID() string {
	out, err := kubectl("exec", "-n", "distort-system", f.consumer, "-c", "agent", "--", "sh", "-ec", `
for entry in /sys/class/nvme/nvme*/subsysnqn; do
  [ "$(cat "$entry")" = "$1" ] || continue
  ctrl=$(basename "$(dirname "$entry")")
  blkid -p -o value -s UUID "/dev/${ctrl}n1"
done`, "sh", f.part.Status.NQN)
	Expect(err).NotTo(HaveOccurred())
	Expect(strings.Fields(out)).To(HaveLen(1))
	return strings.TrimSpace(out)
}

func recordRecoveryFixture(backend, target, consumer string) recoveryFixture {
	By("F27 recording the original allocation and synced filesystem contents")
	pv, err := kubectl("get", "pvc", "e2e-distort-pvc", "-o", "jsonpath={.spec.volumeName}")
	Expect(err).NotTo(HaveOccurred())
	f := recoveryFixture{pv: strings.TrimSpace(pv), provider: recoveryAgent(target), consumer: recoveryAgent(consumer)}
	f.part = f.partition()
	Expect(f.part.Spec.NodeName).To(Equal(target))
	Expect(f.part.Spec.ParentDeviceSerialNumber).To(Equal("SN-" + target))
	Expect(f.part.Spec.TargetBackend).To(Equal(backend))
	id, err := volumeidentity.New(f.part.Namespace, f.part.Name, f.part.UID)
	Expect(err).NotTo(HaveOccurred())
	Expect(f.part.Status.NQN).To(Equal(volumeidentity.NQN(id.ExternalID)))
	if backend == "kernel" {
		Expect(f.part.Status.KernelDiskUUID).NotTo(BeEmpty())
		Expect(f.part.Status.KernelPartitionUUID).NotTo(BeEmpty())
		extent := f.part.Status.KernelEndBytes - f.part.Status.KernelStartBytes + 1
		Expect(extent).To(Equal(f.part.Status.AllocatedCapacity.Value()))
	} else {
		Expect(f.part.Status.SPDKLvstoreUUID).NotTo(BeEmpty())
		Expect(f.part.Status.SPDKLvolUUID).NotTo(BeEmpty())
	}
	f.digest, err = kubectl("exec", "e2e-distort-pod", "--", "sh", "-ec",
		"dd if=/dev/urandom of=/data/f27 bs=1M count=4 2>/dev/null && sync && sha256sum /data/f27")
	Expect(err).NotTo(HaveOccurred())
	f.fsUUID = f.filesystemUUID()
	GinkgoWriter.Printf("F27 before recovery: uid=%s allocation=%+v filesystem=%s checksum=%s\n",
		f.part.UID, f.part.Status, f.fsUUID, f.digest)
	return f
}

func (f recoveryFixture) interruptExport() {
	By("F27 waiting for detach before interrupting only the runtime export")
	Eventually(func(g Gomega) {
		out, err := kubectl("get", "nvmevolumeattachment", attachment.Name(f.part.UID), "--ignore-not-found", "-o", "name")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(out).To(BeEmpty())
	}).Should(Succeed())
	curr := f.partition()
	Expect(curr.UID).To(Equal(f.part.UID))
	Expect(curr.Status.NQN).To(Equal(f.part.Status.NQN))
	exec := func(args ...string) (string, error) {
		return kubectl(append([]string{"exec", "-n", "distort-system", f.provider, "-c", "agent", "--"}, args...)...)
	}
	nqn := f.part.Status.NQN
	if f.part.Spec.TargetBackend == "spdk" {
		const rpc = "/opt/spdk/scripts/rpc.py"
		_, err := exec(rpc, "nvmf_delete_subsystem", nqn)
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			out, err := exec(rpc, "nvmf_get_subsystems")
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(ContainSubstring(nqn))
		}).Should(Succeed())
	} else {
		path := "/sys/kernel/config/nvmet/subsystems/" + nqn + "/namespaces/1/enable"
		_, err := exec("sh", "-ec", `test "$(cat "$1")" = 1 && echo 0 > "$1"`, "sh", path)
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			out, err := exec("cat", path)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(out)).To(Equal("1"))
		}).Should(Succeed())
	}
}

func (f recoveryFixture) verifyRecovery() {
	By("F27 verifying the same backend identity, filesystem and contents after remount")
	curr := f.partition()
	Expect(curr.UID).To(Equal(f.part.UID))
	before, after := f.part.Status, curr.Status
	before.Conditions, after.Conditions = nil, nil
	Expect(after).To(Equal(before))
	Expect(f.filesystemUUID()).To(Equal(f.fsUUID))
	digest, err := kubectl("exec", "e2e-distort-pod", "--", "sha256sum", "/data/f27")
	Expect(err).NotTo(HaveOccurred())
	Expect(digest).To(Equal(f.digest))
	GinkgoWriter.Printf("F27 after recovery: uid=%s allocation=%+v filesystem=%s checksum=%s\n",
		curr.UID, after, f.fsUUID, digest)
}
