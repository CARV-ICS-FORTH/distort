---
title: "Using DISTORT"
description: "Understand how to manage physical drives, allocate devices via NVMeDeviceClaim CRDs, and provision volumes using StorageClasses."
type: "page"
---

Once DISTORT is deployed, it seamlessly integrates with standard Kubernetes storage workflows. This guide covers how administrators manage physical hardware and how developers request high-performance RDMA storage volumes.

---

## Install DISTORT

Add the chart repository and update its local index:

```bash
helm repo add distort https://distort-csi.dev/charts
helm repo update
```

Install the standard release, built from the `dev` branch:

```bash
helm install distort distort/distort \
  --namespace distort-system \
  --create-namespace
```

Install the BXI variant when the nodes require BXI support:

```bash
helm install distort distort/distort-bxi \
  --namespace distort-system \
  --create-namespace
```

Omitting `--version` selects the newest stable version of that chart. Add, for
example, `--version 0.5.0` to select a specific release. The two variants share
semantic versions but use separate charts and image tags.

---

## Schedule storage providers and consumers

Storage providers and workload consumers do not need to be the same nodes. Use
the component scheduling values to keep the privileged agent on NVMe/RDMA nodes
while installing the CSI node service wherever application Pods may consume a
DISTORT volume:

```yaml
agent:
  nodeSelector:
    distort.io/storage-provider: "true"

csiNode:
  nodeSelector:
    distort.io/storage-consumer: "true"

manager:
  nodeSelector:
    kubernetes.io/os: linux

csiController:
  nodeSelector:
    kubernetes.io/os: linux
```

Each component also has independent `tolerations` and `affinity` values. The
CSI node selector must include every node on which a consuming Pod may run. The
legacy top-level `nodeSelector`, `tolerations`, and `affinity` values remain as
backward-compatible fallbacks; a non-empty component value takes precedence.

---

## Hardware Discovery & Device Allocation

By design, DISTORT decouples **physical drive discovery** from **workload allocation**. This ensures that administrators have full, declarative control over which physical devices are consumed by the storage engine.

```mermaid
flowchart TD
    classDef admin fill:#1e3a8a,stroke:#3b82f6,stroke-width:2px,color:#fff;
    classDef agent fill:#312e81,stroke:#6366f1,stroke-width:2px,color:#fff;
    classDef state fill:#374151,stroke:#9ca3af,stroke-width:2px,color:#67e8f9;

    agent1(["1. Agent scans PCIe bus"]) --> dev1[("NVMeDevice CRD<br/>Discovered")]
    admin1(["2. Admin writes Claim Spec"]) --> claim1[("NVMeDeviceClaim CRD<br/>Declared")]
    claim1 --> mgr(["3. Manager binds Claim to Device"])
    dev1 --> mgr
    mgr --> active[("Drive marked ACTIVE")]

    class admin1,claim1 admin;
    class agent1,dev1 agent;
    class mgr,active state;
```

---

### Step 1: Discover Underlying Hardware

The `distort-agent` DaemonSet scans the PCIe bus on every storage-providing worker node and dynamically publishes discovered drives as cluster-wide `NVMeDevice` resources. 

To view the discovered hardware in your cluster:

```bash
kubectl get nvmedevices
```

This returns a list of discovered controllers, showing their status, capacity, NUMA alignment, serial number, and hosting node.

### Limit discovery to approved devices

The agent accepts two optional environment variables containing exact, comma-separated PCI addresses:

- `NVME_ALLOWED_DEVICES` limits discovery to the listed controllers.
- `NVME_EXCLUDE_DEVICES` removes listed controllers from discovery; exclusion wins when both variables are set.

For example, `0000:04:00.0,0000:05:00.0` selects two exact addresses. Substring and partial-address matches are deliberately rejected. These variables are not currently first-class Helm values, so installations that need them must add the environment entries to the agent workload through their deployment customization. Confirm the PCI addresses and mounted-device state before enabling an agent; assigning an OS or otherwise in-use controller to SPDK can make the host unavailable or destroy data.

### Dedicate the entire controller

Only offer **empty, dedicated controllers** to DISTORT. Placement uses namespace
ID 1. Binding a PCI function to SPDK affects every namespace, including those
that contribute no capacity. Keep boot disks, foreign filesystems, swap, RAID,
device-mapper volumes and other consumers off the whole controller. Keep
automounters and other storage managers away from it throughout provisioning.
An idle disk can still contain valuable data. Verify the serial and PCI slot
independently before claiming it.

Malformed PCI lists stop discovery. `NVME_ALLOW_UNSAFE_MOUNT_INSPECTION=true`
applies only to discovery. Provisioning always requires successful inspection.
Keep the chart's `hostPID`, privileged agent and host `/sys` and `/dev` mounts.
The agent checks host PID 1 and agent mount tables, swap, block holders, child
partitions and kernel targets. It refuses to reset a userspace device for
kernel provisioning.

For `RetryableDevicePreflightFailed`, read the partition's `ProvisioningReady`
message and correct the inventory, policy or usage conflict. For
`TerminalDevicePostflightFailed`, stop new work on the controller. Preserve the
claim, partition and finalizers. Capture their UIDs, the PCI driver, namespace
mapping, SPDK RPC inventory and agent logs before investigating the failed
transition. Verify the existing data and ownership before any manual recovery.
A blind driver reset or retry can affect every namespace. Quarantine also
holds the cleanup finalizer. A stored PCI address alone cannot authorize
reattachment. See [SPDK cleanup after a restart](#spdk-cleanup-after-a-restart)
for the additional evidence required during deletion.

### RDMA readiness

A storage node is eligible for placement only while its agent discovers a port
whose state is exactly `ACTIVE`, maps it to a supported Ethernet/RoCEv2 or
InfiniBand interface, selects a routable unicast address, and refreshes the node
heartbeat. IPv4 is preferred when both address families are configured; a
global IPv6 address is a supported fallback. Loopback, unspecified, multicast,
and link-local addresses are rejected. DISTORT does not advertise an NVMe/TCP
fallback because its current target and CSI data path is RDMA-only.

Native InfiniBand nodes must have an IPoIB interface, such as `ib0` or `ibs2`,
configured with an address reachable from every NVMe/RDMA initiator. The agent
matches that interface to the active InfiniBand device and port through its
network type, PCI parent, and port index. This also supports drivers where the
InfiniBand `gid_attrs/ndevs` files do not expose the associated IPoIB interface.
The agent loads the `ib_ipoib` module when available, but host networking must
still configure the interface address and route persistently.

Inspect the published endpoint and readiness with:

```bash
kubectl get rdmastoragenodes
kubectl get rdmastoragenode <node-name> -o yaml
```

#### Reading node health

The agent reports the RDMA address, transport, link speed and endpoint
`Ready` condition every 30 seconds. Placement and new grants require both
`Ready=True` and `NVMeInventoryReady=True` for the current generation.
Readers reject a missing heartbeat, one older than 45 seconds or one more
than five seconds in the future. The manager marks expired readiness
`StaleHeartbeat`. DISTORT never substitutes a Kubernetes InternalIP or
loopback address.

On builds with P1-02, `NVMePublicationFailed` means the reporter could not
complete the API updates or reads. Check the condition message and agent
logs. For `NVMeDiscoveryDegraded`, inspect the kernel and SPDK discovery
conditions. The last complete capacity totals can remain visible during
either failure. If even node status writes fail, the old report can remain
usable until the heartbeat expires. Wait for a complete fresh report before
retrying placement.

The `Exports` column (`status.activeExports`) counts non-deleting
`NVMePartition` objects assigned to the node and marked `Exported` at the
last successful list. A partition can still count during a target outage.
Check partition and attachment readiness, inspect the target and consumer
session, and verify workload I/O independently.

### Step 2: Allocate Drives via `NVMeDeviceClaim`

To make a discovered physical device available for partitioning and pod allocation, an administrator must **claim** it. 

Copy the exact, **case-sensitive** `NVMeDevice.spec.serialNumber` into the
`NVMeDeviceClaim`. Duplicate identities block provisioning. Existing device
object names stay unchanged. Before upgrading, check older claims for case
differences. A mismatch can leave a claim inactive. The claim serial is
immutable, so review dependent volumes and plan a safe migration before
replacing any claim. A new claim has a different UID.

Create an `nvme-claim.yaml` file:

```yaml
apiVersion: storage.distort.io/v1alpha1
kind: NVMeDeviceClaim
metadata:
  name: claim-samsung-evo-1
spec:
  # The serial number uniquely identifying the physical disk
  serialNumber: "SN-distort-worker-1"
```

Apply the claim:

```bash
kubectl apply -f nvme-claim.yaml
```

The `distort-manager` matches the claim with the physical `NVMeDevice`. Once bound, the claim's status transitions to `Active: true`. You can verify this by running:

```bash
kubectl get nvmedeviceclaims
```

---

## Upgrading allocation recovery

The following steps apply to development builds through P0-11. The
published 0.5.0 image predates the changes. Use a matching build, chart
and CRDs when evaluating them in the disposable lab.

1. Pause new provisioning, attachment changes and deletion. Finish
   outstanding operations and collect the inventory below.
2. Install the updated `NVMePartition` and `NVMeDevice` CRDs from
   `config/crd/bases` or the matching chart's `crds` directory. Verify
   the installed status schemas. The partition needs `allocationPhase`,
   GPT identifiers and byte boundaries, SPDK base, store and lvol identities,
   `initializationRequired`, `initializationDurationMillis` and
   `reservationIntent`. The device needs `reservations` and
   [`spdkBindingFingerprint`](#spdk-cleanup-after-a-restart).
3. Apply the chart RBAC, including the CSI controller's permission to read
   [device claims](#draining-a-device-claim) and get `rdmastoragenodes`
   before the CSI controller upgrade. Stop old scheduler instances.
   Upgrade the manager first and verify the reservations below. Then upgrade
   provider agents and the CSI controller. Check [node compatibility](#verifying-csi-node-mounts)
   before rolling out the CSI node plugin. Use the matching target
   binary with the [initialization RPC](#isolation-on-reuse).
4. Confirm live device identities, existing allocations and attachment
   owners before resuming operations. Keep old agents stopped. A downgrade
   can lose protection against replacement allocation and stale deletes.
   Preserve the new status fields and pause changes if recovery is uncertain.

Before upgrading, inventory existing volumes and save their Kubernetes UIDs,
owner references, backend identifiers, actual sizes and independent data
checksums. Older kernel volumes normally lack the GPT GUIDs and extent
records. Plan a maintenance window for independent verification. Legacy
SPDK volumes can be verified automatically only with matching IDs, store
metadata, owner and capacity. Ambiguous volumes need operator review and
may be unable to remount or complete deletion.

For `RetryableStorageUnverified`, inspect `status.conditions` and
`status.allocationPhase`. Restore visibility of the original media and
verify the recorded identities. If setup or creation was interrupted and
there is no conclusive result, preserve the reservation and finalizer.
Do not reset the phase, remove identifiers, create replacement storage
or force-remove the finalizer. See the [recovery decision table](/internals/#64-allocation-and-recovery).

Before enabling P0-10, stop earlier provider agents. Check that the new
agent can lock files on the shared host `/dev` mount. Verify that SPDK
supports `nvmf_subsystem_get_controllers` and `nvmf_subsystem_get_qpairs`.
Wait for the new agent to confirm the partition grant UID and attachment
status before resuming publish requests. No new CRD fields are needed for P0-10.

### Provider outage and recovery

P0-11 requires current `ProvisioningReady=True` and `ClaimAuthorized=True`
conditions and a matching `RDMAStorageNode` for CSI create completion
and publish. Verify the
recorded address, `Ready=True`, `NVMeInventoryReady=True` and a heartbeat
within 45 seconds. `Unavailable` during an outage can mean the agent has
withdrawn verification or CSI cannot read the provider. Check RBAC,
conditions and target logs. Restore the original endpoint and media.
Explicit detach can still drain through the fencing finalizer.

`Exported` can remain recorded while verification is lost. No automatic
failover is available. Fence consumers independently. Before restarting
from restored metadata, follow the [recovery runbook](/recovery/).

### Kernel listener conflicts

On development builds with P1-01, reserve configfs port ID `1` for DISTORT
on each kernel provider. Use one stable RDMA address and service port
`4420` across its disks. Stop older agents before upgrading. An older
agent can still disconnect every linked subsystem during reconfiguration.

The agent configures a port only when it creates it. An existing listener
must already match the address family, transport, service port and address.
A compatible empty listener can be reused. Before adding or repairing
a link, the agent checks other linked subsystems against the node's
recorded partition identities and device paths. An unknown link, changed
address or incomplete listener can block new exports and grants.

On a conflict, keep the existing listener intact. Review
`status.conditions`, agent logs and the read-only inventory under
`/sys/kernel/config/nvmet/ports/1`. Compare each link, namespace 1 device
path and host ACL with the recorded owner. Restore API visibility if the
peer lookup failed. Retry with the original endpoint. A missing link to
a verified subsystem can then recover automatically.

An interrupted port creation may leave only some attributes configured.
Before any manual correction, quiesce all affected volumes, fence every
consumer and have the storage owner verify the entire port inventory.
Never disconnect siblings, delete an unknown link or force-remove a
finalizer to clear an error. Keep ambiguous state isolated and follow
the [recovery runbook](/recovery/).

### Verifying CSI node mounts

P0-09 requires Linux support for `openat2`, mount IDs from `statx`,
`open_tree`, `move_mount` and, for read-only volumes, `mount_setattr`.
Check that the node plugin's runtime permits these operations. The
[private mount test](/local-testing/#private-linux-mount-test) checks
the host kernel. Verify the deployed runtime separately in the lab.

Inventory PV handles before upgrading. The node plugin refuses name-only
handles and NQNs that disagree with the UID-derived identity. Resolve
legacy volumes under a maintenance plan before changing the node plugin.
Never guess a volume's identity from its name or edit a handle to bypass
the check.

If publish returns `FailedPrecondition`, check the live namespace and
compare its major and minor numbers with the staging mount in the node
plugin's mount table. Confirm the filesystem, mount root `/` and writable
stage. Restore the original device and let kubelet restage it. Creating
an empty directory cannot restore a mount. Finish unpublishing consumers
before unstaging or disconnecting the volume.

### Checking device reservations

Keep provisioning paused until every existing assigned partition has
one entry in its device's `status.reservations`. Compare the immutable
partition UID, backend and request rounded up to 4 MiB. For example, a
65 MiB request reserves 68 MiB. Check the original device and claim UIDs
against the inventory saved before the upgrade.

```bash
kubectl get nvmedevices -o yaml
kubectl get nvmepartitions -A -o yaml
```

The manager seeds compatible existing assignments. Older partitions can
lack `status.reservationIntent`. For new requests this field records the
selected device and its version at admission. Later device versions are
expected. A pending intent without an assigned node may be retried or
withdrawn. A failed or terminating assignment continues to consume space.

Each device supports up to 2,048 entries. If the inventory exceeds that
limit, ownership conflicts, or an assigned entry is missing, keep changes
paused and investigate the [placement state](/internals/#52-partition-placement-reconciler).
Never manufacture an entry, edit a digest or clear an intent to free space.
Older managers do not honor these reservations. Avoid mixed-version
scheduling and preserve the new CRDs and status during rollback.

### Isolation on reuse

Deploy the matching agent and target image. A stock SPDK target lacks the
initialization RPC and will block new lvol exports. A volume created with
earlier agents and already published keeps its contents. An older unfinished
allocation without fresh initialization intent requires operator review.
Never add that intent by hand.

For a new volume, allow time to write and read its entire rounded capacity.
`RetryableInitializationFailed` indicates an incomplete pass. Check agent
logs, the installed CRD, device health, target version and ownership.
Preserve the reservation while correcting the failure. Once the API records
completion, recovery and remounts preserve the volume. Deleting a PVC alone
does not sanitize a device for disposal.

### Upgrading conditional deletion

Pause provisioning, attachment changes and deletion during the upgrade.
Upgrade the provider agents before the CSI controller and resume only
when both components have been updated. Older controllers can still issue
unconditional deletes. Older agents cannot finalize new pending requests.
Before a downgrade, drain pending attachments and quiesce these operations
again. Conditional deletion alone uses existing fields. The combined upgrade requires both CRDs listed above.

New attachments carry the partition request fingerprint. The agent records
the attachment UID on the partition, installs the attachment fencing
finalizer and verifies both objects before granting access. Older, already
finalized attachments remain supported. The partition annotation
`storage.distort.io/granted-attachment-uid` can outlive a detach. It records
the last reservation. Check the live attachment and its `AccessReady`
condition for current access. Never edit the reservation or remove the
fencing finalizer to bypass a conflict.

A concurrent change can cause CSI to return `Aborted`. Retry against the
current owner. A legacy name-only delete requires one unambiguous partition
with matching persisted backend identity. Investigate missing identity
before cleanup. CSI unpublish has no attachment ID in its request. An
empty node ID applies to the owner observed at the first read, even if a
previous owner has already gone.

### Draining a device claim

Upgrade the Helm RBAC along with the controllers. If you manage RBAC
separately, grant the CSI controller `get` on `nvmedeviceclaims` in the
`storage.distort.io` API group across claim namespaces. It checks the
owning claim on publish, including forced takeover.

Deleting an `NVMeDeviceClaim` stops new allocations, grants and export
recovery. The provider leaves a working attachment in place until detach.
Plan to finish writes and unmount while the original target is still
available. Cleanup can start the SPDK daemon to verify storage, but it
does not restore an unavailable export during drain.

1. Stop consumers and let Kubernetes unmount and detach each volume.
   The provider verifies the attachment, allocation and target before
   releasing the attachment finalizer. A missing or replaced claim cannot
   authorize a new grant. It does not prevent verified detach.
2. Once data is safe to discard, delete the PVCs or follow your retained
   volume policy. Claim deletion alone does not delete PVCs or partitions.
3. Check all namespaces for partitions referencing the original claim UID.
   The claim reports `Bound=False` with reason `WaitingForPartitions` and
   retains device ownership until every dependent partition is gone.

On a partition with `CleanupBlocked=True`, `WaitingForDetach` means a
protected attachment still exists. Finish the consumer drain.
`RevocationUnverified` or `TeardownUnverified` means the provider could
not confirm access removal or storage cleanup. Restore the agent and
original target inventory, check the recorded identities against the
provider, and let reconciliation retry. Investigate any identity mismatch
before intervening. Never strip finalizers to free a device.

### SPDK cleanup after a restart

Install the updated `NVMeDevice` CRD before upgrading the agents. Check
that the installed status schema includes `spdkBindingFingerprint`. Once
the new agent verifies a live SPDK controller, check that the device status
contains this value before scheduling maintenance. The agent records it
during provisioning and healthy export checks. Never set it by hand.

During detach or deletion, the agent can start a stopped target and reopen
the same userspace controller. After an agent restart, this requires a
matching fingerprint for the current host boot, driver link, device and
claim if live inventory is unavailable. The agent then checks the physical
namespace and original store again. Cleanup cannot switch drivers, create
a store or volume, rebuild an export or grant access.

If cleanup stalls, inspect the partition's `CleanupBlocked` condition and
preserve the device and claim. Check the original serial, PCI address,
driver, namespace 1, store UUID, lvol UUID, alias and NQN. A reboot,
changed driver link or missing fingerprint can require independent
verification and restoration of the original SPDK inventory. A partial
creation record or a legacy alias alone requires operator review.
Never initialize a replacement store or remove a finalizer to bypass
these checks.

## Dynamic Storage Provisioning

Once hardware claims are active, developers can request volume allocations using standard Kubernetes StorageClasses and PVCs.

DISTORT rounds each requested volume upward to a 4 MiB allocation unit shared by
the kernel and SPDK backends. Device capacity already excludes a conservative
metadata reserve, so capacity accepted before a backend transition remains
allocatable afterward. A CSI request with `limitBytes` is rejected if this
rounding would exceed its limit.

### 1. Define a StorageClass

DISTORT supports multiple backends and volume carving configurations. These are specified through standard Kubernetes StorageClass parameters.

#### StorageClass Parameters

| Parameter | Type | Allowed Values | Default | Description |
|---|---|---|---|---|
| `target-backend` | String | `spdk`, `kernel` | `spdk` | The target export technology to run on the storage nodes. |
| `volume-manager` | String | `partition` | `partition` | The volume carving method to slice physical drives. Unimplemented managers such as `lvm` are rejected. |
| `spdk-core-mask` | String | Nonzero CPU mask (e.g., `0x1`, `0x3`) | `0x1` | Node-global core affinity mask for the SPDK target daemon (SPDK only). |
| `fsType` | String | `ext4`, `xfs` | `ext4` | Filesystem created on a blank exported volume.|
| `csi.storage.k8s.io/fstype` | String | `ext4`, `xfs` | `ext4` | CSI ecosystem spelling for the filesystem type. |

Use only one filesystem parameter in a StorageClass. DISTORT accepts both spellings for compatibility; if both are set, their values must agree. Filesystem values are case-insensitive.

> [!WARNING]
> **Dedicate each physical controller to one backend.** Switching between
> SPDK and kernel storage can destroy existing data. P0-08 checks pending
> reservations even before provider setup. Released 0.5.0 builds lack this
> protection. Keep different backends on separate controllers and review the
> [remaining hardware checks](/local-testing/#p0-08-backend-and-capacity-checks).

#### Example StorageClass Configurations

**Option A: SPDK User-Space Target with Logical Volumes (Sane Default)**
```yaml
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: distort-spdk-partition
provisioner: storage.distort.io
volumeBindingMode: WaitForFirstConsumer
parameters:
  target-backend: "spdk"
  volume-manager: "partition"
  spdk-core-mask: "0x1"
```

**Option B: Linux Kernel Target with Partitions**
```yaml
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: distort-kernel-partition
provisioner: storage.distort.io
volumeBindingMode: WaitForFirstConsumer
parameters:
  target-backend: "kernel"
  volume-manager: "partition"
```

**Option C: XFS Filesystem**
```yaml
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: distort-spdk-xfs
provisioner: storage.distort.io
volumeBindingMode: WaitForFirstConsumer
parameters:
  target-backend: "spdk"
  volume-manager: "partition"
  fsType: "xfs"
```

The filesystem choice applies when DISTORT first stages a blank volume. If a volume already contains a filesystem, DISTORT preserves it. Staging fails without formatting or mounting when the detected type differs from the StorageClass request, preventing accidental data loss. DISTORT does not convert existing ext4 volumes to XFS.

Custom formatting options and StorageClass `mountOptions` are not currently supported. XFS also requires XFS support in the consumer node's host kernel, cannot be shrunk, and must not be mounted read-write from multiple nodes because it is not a clustered filesystem.

Apply the chosen StorageClass:

```bash
kubectl apply -f storageclass.yaml
```

#### Single-writer access and forced takeover

DISTORT implements controller-side single-writer fencing through `ControllerPublishVolume` and `ControllerUnpublishVolume`. A durable `NVMeVolumeAttachment` authorizes one node and host NQN at a time, while the target backend defaults to closed host access. A competing node is rejected until the current owner unpublishes.

**Forced takeover is experimental.** An administrator must first fence the
previous consumer and verify that it cannot issue storage I/O. Loss of API
connectivity or a missing heartbeat is insufficient. Only then annotate the
current attachment with `storage.distort.io/force-detach-node=<current-node>`.
If ownership changes, recheck the owner and fencing evidence. A terminating
claim blocks takeover. The [F25 and F36 checks](/review-findings/#open-hardware-validation)
still require live evidence of the handoff.

Use a resource-version precondition when annotating the verified owner.
If the partition reports `CleanupBlocked` with reason `RevocationUnverified`,
preserve both finalizers and the original allocation. Inspect the recorded
NQN, host and target state. Restore visibility of the original SPDK
controller and queue inventories or kernel configfs tree. Allow the
agent to retry. Never bypass the wait by manually changing host links or
removing the attachment finalizer.

### SPDK memory and RDMA queue tuning

The chart exposes resource controls for installations with a deliberately sized hugepage budget:

| Helm value | Default | Purpose |
|---|---|---|
| `agent.spdk.iobufSmallPoolCount` | SPDK default | Number of small iobuf entries; configure together with the large pool. |
| `agent.spdk.iobufLargePoolCount` | SPDK default | Number of large iobuf entries; configure together with the small pool. |
| `agent.spdk.maxSrqDepth` | SPDK default | Maximum RDMA shared receive queue depth; lowering it reduces DMA memory at the cost of queue capacity. |
| `agent.spdk.skipHugepageSetup` | `false` | Preserve a hugepage reservation managed by the host instead of allowing SPDK setup to replace it. |

Leaving the values unset preserves upstream SPDK behavior. Size them from measured workload concurrency and the node's hugepage reservation; the small values used by the local lab are functional-test settings, not universal production recommendations. The agent validates paired iobuf settings and positive numeric values before starting SPDK.

The chart reserves two CPUs for the agent and deliberately leaves its CPU
limit unset. `nvmf_tgt` uses polling reactors, so a CFS quota can throttle the
target even when the node has otherwise-idle CPUs and can substantially reduce
IOPS. Keep the CPU request at least as large as the number of CPUs selected by
`spdk-core-mask`; if you set a CPU limit explicitly, it must also cover the
polling reactors and the agent's control-plane work.

The SPDK target is one shared node process. Consequently, every SPDK-backed
StorageClass used on the same node must request the same `spdk-core-mask`.
DISTORT rejects `0x0` and rejects a request that conflicts with the running
process instead of silently applying first-request-wins behavior.

### 2. Request a Volume via PVC

This `PersistentVolumeClaim` (PVC) uses the SPDK StorageClass from option A.
If you applied a different example, set `storageClassName` to its name.

```yaml
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: rdma-pvc
spec:
  accessModes:
    - ReadWriteOnce
  storageClassName: distort-spdk-partition
  resources:
    requests:
      storage: 500Mi
```

Apply the PVC:

```bash
kubectl apply -f pvc.yaml
```

### 3. Under the Hood Lifecycle

1. The CSI provisioner requests a volume. The CSI controller creates an
   `NVMePartition` for the requested size and backend.
2. The manager selects a healthy provider with an active device claim
   and sufficient capacity. It reserves the backend and rounded bytes.
   The agent verifies that reservation and the assigned controller.
3. The agent creates a persistent SPDK logical volume or a kernel GPT
   partition. It verifies the allocation and clears and reads back new
   storage before exporting it over NVMe-oF.
4. CSI requests an attachment for the consumer. The agent reserves the
   attachment UID on the partition, protects the attachment with a
   finalizer and authorizes the host. CSI waits for `AccessReady=True`.
5. The node plugin connects over RDMA and verifies the NQN, namespace 1
   and Linux block device. It formats a blank device, preserves a matching
   filesystem and bind-mounts the staged filesystem for the Pod.
