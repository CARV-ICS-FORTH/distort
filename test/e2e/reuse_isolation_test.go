//go:build e2e

package e2e

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	storage "distort/api/v1alpha1"
	"distort/internal/attachment"
	"distort/internal/volumeidentity"
)

// Extend F3 with Immediate binding. No consumer exists when the entire
// replacement is checked, so CSI cannot obscure an old filesystem.
const reuseNamespace = "distort-f26"

type reuseLab struct{ backend, provider, consumer string }

func (l reuseLab) setup() {
	serial := serialForNode(l.provider)
	Expect(serial).To(Equal("SN-" + l.provider))
	_, err := kubectl("create", "namespace", reuseNamespace)
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(func() {
		_, err := kubectl("delete", "namespace", reuseNamespace, "--timeout=180s")
		Expect(err).NotTo(HaveOccurred())
	})
	_, err = applyManifest(fmt.Sprintf(`
apiVersion: storage.distort.io/v1alpha1
kind: NVMeDeviceClaim
metadata:
  name: f26-owner
  namespace: distort-f26
spec:
  serialNumber: %s
`, serial))
	Expect(err).NotTo(HaveOccurred())
	for _, fs := range []string{"ext4", "xfs"} {
		class := "distort-f26-" + fs
		out, err := kubectl("get", "storageclass", class, "--ignore-not-found", "-o", "name")
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(BeEmpty())
		_, err = applyManifest(fmt.Sprintf(`
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: %s
provisioner: storage.distort.io
volumeBindingMode: Immediate
parameters:
  target-backend: %s
  volume-manager: partition
  csi.storage.k8s.io/fstype: %s
`, class, l.backend, fs))
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() {
			_, err := kubectl("delete", "storageclass", class)
			Expect(err).NotTo(HaveOccurred())
		})
	}
	Eventually(func(g Gomega) {
		out, err := kubectl("get", "nvmedeviceclaim", "-n", reuseNamespace, "f26-owner", "-o", "jsonpath={.status.active}")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(out).To(Equal("true"))
	}).Should(Succeed())
}

func (l reuseLab) allocate(name, fs string, mib int) storage.NVMePartition {
	_, err := applyManifest(fmt.Sprintf(`
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  namespace: distort-f26
  name: %s
spec:
  accessModes: [ReadWriteOnce]
  resources:
    requests:
      storage: %dMi
  storageClassName: distort-f26-%s
`, name, mib, fs))
	Expect(err).NotTo(HaveOccurred())
	var pv string
	Eventually(func(g Gomega) {
		out, err := kubectl("get", "pvc", name, "-n", reuseNamespace, "-o", "jsonpath={.spec.volumeName}")
		g.Expect(err).NotTo(HaveOccurred())
		pv = strings.TrimSpace(out)
		g.Expect(pv).NotTo(BeEmpty())
	}).Should(Succeed())
	raw, err := kubectl("get", "nvmepartition", pv, "-n", reuseNamespace, "-o", "json")
	Expect(err).NotTo(HaveOccurred())
	var part storage.NVMePartition
	Expect(json.Unmarshal([]byte(raw), &part)).To(Succeed())
	id, err := volumeidentity.New(reuseNamespace, pv, part.UID)
	Expect(err).NotTo(HaveOccurred())
	out, err := kubectl("get", "nvmevolumeattachment", attachment.Name(part.UID), "-n", reuseNamespace,
		"--ignore-not-found", "-o", "name")
	Expect(err).NotTo(HaveOccurred())
	Expect(out).To(BeEmpty())
	Expect(part.Status.ExternalID).To(Equal(id.ExternalID))
	Expect(part.Status.NQN).To(Equal(volumeidentity.NQN(id.ExternalID)))
	Expect(part.Spec.NodeName).To(Equal(l.provider))
	Expect(part.Spec.ParentDeviceSerialNumber).To(Equal("SN-" + l.provider))
	Expect(part.Spec.TargetBackend).To(Equal(l.backend))
	Expect(part.Status.InitializationRequired).To(BeTrue())
	Expect(part.Status.InitializationDurationMillis).To(BeNumerically(">", 0))
	Expect(part.Status.AllocationPhase).To(Equal("Publishing"))
	Expect(part.Status.AllocatedCapacity.Value()).To(Equal(int64(mib) << 20))
	Expect(part.Status.State).To(Equal(storage.NVMePartitionStateExported))
	GinkgoWriter.Printf("F26 %s UID=%s status=%+v\n", name, part.UID, part.Status)
	return part
}

func (l reuseLab) mount(name, fs string) {
	_, err := applyManifest(fmt.Sprintf(`
apiVersion: v1
kind: Pod
metadata:
  namespace: distort-f26
  name: consumer-%[1]s
spec:
  nodeSelector:
    kubernetes.io/hostname: %[2]s
  containers:
  - name: test
    image: busybox:1.36
    command: ["sleep","3600"]
    volumeMounts:
    - name: data
      mountPath: /data
  volumes:
  - name: data
    persistentVolumeClaim:
      claimName: %[1]s
`, name, l.consumer))
	Expect(err).NotTo(HaveOccurred())
	_, err = kubectl("wait", "-n", reuseNamespace, "--for=condition=Ready", "pod/consumer-"+name, "--timeout=180s")
	Expect(err).NotTo(HaveOccurred())
	Expect(reuseExec(name, `awk '$2=="/data"{print $3}' /proc/mounts`)).To(Equal(fs))
}

func reuseExec(name, script string) string {
	out, err := kubectl("exec", "-n", reuseNamespace, "consumer-"+name, "--", "sh", "-ec", script)
	Expect(err).NotTo(HaveOccurred())
	return strings.TrimSpace(out)
}

func reuseDetach(name string, part storage.NVMePartition) {
	_, err := kubectl("delete", "pod", "consumer-"+name, "-n", reuseNamespace, "--timeout=120s")
	Expect(err).NotTo(HaveOccurred())
	Eventually(func(g Gomega) {
		out, err := kubectl("get", "nvmevolumeattachment", attachment.Name(part.UID), "-n", reuseNamespace,
			"--ignore-not-found", "-o", "name")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(out).To(BeEmpty())
	}).Should(Succeed())
}

func reuseDelete(name string, part storage.NVMePartition) {
	_, err := kubectl("delete", "pvc", name, "-n", reuseNamespace, "--timeout=120s")
	Expect(err).NotTo(HaveOccurred())
	Eventually(func(g Gomega) {
		out, err := kubectl("get", "nvmepartition", part.Name, "-n", reuseNamespace, "--ignore-not-found", "-o", "name")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(out).To(BeEmpty())
	}).Should(Succeed())
}

// Read only. The kernel fixture opens the verified partition, never its parent.
// SPDK's verify-only mode opens a read-only descriptor on the identified lvol.
const verifyReplacement = `
import json, os, socket, stat, sys
alias, uid, length = sys.argv[1:]
size = int(length)
if not uid:
    assert stat.S_ISBLK(os.stat(alias).st_mode)
    with open(alias, "rb", buffering=0) as disk:
        assert disk.seek(0, 2) == size
        disk.seek(0)
        left = size
        while left:
            buf = disk.read(min(1048576, left))
            assert buf and buf == bytes(len(buf)), "stale data at %d" % (size-left)
            left -= len(buf)
else:
    sock = socket.socket(socket.AF_UNIX)
    sock.settimeout(120)
    sock.connect("/var/tmp/spdk.sock")
    params = dict(alias=alias, uuid=uid, bytes=size, verify_only=True)
    req = dict(jsonrpc="2.0", id=1, method="distort_lvol_initialize", params=params)
    sock.sendall((json.dumps(req)+"\n").encode())
    reply = json.loads(sock.makefile().readline())
    assert reply["result"] == size, reply
print(size)
`

func (l reuseLab) verifyReuse(a, b, c storage.NVMePartitionStatus) {
	pod := recoveryAgent(l.provider)
	if l.backend == "kernel" {
		Expect(c.KernelDiskUUID).NotTo(BeEmpty())
		Expect(a.KernelEndBytes - a.KernelStartBytes + 1).To(Equal(a.AllocatedCapacity.Value()))
		Expect(c.KernelDiskUUID).To(Equal(a.KernelDiskUUID))
		Expect(b.KernelDiskUUID).To(Equal(a.KernelDiskUUID))
		Expect(c.KernelPartitionUUID).NotTo(Equal(a.KernelPartitionUUID))
		Expect(c.KernelStartBytes).To(Equal(a.KernelStartBytes))
		Expect(c.KernelEndBytes).To(BeNumerically("<=", a.KernelEndBytes))
		Expect(c.KernelEndBytes - c.KernelStartBytes + 1).To(Equal(c.AllocatedCapacity.Value()))
		Expect(a.KernelEndBytes).To(BeNumerically("<", b.KernelStartBytes))
		Expect(c.BackendVolumeID).To(MatchRegexp(`^/dev/nvme[0-9]+n1p[0-9]+$`))
	} else {
		Expect(c.SPDKLvolUUID).NotTo(BeEmpty())
		Expect(c.SPDKLvolUUID).NotTo(Equal(a.SPDKLvolUUID))
		Expect(c.SPDKLvstoreUUID).To(Equal(a.SPDKLvstoreUUID))
		Expect(b.SPDKLvstoreUUID).To(Equal(a.SPDKLvstoreUUID))
		// Thick A+B+C cannot fit in the store simultaneously. With B still
		// allocated, this is a lower bound on clusters reused from A by C.
		out, err := kubectl("exec", "-n", "distort-system", pod, "-c", "agent", "--",
			"/opt/spdk/scripts/rpc.py", "bdev_lvol_get_lvstores")
		Expect(err).NotTo(HaveOccurred())
		var stores []struct {
			UUID     string
			Clusters int64 `json:"total_data_clusters"`
			Size     int64 `json:"cluster_size"`
		}
		Expect(json.Unmarshal([]byte(out), &stores)).To(Succeed())
		var capacity int64
		for _, store := range stores {
			if store.UUID == c.SPDKLvstoreUUID {
				capacity = store.Clusters * store.Size
			}
		}
		Expect(capacity).To(BeNumerically(">", 0))
		overlap := a.AllocatedCapacity.Value() + b.AllocatedCapacity.Value() + c.AllocatedCapacity.Value() - capacity
		Expect(overlap).To(BeNumerically(">", 0))
		GinkgoWriter.Printf("F26 minimum SPDK extent reuse in bytes=%d\n", overlap)
	}
	length := strconv.FormatInt(c.AllocatedCapacity.Value(), 10)
	out, err := kubectl("exec", "-n", "distort-system", pod, "-c", "agent", "--", "python3", "-I", "-c", verifyReplacement,
		c.BackendVolumeID, c.SPDKLvolUUID, length)
	Expect(err).NotTo(HaveOccurred())
	Expect(strings.TrimSpace(out)).To(Equal(length))
	GinkgoWriter.Printf("F26 verified %s zero bytes before first mount\n", length)
}

func (l reuseLab) reuse(oldFS, newFS string, size int) {
	By(fmt.Sprintf("F26 %s to %s with replacement size %dMi", oldFS, newFS, size))
	a := l.allocate("a", oldFS, 432)
	b := l.allocate("b", "ext4", 400)
	l.mount("a", oldFS)
	l.mount("b", "ext4")
	const corpus = "dd if=/dev/urandom of=/data/corpus bs=1M count=16 2>/dev/null; sync; sha256sum /data/corpus"
	const checksum = "sha256sum /data/corpus"
	// Fill more of A than the maximum non-overlapping region on the lab disk.
	fill := strings.Replace(corpus, "count=16", "count=300", 1)
	digestA := reuseExec("a", "echo F26-previous-owner > /data/marker; "+fill)
	digestB := reuseExec("b", corpus)
	GinkgoWriter.Printf("F26 before reuse A=%s B=%s\n", digestA, digestB)
	reuseDetach("a", a)
	reuseDelete("a", a)
	c := l.allocate("c", newFS, size)
	l.verifyReuse(a.Status, b.Status, c.Status)
	l.mount("c", newFS)
	digestC := reuseExec("c", "test ! -e /data/marker; test ! -e /data/corpus; "+corpus)
	Expect(reuseExec("b", checksum)).To(Equal(digestB))
	reuseDetach("c", c)
	reuseDetach("b", b)
	l.mount("c", newFS)
	l.mount("b", "ext4")
	Expect(reuseExec("c", checksum)).To(Equal(digestC))
	Expect(reuseExec("b", checksum)).To(Equal(digestB))
	GinkgoWriter.Printf("F26 after remount C=%s B=%s\n", digestC, digestB)
	reuseDetach("c", c)
	reuseDetach("b", b)
	reuseDelete("c", c)
	reuseDelete("b", b)
}

var _ = Describe("Pre-format reuse isolation", Label("F3", "F26", "volume-isolation"), Serial, func() {
	for _, lab := range []reuseLab{
		{"kernel", "distort-worker-2", "distort-worker-1"},
		{"spdk", "distort-worker-1", "distort-worker-2"},
	} {
		It("isolates replacement storage on "+lab.backend, Label(lab.backend), func() {
			if os.Getenv("DISTORT_F26") != "1" {
				Skip("set DISTORT_F26=1 on a clean guarded lab")
			}
			SetDefaultEventuallyTimeout(180 * time.Second)
			lab.setup()
			lab.reuse("ext4", "ext4", 432)
			lab.reuse("ext4", "xfs", 352)
			lab.reuse("xfs", "xfs", 432)
			lab.reuse("xfs", "ext4", 352)
		})
	}
})
