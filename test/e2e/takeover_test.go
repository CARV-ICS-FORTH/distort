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
	"k8s.io/apimachinery/pkg/api/meta"

	storage "distort/api/v1alpha1"
	"distort/internal/attachment"
)

// Only in the isolated fault lab. The extra finalizer prevents the competing
// CSI request from creating B until the observer releases this exact A.
// Failed probes intentionally leave the barrier in the disposable fixture.
const takeoverBarrier = "test.distort.io/observe-revocation"

func observeTarget(f recoveryFixture, host string) {
	s := f.part.Status
	out, err := kubectl("--request-timeout=30s", "exec", "-n", "distort-system", f.provider, "-c", "agent", "--", "python3", "-c", `
import json, os, pathlib, subprocess, sys
backend, nqn, host, block, uuid = sys.argv[1:]
if backend == "kernel":
    root = pathlib.Path("/sys/kernel/config/nvmet")
    sub = root/"subsystems"/nqn
    port = root/"ports"/"1"/"subsystems"/nqn
    names = os.listdir(root/"subsystems")
    if not host:
        assert nqn not in names and not os.path.lexists(port)
    else:
        assert port.resolve(strict=True) == sub and (sub/"attr_allow_any_host").read_text().strip() == "0"
        assert os.listdir(sub/"allowed_hosts") == [host]
        assert (sub/"allowed_hosts"/host).resolve(strict=True) == root/"hosts"/host
        assert os.listdir(sub/"namespaces") == ["1"]
        ns = sub/"namespaces"/"1"
        assert (ns/"enable").read_text().strip() == "1" and (ns/"device_path").read_text().strip() == block
    print(nqn, host, names)
else:
    def rpc(*args):
        data = json.loads(subprocess.check_output(["/opt/spdk/scripts/rpc.py", *args], timeout=7))
        assert isinstance(data,list)
        return data
    sub, = [s for s in rpc("nvmf_get_subsystems") if s["nqn"] == nqn]
    ctrls = rpc("nvmf_subsystem_get_controllers", nqn)
    queues = rpc("nvmf_subsystem_get_qpairs", nqn)
    print(sub, ctrls, queues)
    assert sub["allow_any_host"] is False
    assert [h["nqn"] for h in sub["hosts"]] == ([host] if host else [])
    ns, = sub["namespaces"]
    assert ns["nsid"] == 1 and ns["bdev_name"] == uuid
    if host:
        assert ctrls and queues and all(c["hostnqn"] == host for c in ctrls)
        assert all(q["cntlid"] in {c["cntlid"] for c in ctrls} for q in queues)
    else:
        assert not ctrls and not queues
`, f.part.Spec.TargetBackend, s.NQN, host, s.BackendVolumeID, s.SPDKLvolUUID)
	GinkgoWriter.Printf("provider inventory %s\n", out)
	Expect(err).NotTo(HaveOccurred())
}

func runTakeover(backend string) {
	// Each trial needs its own fresh device. Never run both on one fixture.
	finding := map[string]string{"spdk": "F25", "kernel": "F36"}[backend]
	if !strings.EqualFold(strings.TrimSpace(os.Getenv("DISTORT_FINDING")), finding) {
		Skip("select only " + finding + " on a clean disposable lab fixture")
	}
	const (
		claimName      = "regression-takeover-claim"
		storageClass   = "regression-takeover-sc"
		pvcName        = "regression-takeover-pvc"
		firstPod       = "regression-takeover-a"
		secondPod      = "regression-takeover-b"
		manualAttach   = "regression-takeover-competing"
		providerNode   = "distort-worker-1"
		firstConsumer  = "distort-master"
		secondConsumer = "distort-worker-2"
	)

	DeferCleanup(func() {
		_, _ = kubectl("delete", "pod", firstPod, secondPod, "--ignore-not-found", "--wait=false")
		_, _ = kubectl("delete", "volumeattachment", manualAttach, "--ignore-not-found", "--wait=false")
		_, _ = kubectl("delete", "pvc", pvcName, "--ignore-not-found", "--wait=false")
		_, _ = kubectl("delete", "storageclass", storageClass, "--ignore-not-found", "--wait=false")
		_, _ = kubectl("delete", "nvmedeviceclaim", claimName, "--ignore-not-found", "--wait=false")
	})

	serial := serialForNode(providerNode)
	Expect(serial).To(Equal("SN-" + providerNode))
	_, err := applyManifest(fmt.Sprintf(`
apiVersion: storage.distort.io/v1alpha1
kind: NVMeDeviceClaim
metadata:
  name: %s
spec:
  serialNumber: %s
---
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: %s
provisioner: storage.distort.io
volumeBindingMode: WaitForFirstConsumer
parameters:
  target-backend: %s
  volume-manager: partition
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: %s
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: %s
  resources:
    requests:
      storage: 64Mi
---
apiVersion: v1
kind: Pod
metadata:
  name: %s
spec:
  nodeSelector:
    kubernetes.io/hostname: %s
  containers:
  - name: consumer
    image: busybox:1.36
    command: ["sleep", "3600"]
    volumeMounts:
    - name: data
      mountPath: /data
  volumes:
  - name: data
    persistentVolumeClaim:
      claimName: %s
`, claimName, serial, storageClass, backend, pvcName, storageClass, firstPod, firstConsumer, pvcName))
	Expect(err).NotTo(HaveOccurred())

	Eventually(func(g Gomega) {
		out, getErr := kubectl("get", "pod", firstPod, "-o", "jsonpath={.status.phase}")
		g.Expect(getErr).NotTo(HaveOccurred())
		g.Expect(out).To(Equal("Running"))
	}, 240*time.Second, 5*time.Second).Should(Succeed())
	sequence := 0
	trace := func(event string) {
		sequence++
		GinkgoWriter.Printf("%s %02d %s %s\n", time.Now().UTC().Format(time.RFC3339Nano), sequence, backend, event)
	}
	exec := func(pod, script string) string {
		out, execErr := kubectl("--request-timeout=25s", "exec", pod, "--", "sh", "-ec", script)
		Expect(execErr).NotTo(HaveOccurred())
		return strings.TrimSpace(out)
	}
	pvName, err := kubectl("get", "pvc", pvcName, "-o", "jsonpath={.spec.volumeName}")
	Expect(err).NotTo(HaveOccurred())
	f := recoveryFixture{pv: strings.TrimSpace(pvName), provider: recoveryAgent(providerNode), consumer: recoveryAgent(firstConsumer)}
	f.part = f.partition()
	Expect(f.part.Spec.NodeName).To(Equal(providerNode))
	Expect(f.part.Spec.TargetBackend).To(Equal(backend))
	f.fsUUID = f.filesystemUUID()
	attachmentName := attachment.Name(f.part.UID)
	getOwner := func(g Gomega) storage.NVMeVolumeAttachment {
		raw, getErr := kubectl("get", "nvmevolumeattachment", attachmentName, "-o", "json")
		g.Expect(getErr).NotTo(HaveOccurred())
		var a storage.NVMeVolumeAttachment
		g.Expect(json.Unmarshal([]byte(raw), &a)).To(Succeed())
		g.Expect(a.Spec.VolumeRef.UID).To(Equal(string(f.part.UID)))
		return a
	}
	a := getOwner(Default)
	Expect(a.Spec.NodeID).To(Equal(firstConsumer))
	Expect(a.Spec.HostNQN).To(Equal(attachment.HostNQN(firstConsumer)))
	Expect(a.Finalizers).To(ConsistOf(attachment.Finalizer))
	observeTarget(f, a.Spec.HostNQN)
	f.digest = exec(firstPod, `for n in 1 2 3; do echo "A-$n"; done | timeout 10 dd of=/data/records conv=fsync 2>/tmp/dd.log; sha256sum /data/records`)
	trace(fmt.Sprintf("A uid=%s id=%s synced %s", a.UID, a.Spec.AttachmentID, f.digest))
	_, err = applyManifest(fmt.Sprintf(`
apiVersion: storage.k8s.io/v1
kind: VolumeAttachment
metadata:
  name: %s
spec:
  attacher: storage.distort.io
  nodeName: %s
  source:
    persistentVolumeName: %s
`, manualAttach, secondConsumer, strings.TrimSpace(pvName)))
	Expect(err).NotTo(HaveOccurred())

	By("Proving a competing node cannot acquire the single-writer attachment")
	Eventually(func(g Gomega) {
		out, getErr := kubectl("get", "volumeattachment", manualAttach,
			"-o", "jsonpath={.status.attachError.message}")
		g.Expect(getErr).NotTo(HaveOccurred())
		g.Expect(out).To(ContainSubstring("attached to node"))
	}, 120*time.Second, 3*time.Second).Should(Succeed())
	// Keep A issuing bounded fsyncs. A missing process, read-only mount,
	// timeout or kubectl failure is inconclusive, never fencing evidence.
	exec(firstPod, `(
		n=0
		while [ "$n" -lt 240 ]; do
			n=$((n+1))
			if echo "$n" | timeout 10 dd of=/data/probe conv=fsync 2>/tmp/io.err; then
				echo "ack $n"
			else
				rc=$?
				echo "failed $n rc=$rc $(cat /tmp/io.err)"
				exit 1
			fi
			sleep 1
		done
	) </dev/null >/tmp/io.trace 2>&1 &`)
	Eventually(func() string { return exec(firstPod, "cat /tmp/io.trace") }, 20*time.Second, time.Second).Should(ContainSubstring("ack 2"))
	observeTarget(f, a.Spec.HostNQN)
	Expect(exec(firstPod, "cat /tmp/io.trace")).NotTo(ContainSubstring("failed"))
	trace("B denied while A still writing")

	// Install the observer barrier atomically with the fault injection.
	patchOwner := func(current storage.NVMeVolumeAttachment, finalizers []string, approve bool) {
		Expect(current.UID).To(Equal(a.UID))
		metadata := map[string]any{"uid": current.UID, "resourceVersion": current.ResourceVersion, "finalizers": finalizers}
		if approve {
			Expect(current.Finalizers).To(ConsistOf(attachment.Finalizer))
			Expect(current.DeletionTimestamp).To(BeNil())
			metadata["annotations"] = map[string]string{attachment.ForceDetachAnnotation: firstConsumer}
		}
		patch, marshalErr := json.Marshal(map[string]any{"metadata": metadata})
		Expect(marshalErr).NotTo(HaveOccurred())
		_, patchErr := kubectl("patch", "nvmevolumeattachment", attachmentName, "--type=merge", "-p", string(patch))
		Expect(patchErr).NotTo(HaveOccurred())
	}
	patchOwner(getOwner(Default), []string{attachment.Finalizer, takeoverBarrier}, true)
	trace("requested controlled revocation with B blocked")
	Eventually(func(g Gomega) {
		current := getOwner(g)
		g.Expect(current.UID).To(Equal(a.UID))
		g.Expect(current.DeletionTimestamp).NotTo(BeNil())
		g.Expect(current.Finalizers).To(ConsistOf(takeoverBarrier))
	}, 180*time.Second, time.Second).Should(Succeed())
	observeTarget(f, "")
	trace("provider retired A, observer holds old UID")
	Eventually(func() string { return exec(firstPod, "cat /tmp/io.trace") }, 30*time.Second, time.Second).Should(ContainSubstring("failed "))
	probes := exec(firstPod, "cat /tmp/io.trace")
	trace(probes)
	Expect(probes).To(MatchRegexp(`(?m)^failed [0-9]+ rc=1 .*Input/output error`))
	out, reconnectErr := kubectl("--request-timeout=25s", "exec", "-n", "distort-system", f.consumer, "-c", "agent", "--", "timeout", "15", "nvme", "connect", "--duplicate-connect", "-t", "rdma", "-a", f.part.Status.PortalIP, "-s", strconv.Itoa(f.part.Status.PortalPort), "-n", f.part.Status.NQN, "--hostnqn", a.Spec.HostNQN)
	trace("A reconnect " + out)
	Expect(reconnectErr).To(HaveOccurred())
	Expect(out).To(MatchRegexp(`(?i)(connect_invalid_host|host is not authorized|invalid subsystem nqn|connect_invalid_param.*subsysnqn)`), "require explicit target rejection")
	observeTarget(f, "")
	_, err = kubectl("delete", "pod", firstPod, "--wait=true", "--timeout=120s")
	Expect(err).NotTo(HaveOccurred())
	held := getOwner(Default)
	Expect(held.Finalizers).To(ConsistOf(takeoverBarrier))
	Expect(held.DeletionTimestamp).NotTo(BeNil())
	patchOwner(held, []string{}, false)
	trace("A Pod removed and barrier released")
	var b storage.NVMeVolumeAttachment
	Eventually(func(g Gomega) {
		b = getOwner(g)
		g.Expect(b.UID).NotTo(Equal(a.UID))
		g.Expect(b.Spec.NodeID).To(Equal(secondConsumer))
		g.Expect(b.Spec.HostNQN).To(Equal(attachment.HostNQN(secondConsumer)))
		g.Expect(b.Spec.AttachmentID).NotTo(Equal(a.Spec.AttachmentID))
		g.Expect(b.Status.ObservedAttachmentID).To(Equal(b.Spec.AttachmentID))
		g.Expect(meta.IsStatusConditionTrue(b.Status.Conditions, attachment.AccessReadyCondition)).To(BeTrue())
		attached, getErr := kubectl("get", "volumeattachment", manualAttach, "-o", "jsonpath={.status.attached}")
		g.Expect(getErr).NotTo(HaveOccurred())
		g.Expect(attached).To(Equal("true"))
	}, 180*time.Second, time.Second).Should(Succeed())
	trace(fmt.Sprintf("B ready uid=%s id=%s", b.UID, b.Spec.AttachmentID))
	_, err = applyManifest(fmt.Sprintf(`
apiVersion: v1
kind: Pod
metadata:
  name: %s
spec:
  nodeSelector:
    kubernetes.io/hostname: %s
  containers:
  - name: consumer
    image: busybox:1.36
    command: ["sleep", "3600"]
    volumeMounts:
    - name: data
      mountPath: /data
  volumes:
  - name: data
    persistentVolumeClaim:
      claimName: %s
`, secondPod, secondConsumer, pvcName))
	Expect(err).NotTo(HaveOccurred())
	Eventually(func(g Gomega) {
		out, getErr := kubectl("get", "pod", secondPod, "-o", "jsonpath={.status.phase}")
		g.Expect(getErr).NotTo(HaveOccurred())
		g.Expect(out).To(Equal("Running"))
	}, 180*time.Second, 5*time.Second).Should(Succeed())
	Expect(getOwner(Default).UID).To(Equal(b.UID))
	observeTarget(f, b.Spec.HostNQN)
	current := f.partition()
	Expect(current.UID).To(Equal(f.part.UID))
	Expect(current.Status.NQN).To(Equal(f.part.Status.NQN))
	Expect(current.Status.KernelPartitionUUID).To(Equal(f.part.Status.KernelPartitionUUID))
	Expect(current.Status.SPDKLvolUUID).To(Equal(f.part.Status.SPDKLvolUUID))
	f.consumer = recoveryAgent(secondConsumer)
	Expect(f.filesystemUUID()).To(Equal(f.fsUUID))
	Expect(exec(secondPod, "sha256sum /data/records")).To(Equal(f.digest))
	trace("B verified A records and synced " + exec(secondPod, `echo B-4 | timeout 10 dd of=/data/new conv=fsync 2>/tmp/dd.log; sha256sum /data/new`))
	_, err = kubectl("delete", "pod", secondPod, "--wait=true", "--timeout=120s")
	Expect(err).NotTo(HaveOccurred())
	_, err = kubectl("delete", "volumeattachment", manualAttach, "--ignore-not-found", "--timeout=180s")
	Expect(err).NotTo(HaveOccurred())
	Eventually(func(g Gomega) {
		remaining, getErr := kubectl("get", "nvmevolumeattachment", attachmentName, "--ignore-not-found", "-o", "name")
		g.Expect(getErr).NotTo(HaveOccurred())
		g.Expect(remaining).To(BeEmpty())
	}, 180*time.Second, time.Second).Should(Succeed())
	_, err = kubectl("delete", "pvc", pvcName, "--timeout=180s")
	Expect(err).NotTo(HaveOccurred())
	Eventually(func(g Gomega) {
		remaining, getErr := kubectl("get", "nvmepartition", f.pv, "--ignore-not-found", "-o", "name")
		g.Expect(getErr).NotTo(HaveOccurred())
		g.Expect(remaining).To(BeEmpty())
	}, 180*time.Second, time.Second).Should(Succeed())
	trace("attachment and partition cleanup completed")
}
