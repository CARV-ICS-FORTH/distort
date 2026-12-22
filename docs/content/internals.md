---
title: "Project Internals"
description: "Detailed guide to DISTORT's Kubernetes controllers, CSI services, agent, storage backends, state, and recovery model."
type: "page"
---

# Kubernetes, CSI, Reconciliation, and Project Internals

This document explains the concepts and code paths that make DISTORT work. It assumes familiarity with Linux, containers, storage, and basic Kubernetes objects, but it does not assume prior experience writing Kubernetes controllers or CSI drivers.

The goal is to make it possible to read the repository and understand:

- which process is responsible for each operation;
- how a PVC eventually becomes a remote NVMe block device mounted in a Pod;
- why Kubernetes controllers are written as reconciliation loops;
- how CSI and gRPC fit into Kubernetes;
- how the manager, agent, reporter, CRDs, SPDK, and CSI sidecars cooperate;
- which state is durable and which state exists only inside a running process or host;
- where the current implementation is simplified or incomplete.

## 1. Basic context

### 1.1 What DISTORT is

DISTORT is a Kubernetes storage system that exposes capacity from physical NVMe devices to workloads over NVMe over Fabrics (NVMe-oF), primarily using RDMA.

There are two sides to an allocated volume:

- The **storage/target node** owns the physical NVMe device. DISTORT creates a slice of that device and exports the slice as an NVMe-oF target.
- The **consumer/initiator node** runs the application Pod. It connects to the remote target, receives a local Linux block device such as `/dev/nvme2n1`, formats it when necessary, and mounts it for the Pod.

The I/O data path does not pass through the Kubernetes API or the DISTORT manager. Kubernetes and the DISTORT components establish and describe the connection. Once connected, application I/O travels through the Linux filesystem and NVMe initiator on the consumer node, across the network, and into the NVMe-oF target on the storage node.

With the SPDK backend, the target-side path is approximately:

```text
Application
  -> mounted filesystem on consumer node
  -> Linux block and NVMe initiator
  -> NVMe-oF/RDMA network
  -> SPDK nvmf_tgt on storage node
  -> SPDK logical volume
  -> physical NVMe device
```

### 1.2 The control plane and the data plane

It is useful to separate the system into two categories.

The **control plane** makes decisions and configures state:

- Kubernetes API objects describe requested and observed state.
- The DISTORT manager selects a physical device and storage node.
- The DISTORT agent configures the device, logical volume, and NVMe-oF export.
- The CSI driver responds to Kubernetes volume operations.

The **data plane** carries application reads and writes:

- the mounted filesystem;
- the consumer node's NVMe initiator;
- the RDMA network;
- the SPDK or kernel NVMe-oF target;
- the physical NVMe device.

This distinction matters during failures. A temporary manager outage does not necessarily stop existing I/O because the manager is not in the data path. An SPDK target process failure does stop I/O for exports served by that process because SPDK is in the data path.

### 1.3 The three DISTORT binaries

The repository builds three main programs:

| Binary | Deployment form | Main responsibility |
|---|---|---|
| `distort-manager` | Kubernetes Deployment | Cluster-wide decisions: claims, placement, capacity accounting |
| `distort-agent` | DaemonSet | Node-local discovery, physical device setup, volume creation, target export |
| `distort-csi` | Deployment and DaemonSet | CSI gRPC services used by Kubernetes sidecars and kubelet |

The manager and agent use `controller-runtime`, the standard Go framework used by many Kubernetes operators.

The same `distort-csi` binary registers the CSI Identity, Controller, and Node services. The Helm chart runs it in two different contexts:

- in the CSI controller Deployment, next to `csi-provisioner`;
- on every consumer node in the CSI node DaemonSet, next to `csi-node-driver-registrar`.

## 2. Core Kubernetes concepts used by the project

### 2.1 API objects

A Kubernetes API object is durable structured state stored through the Kubernetes API server, normally backed by etcd. Built-in examples include Pods, Nodes, PersistentVolumes, and PersistentVolumeClaims.

Every API object has:

- `metadata`, such as name, namespace, labels, resource version, and deletion timestamp;
- `spec`, normally representing desired state;
- `status`, normally representing observed state reported by controllers.

For example, an `NVMePartition` spec requests a size and target backend. Its status eventually contains the export state, NQN, portal IP, and port.

`spec` and `status` are not enforced as absolute rules by Go itself. They are an API design convention. Correct separation is important because:

- users and higher-level controllers write desired state into `spec`;
- the component observing or implementing that state writes `status`;
- status changes do not normally mean that the user changed the request.

### 2.2 CRDs and custom resources

A **CustomResourceDefinition**, or CRD, extends the Kubernetes API with a new object type. After installing the DISTORT CRDs, the API server understands resources such as:

```text
NVMeDevice
NVMeDeviceClaim
NVMePartition
NVMeVolumeAttachment
RDMAStorageNode
```

The Go types under `api/v1alpha1` define the schemas used by the code. Kubebuilder markers in comments are used to generate CRD schemas, status subresources, RBAC rules, and `kubectl get` columns.

The generated YAML under `config/crd/bases` and generated Go code such as `zz_generated.deepcopy.go` must not be edited manually. Changes begin in the owned Go type files and are propagated with:

```bash
make manifests
make generate
make sync-chart-crds
```

### 2.3 Desired state, observed state, and eventual consistency

Kubernetes is an eventually consistent system. A request does not imply that every component changes synchronously within the same API call.

For example:

1. CSI creates an `NVMePartition` with no assigned node.
2. The API server stores it.
3. The manager observes it and updates its spec with a node and physical device.
4. The appropriate node agent observes that update.
5. The agent creates and exports the volume.
6. The agent updates status to `Exported`.
7. CSI observes the status and returns the completed volume to the external provisioner.

Each step is performed by a different component and may be retried. The Kubernetes API object is the shared durable record connecting those steps.

### 2.4 Watches, informer caches, and work queues

Controllers do not normally query the API server in a tight loop.

`controller-runtime` establishes watches for selected object types. Underneath, client-go maintains an **informer cache**:

- it lists existing objects;
- it watches subsequent changes;
- it stores a local cached view;
- it emits events when objects are added, updated, or deleted.

Events enqueue a key, normally namespace plus name, into a rate-limited work queue. A controller worker takes the key and invokes `Reconcile`.

The queue stores keys, not a complete business transaction. The reconciler fetches the latest object when it starts. Multiple rapid updates may be collapsed into one reconciliation, which is expected and correct.

The cache also means reads through the manager's client may be slightly behind the API server. Code must not assume that every read immediately reflects a preceding write.

### 2.5 Reconciliation

**Reconciliation** is the repeated process of comparing desired state with observed state and taking actions that move the system closer to the desired state.

A reconciler is not meant to execute a one-time linear job such as:

```text
start -> perform step 1 -> perform step 2 -> finish forever
```

Instead, it should behave approximately like:

```text
read latest desired state
inspect current Kubernetes and external state
perform the next safe corrections
record observed status
return
```

It can be called:

- after object creation;
- after an update;
- after controller restart, when existing objects are listed again;
- after an error and rate-limited retry;
- after an explicit `RequeueAfter` interval;
- after changes to related watched objects.

This explains several important controller properties.

#### Idempotency

An operation is idempotent when repeating it produces the same final result rather than duplicating or corrupting state.

Examples from DISTORT include:

- checking for an existing SPDK lvstore before creating one;
- checking for an existing lvol before creating one;
- treating an already absent export as successfully unexported;
- checking whether a mount point is already mounted.

Idempotency is necessary because a process can successfully change external state and crash before updating Kubernetes status. On restart, the controller sees the old status and repeats the operation.

#### Requeue and retry

A reconciler returns a `ctrl.Result` and an error.

- Returning an error causes controller-runtime to retry with rate limiting/backoff.
- Returning `Requeue: true` asks for another reconciliation.
- Returning `RequeueAfter: duration` schedules another reconciliation after a delay.
- Returning an empty result and no error means no explicit retry. A future watched event can still enqueue the object.

Retries are not a substitute for idempotency. A retried non-idempotent operation can create duplicates or destroy valid state.

#### Level-triggered behavior

A robust controller reacts to current state, not only to the event that caused it to run. If an update event is missed or merged, reconciliation should still derive the correct action from the latest object and external state.

For example, the agent should care that an `NVMePartition` is assigned to its node and lacks a valid export. It should not depend on remembering the exact event that assigned it.

### 2.6 Resource versions and update conflicts

Kubernetes objects contain a `resourceVersion`. If two actors read the same object and both attempt to update it, the later update may receive a conflict because its copy is stale.

This is why controller code commonly:

- fetches the latest object before updating;
- uses `Patch` with a merge base for narrow changes;
- retries conflicts through reconciliation;
- uses the `/status` subresource when changing status.

DISTORT's agent has helper methods that re-fetch an `NVMePartition` or `NVMeDevice` before patching status. This reduces the risk of overwriting concurrent changes.

### 2.7 Owner references

An owner reference connects the lifecycle of one Kubernetes object to another. Kubernetes garbage collection can delete dependent objects when their owner is deleted.

CSI sets the partition as the controller owner of each new
`NVMeVolumeAttachment`. This lets Kubernetes collect an orphaned pending
request. Once the agent installs the fencing finalizer, deletion must
wait for verified revocation.

### 2.8 Finalizers and deletion

Deleting a Kubernetes object with a finalizer does not immediately remove it.

The API server:

1. sets `metadata.deletionTimestamp`;
2. leaves the object visible;
3. waits until controllers remove all finalizers;
4. completes deletion afterward.

The agent waits for explicit detach of a protected attachment before
removing the export. It verifies deletion of the recorded logical volume
or GPT partition before removing the partition finalizer. Claim ownership
remains until all dependent partitions have disappeared across namespaces.

If cleanup fails, the finalizer remains and reconciliation retries. This prevents Kubernetes from forgetting the object while external storage resources still exist.

A finalizer can also leave an object stuck in `Terminating` if the responsible controller is permanently unavailable or its cleanup can never succeed. Operational tooling must expose that condition clearly.

### 2.9 Controllers versus reporters

A **controller** owns a desired-state relationship. It watches resources and changes Kubernetes or external state to satisfy their specs.

A **reporter** primarily observes external reality and publishes it into Kubernetes.

The DISTORT `Reporter` is a `controller-runtime` runnable, but it is not a reconciler with a per-object work queue. It runs a ticker every 30 seconds:

1. discovers kernel-bound and SPDK-bound NVMe controllers;
2. creates or reads `NVMeDevice` objects;
3. reports capacity and device information;
4. creates or updates the local `RDMAStorageNode`.

The conceptual difference is:

- the partition agent says, “this object requests an export, so I will create one”;
- the reporter says, “this hardware exists, so I will describe it in the API.”

The current reporter is polling-based. It does not receive a hardware event directly from udev.

### 2.10 Conditions

`metav1.Condition` is the Kubernetes convention for reporting meaningful state such as `Ready`, `Degraded`, or `Available`, including:

- a boolean-like status;
- a reason code;
- a human-readable message;
- the observed generation;
- the last transition time.

DISTORT retains compact state fields such as `State`, `Active`, and
`ActiveBackend` for convenient display. Controllers also publish conditions for
claim ownership, provisioning, attachment access, RDMA readiness, hardware
availability, and per-source inventory health. New reconciliation paths should
use conditions for actionable reasons while keeping state fields backward
compatible.

## 3. CSI and gRPC

### 3.1 What CSI is

CSI, the Container Storage Interface, is a versioned gRPC contract between a container orchestrator and a storage plugin.

CSI does not specify how the storage backend must work internally. It specifies operations such as:

- create and delete a volume;
- stage and unstage a volume on a node;
- publish and unpublish a staged volume for a workload;
- report plugin identity and capabilities.

Kubernetes uses standard sidecar containers to translate Kubernetes storage workflows into CSI RPCs. The storage vendor implements the CSI server.

### 3.2 What gRPC is doing here

gRPC defines typed services and request/response messages using Protocol Buffers. The CSI specification provides generated Go interfaces such as:

```go
CreateVolume(context.Context, *csi.CreateVolumeRequest)
NodeStageVolume(context.Context, *csi.NodeStageVolumeRequest)
NodePublishVolume(context.Context, *csi.NodePublishVolumeRequest)
```

DISTORT creates a gRPC server and registers three service implementations:

- `IdentityServer`;
- `ControllerServer`;
- `NodeServer`.

The server listens on a Unix domain socket such as:

```text
/csi/csi.sock
```

Unix sockets are used because the sidecar and driver containers share a mounted directory inside the same Pod. On node Pods, the socket is also exposed under kubelet's plugin directory.

The gRPC server is not an HTTP REST service, and users do not normally invoke it directly. Kubernetes sidecars and kubelet are its clients.

### 3.3 CSI Identity service

The Identity service reports:

- plugin name: `storage.distort.io`;
- vendor version;
- whether the plugin provides a Controller service;
- basic health through `Probe`.

The kubelet and sidecars use this to identify and validate the driver.

### 3.4 CSI Controller service

The Controller service runs in the CSI controller Deployment. DISTORT implements
`CreateVolume`, `DeleteVolume`, `ValidateVolumeCapabilities`,
`ControllerPublishVolume`, and `ControllerUnpublishVolume`.

`CreateVolume`:

1. validates the CSI request;
2. reads capacity and StorageClass parameters, accepting either a required
   capacity or a limit-only range, and rounds the allocation to the shared
   1 MiB kernel/SPDK allocation unit;
3. creates an `NVMePartition`;
4. waits for its status to become `Exported`;
5. returns a CSI volume containing the NQN, portal IP, and portal port in `VolumeContext`.

The method polls the `NVMePartition` until it is exported or the CSI request
deadline is cancelled.

`CreateVolume` must be idempotent because the external provisioner may repeat it
with the same name. The code persists a request fingerprint covering capacity,
backend, volume manager, filesystem, capability, and target options. An
`AlreadyExists` retry continues only when that immutable fingerprint matches.

`ValidateVolumeCapabilities` resolves the exact namespace/name/UID-bearing
volume handle before confirming it. When supplied, volume context and creation
parameters must match the persisted partition configuration. A missing or
recreated volume returns `NotFound`.

`DeleteVolume` resolves the partition and checks for attachments. CSI
uses the observed UID and resource version as delete preconditions.
A concurrent attachment reservation changes the partition version and
forces a retry. A stale delete cannot remove a replacement partition.
The agent finalizer performs actual target and volume cleanup. CSI then waits,
within the RPC deadline, for that exact namespace/name/UID object to disappear.
A replacement object with the same name is not mistaken for the deleted
volume, and incomplete cleanup returns a retryable status instead of being
acknowledged prematurely.

### 3.5 The external provisioner sidecar

`csi-provisioner` is maintained by Kubernetes SIG Storage. It watches PVC-related state and calls the DISTORT Controller service.

The rough path is:

```text
PVC
  -> Kubernetes persistent-volume controller / external-provisioner
  -> CSI CreateVolume RPC
  -> DISTORT NVMePartition
  -> exported target
  -> CSI CreateVolume response
  -> PersistentVolume
  -> PVC bound to PV
```

The sidecar is not part of the DISTORT Go code, but it is essential. DISTORT does not itself watch PVCs directly.

### 3.6 CSI Node service

The Node service runs on every consumer node and is called by kubelet.

#### NodeStageVolume

Staging prepares the volume once at a node-level staging path:

1. derive the expected NQN from the UID in the handle and check it against `VolumeContext`;
2. execute `nvme connect -t rdma`;
3. find the Linux NVMe controller and namespace corresponding to the NQN;
4. wait for the device node to appear;
5. detect whether the block device already has a filesystem;
6. format a blank device using the requested ext4 or XFS filesystem;
7. mount it at kubelet's staging path.

#### NodePublishVolume

The node reconstructs the NQN from the canonical CSI handle on every
request, including after a restart. It resolves the live RDMA controller
and namespace 1 and compares the device number to the staging entry in
`/proc/self/mountinfo`. The stage must be a writable mount of the filesystem
root with the requested filesystem. A matching existing bind is reused only
when device, root, filesystem, inode and access mode agree.

On Linux the driver opens the source without following symlinks and
checks the mount ID and device number on the descriptor. It uses
`open_tree` to clone the mount, applies read-only access with
`mount_setattr` when requested, then attaches the clone with `move_mount`.
It verifies the live namespace and both mount records again. On failure
the driver uses the retained descriptor to detach only the new clone.
An ordinary directory cannot substitute for a missing staging mount.

#### NodeUnpublishVolume

Unpublish verifies ownership and removes one Pod mount. An absent target
is already unpublished. Stacked or foreign mounts require investigation.

#### NodeUnstageVolume

Unstage checks for other mounts of the device before removing the stage
and again before disconnecting the NQN. Remaining consumers block disconnect.

All four operations acquire the NQN and participating paths together in
the node process. The wait ends on request cancellation or after 30 seconds.
Paths must be absolute, canonical and non-root. Publication also requires
disjoint staging and target paths. See the [F35 checks](/local-testing/#p0-09-staging-mount-checks).

### 3.7 The node-driver-registrar sidecar

`csi-node-driver-registrar` connects to the CSI socket and registers the driver with kubelet through kubelet's plugin registry.

Registration tells kubelet:

- the CSI driver name;
- where kubelet can reach its Unix socket;
- that the node service is available.

The registrar does not mount volumes itself.

### 3.8 Controller-side attachment fencing

The chart creates a `CSIDriver` object with:

```yaml
attachRequired: true
```

Kubernetes therefore calls `ControllerPublishVolume` before node staging and
`ControllerUnpublishVolume` during detach. The external-attacher sidecar drives
those calls through Kubernetes `VolumeAttachment` objects.

CSI creates one pending `NVMeVolumeAttachment` per immutable partition
UID. It carries the request fingerprint, node, deterministic host NQN and
attachment ID. The agent records the attachment UID on the partition,
installs the fencing finalizer and rechecks both objects and device
ownership before granting access. Publish waits for `AccessReady=True`
on the same lifetime. A reservation annotation can outlive a detach.

A competing publish normally returns `FailedPrecondition`. A forced
takeover requires [administrator fencing](/using/#single-writer-access-and-forced-takeover)
and an annotation on the current attachment. Both unpublish and forced
revocation use UID and resource-version preconditions. If the attachment
is replaced, the old waiter finishes without deleting the new owner.
The agent serializes reconciliation for each physical serial across overlapping
agent processes using a file lock on the host's shared `/dev`. It rechecks
both object versions around target changes. CSI verifies the partition
allocation, reserved UID, attachment ID, finalizer and condition generation
and rereads the attachment before returning success.

Before create completion, publish, forced revocation for takeover and
publish acknowledgement, CSI checks export readiness and reads the
provider by name. Both node conditions must cover the current generation.
An expired heartbeat or changed portal blocks success. The agent checks
the provider before export and withdraws verification on observation
failure. It preserves the allocation while retrying. An explicit detach
uses the separate revocation path. Loss of readiness cannot fence an
existing writer or detect every failure between observations.

For SPDK the provider checks the [subsystem controller and queue inventories](https://spdk.io/doc/jsonrpc.html).
An existing target must have a closed ACL and empty session inventories
before a new grant. On retries each controller must belong to the requested
host and each queue must map to a verified controller. The kernel path
unlinks the port, removes the verified host, [disables the namespace](https://codebrowser.dev/linux/linux/drivers/nvme/target/core.c.html#623)
and removes the namespace and subsystem. It checks their disappearance.
A new grant uses a fresh subsystem even if the previous ACL was empty.
The backing GPT partition survives detach. Unexpected ACLs block replacement.

An uncertain revocation keeps the attachment finalizer. The partition
reports `CleanupBlocked` with reason `RevocationUnverified`. Live takeover
verification remains open under [F25 and F36](/local-testing/#p0-10-single-writer-takeover).

## 4. DISTORT custom resources

### 4.1 `NVMeDevice`

`NVMeDevice` represents a physical NVMe controller discovered on a node.

Important spec fields:

- node name;
- PCI address;
- hardware serial number;
- model;
- allocatable capacity of namespace ID 1 after the backend-metadata reserve;
- NUMA node.

Important status fields:

- `Available`, `Claimed` or `Unavailable`;
- the exact owning claim namespace, name, and immutable UID;
- remaining free capacity and `reservations` keyed by partition UID;
- active backend, such as `spdk` or `kernel`;
- `spdkBindingFingerprint` for same-boot cleanup after a verified userspace binding.

DISTORT currently manages namespace ID 1 under both kernel and SPDK backends.
All namespaces share the PCI driver. Reserve the entire controller even though
only the first namespace contributes capacity. The case-sensitive serial number is the stable identity used
to match claims and partitions. The Linux name, such as `nvme0`, is not stable
across boots or device changes. An `NVMeDevice` object's Kubernetes name
combines a readable, bounded node prefix with a SHA-256-derived suffix over the
node and exact
serial. This keeps arbitrary hardware serials out of `metadata.name` while
preserving the original serial in the spec.

`NVMeDevice` is cluster-scoped according to its Go markers.

### 4.2 `NVMeDeviceClaim`

An `NVMeDeviceClaim` is an administrative reservation of a physical device identified by serial number. The API rejects an empty serial and makes the serial immutable after creation.

The manager's claim reconciler:

1. finds an `NVMeDevice` with the requested serial;
2. marks the device `Claimed`;
3. writes the matched device and node into claim status.

During deletion, the claim reports `Bound=False` with reason
`WaitingForPartitions` while dependent partitions remain. The device keeps
the original claim UID. Finalization releases only that UID and marks
the device `Available` or `Unavailable` according to hardware presence.

This resource is separate from a PVC. A device claim authorizes DISTORT to allocate from a physical drive; a PVC requests a logical volume for a workload.

### 4.3 `NVMePartition`

`NVMePartition` is the central resource in the volume provisioning workflow.

Its spec contains:

- requested size;
- assigned node;
- parent device serial number;
- target backend;
- volume manager;
- backend-specific target options.

Its status contains:

- lifecycle state;
- the manager’s `reservationIntent` and placement fingerprint;
- immutable external/backend identity and opaque CSI volume handle;
- exact backend volume path;
- NQN;
- portal IP;
- portal port;
- conditions, including claim-authorization failures.

Despite the name, an `NVMePartition` is not always a DOS/GPT partition. With the SPDK backend, the default plugin mapping uses an SPDK logical volume. With the kernel backend, it uses a partitioning implementation.

### 4.4 `NVMeVolumeAttachment`

`NVMeVolumeAttachment` is the durable single-writer ownership record for an
exported partition. Its spec contains:

- the partition name and immutable UID;
- the authorized Kubernetes node ID;
- the host NQN installed in the target ACL;
- a unique attachment ID that distinguishes consecutive ownership lifetimes.

Status records the observed attachment ID and an `AccessReady` condition. A
finalizer keeps the object present through [verified target revocation](#38-controller-side-attachment-fencing).

### 4.5 `RDMAStorageNode`

`RDMAStorageNode` summarizes a storage node:

- Kubernetes node name;
- RDMA IP;
- transport;
- aggregate total and free capacity;
- number of exports.

The reporter publishes the RDMA endpoint, link speed, transport, heartbeat
and aggregate capacity of claimed devices. `status.activeExports` counts
non-deleting partitions assigned to the node whose last listed state was
`Exported`. Even an `ExportUnverified` partition can contribute to the count.
Verify the target, host access and consumer session independently.

The manager [expires stale readiness](#54-rdma-storage-node-reconciler).
Placement checks the node identity, endpoint and heartbeat at selection and
again before reserving or publishing an assignment. Both `Ready` and
`NVMeInventoryReady` must be true for the current node generation.
Placement uses capacity from claimed `NVMeDevice` objects. It also resolves the device's
claim reference and verifies the live claim UID, active state, matched device,
node, and serial before reserving capacity.

## 5. Manager internals

The manager registers four reconcilers.

### 5.1 Device claim reconciler

File: `internal/controller/nvmedeviceclaim_controller.go`

This reconciler binds administrative claims to devices by exact serial number.

The reconciler watches claims, matching devices, and dependent partitions. It
publishes a generation-aware `Bound` condition and patches status and
finalizers with conflict-safe ownership checks.

Claim ownership itself is explicit: the device status stores the claim namespace,
name and UID. Deletion waits for dependent partitions and outstanding device
reservations. The claim cannot move to another device while reservations remain.

### 5.2 Partition placement reconciler

File: `internal/controller/nvmepartition_controller.go`

This reconciler handles `NVMePartition` objects with an empty `spec.nodeName`.

The manager ranks devices by free bytes. It checks inventory and RDMA
health, exact live claim ownership, backend compatibility and rounded
capacity again before committing a decision. A request that cannot fit
is retried after five seconds.

1. An optimistic status write sets `NVMePartition.status.reservationIntent`
   to one device name, UID and resource version. Two managers attempting
   different placements for the same request compete on this write.
2. A conditional write against that exact device version appends the UID,
   backend, rounded bytes and identity digest to `NVMeDevice.status.reservations`.
   The digest binds the partition UID, node, serial, claim, device name,
   device UID and PCI address. Other admissions against that version now fail.
3. The manager rechecks ownership, readiness and the commitment. It records
   the placement fingerprint and authorization for the next generation,
   then fills in the immutable node, serial and claim fields in the spec.
4. The provider verifies the exact reservation before setup and access grants.
   An absent or contradictory record blocks provisioning.

A restart resumes from the persisted intent. An unchanged device version
allows a pending write to retry. A newer version with no entry fences the
old attempt. To withdraw a committed but unassigned request, the manager
first marks it as cancelling and clears authorization. That partition
version change prevents a delayed assignment. The manager then removes
the device entry and clears the intent. Assigned volumes remain charged
through failure and deletion.

This is a “most free bytes” scheduler. It does not currently account for:

- consumer Pod topology;
- NUMA preferences;
- access modes;
- anti-affinity or failure domains.

### 5.3 Device capacity reconciler

File: `internal/controller/nvmedevice_controller.go`

Each device can hold at most 2,048 reservations. The reconciler sums
reservations and any pre-upgrade assignments missing from the list, counting
each UID once. It rounds each request up to 4 MiB and reports the remaining
allocatable bytes, with a minimum of zero.

The controller reads the device and then lists partitions directly from
the API server. It removes missing UIDs only after partition deletion,
including finalizer cleanup. It seeds compatible pre-upgrade assignments
with matching ownership and manager authorization or existing backend
evidence. It does not reconstruct a missing commitment for a partition
with a new placement intent. A concurrent device change invalidates the
entire status write. Physical allocation verification remains with the agent.

### 5.4 RDMA storage node reconciler

File: `internal/controller/rdmastoragenode_controller.go`

The agent owns the endpoint, inventory and heartbeat. The manager rechecks
each node after half the 45-second freshness window. If `Ready=True` and the
heartbeat is missing, older than 45 seconds or more than five seconds ahead,
the manager sets `Ready=False` with reason `StaleHeartbeat`. A version
conflict forces a retry so expiry cannot overwrite a newer report. The
agent restores readiness when it reports a healthy endpoint again.
Placement, provider and CSI checks enforce freshness independently of
the manager's next reconciliation.

## 6. Agent internals

The agent runs on nodes with access to storage hardware. It is privileged and mounts host `/dev`, `/sys`, kernel modules, and huge pages. It also uses host networking, IPC, and PID namespaces.

Those privileges are necessary for the current implementation to:

- inspect PCI and NVMe sysfs entries;
- load drivers;
- change PCI driver binding;
- run SPDK with huge pages;
- create kernel or SPDK NVMe-oF targets.

They also make the agent a high-trust component. A compromise of this Pod is effectively a host compromise.

### 6.1 Hardware discovery

File: `internal/agent/nvme_discovery.go`

Discovery combines two sources.

#### Kernel-bound devices

The agent reads `/sys/class/nvme` and `/sys/class/block` to obtain:

- controller name;
- PCI address;
- model;
- serial number;
- NUMA node;
- namespace ID 1 capacity.

It excludes non-PCIe controllers so that remote NVMe-oF devices connected on the same host are not accidentally advertised as local physical storage.

It uses `lsblk` to skip controllers with mounted namespaces and supports:

- `NVME_ALLOWED_DEVICES`;
- `NVME_EXCLUDE_DEVICES`.

#### SPDK-bound devices

Once a controller is detached from the kernel and owned by a user-space driver, it is no longer represented in the same way through the kernel NVMe subsystem. The agent therefore also queries SPDK JSON-RPC. A duplicate serial or PCI address across controller records degrades inventory and excludes the ambiguous records.

SPDK discovery also requires an explicit namespace ID and selects only namespace
ID 1. This matches kernel provisioning, keeps identity and capacity stable
across driver rebinding, and avoids silently aggregating capacity the selected
volume manager cannot address. A controller without namespace ID 1 is degraded
rather than guessed.

Discovery reserves one percent of namespace ID 1 and rounds the remainder down
to the 1 MiB allocation unit before publishing capacity. This conservative
control-plane calculation covers GPT boundaries and SPDK blobstore metadata
without an extra command or RPC, ensuring that a request accepted before driver
rebinding remains allocatable afterward.

Discovery validates that every advertised device has a nonempty name and exact
serial, a normalized PCI address, and positive capacity. A failed source does
not discard safe results from the other source or valid controllers from the
same source. Instead, the reporter processes the partial inventory and marks
the source and aggregate inventory conditions degraded.

### 6.2 The reporter loop

File: `internal/agent/reporter.go`

Every 30 seconds the reporter:

- discovers devices;
- creates missing `NVMeDevice` resources;
- reads capacity for existing devices;
- creates or updates the local `RDMAStorageNode`;
- aggregates capacity from claimed devices;
- publishes per-source and aggregate inventory health.

The reporter reads directly from the API and checks resource versions when
patching existing devices and node status. `KernelNVMeDiscoveryReady` and
`SPDKNVMeDiscoveryReady` describe discovery. A stopped SPDK daemon is a
valid empty observation. Failed process inspection degrades that source.

`NVMeInventoryReady` also requires successful publication. A failed device
read, creation, spec or status patch, missing-device update or list operation
sets `NVMePublicationFailed` when node status can be written. The reporter
retains the last complete capacity totals. It retains the previous export
count if the partition list failed. If the node report itself cannot be
written, the previous heartbeat ages out.

A failed scan or device publication cannot establish absence. The reporter
can still quarantine confirmed identity collisions. A complete scan marks
missing hardware `Unavailable` and preserves claims. A successful retry
restores inventory readiness. The provider rechecks readiness before granting
access and before acknowledging the grant. An interrupted acknowledgment
does not establish that the target revoked access.

### 6.3 The partition manager

File: `internal/agent/partition_manager.go`

The `PartitionManager` is a node-local reconciler for `NVMePartition`.

Every agent watches all partitions but immediately ignores those whose `spec.nodeName` does not match its own node. For a matching partition, it:

1. Serializes work by exact controller serial and resolves the plugins. It processes an explicit detach before checking provisioning authorization. A deleting partition follows the [cleanup path](#9-deletion-sequence).
2. For a live partition, reads the partition, claim and device directly from the API, verifies placement and ownership, and persists the cleanup finalizer.
3. For provisioning, locks the PCI slot and checks for conflicting assignments. The device guard in `internal/agent/device_guard.go` verifies PCI policy, driver, serial, namespace 1 capacity and controller use.
4. Repeats preflight just before driver setup. Kernel setup requires an existing kernel binding. After a target crash, SPDK can reattach an existing userspace allocation if the same agent previously verified the device and the sysfs driver link and owner are unchanged. Reattachment requires live RPC verification before storage setup.
5. Checks the resulting binding against live sysfs or SPDK RPC inventory. An uncertain driver transition or failed postflight stops storage writes and quarantines the operation.
6. Records the backend with a resource-version check. Rechecks the device before storage setup, volume creation and export. Persists the allocation identity before exporting it.
7. Records the export endpoint and updates partition status to `Exported`.

The agent also watches attachment and claim changes. A blocked cleanup reports `CleanupBlocked=True` with a reason and a recovery action.

### 6.4 Allocation and recovery

The agent records `status.allocationPhase` separately from the partition's
serving state. A failed operation retains its last durable phase and storage
identifiers. The CRD rejects backward phase transitions. The agent checks the
API response and uses resource-version preconditions on status writes.

| Phase | Durable evidence | Behavior after restart |
|---|---|---|
| `Planned` | Fresh request, UID-derived external ID and CSI handle | Verify active ownership and inspect the shared disk or store. Prepare it only if absent and safe. |
| `Preparing` | Shared storage setup may have started | Inspect for a completed GPT or store. Never repeat a wipe, disk label or store creation on an uncertain result. |
| `Creating` | Child was absent. Its parent, name and kernel extent or SPDK store identity were recorded before creation. | Inspect for the exact result. Missing or conflicting evidence blocks another create. |
| `Verified` | Complete allocation identity and actual rounded capacity | Check fresh initialization intent, live ownership and the same allocation before writing. |
| `Initializing` | The new allocation has never been published. A pass may be incomplete. | Revalidate and repeat the entire pass if needed. No export or host grant is allowed. |
| `Initialized` | Every addressable byte read back as zero. The successful duration is durable. | Revalidate identity and advance to publication without clearing again. |
| `Publishing` | The allocation may have been exposed, even if the last export response was lost | Restore only a verified export. Never initialize or allocate replacement storage. |

Before reusing free space the agent verifies the other recorded allocations
on the device. Missing partitions can leave their reserved space looking free.
An existing shared layout allows a direct transition from `Planned` to
`Creating`. A successful inspection of fully identified legacy storage goes
directly to `Publishing`. An external name or old block path alone cannot
authorize recovery. A kernel name change is accepted only when the GPT disk
and partition GUIDs, label, inclusive extent and capacity still match.
SPDK inspection waits for metadata examination and checks the base namespace,
store name and UUID, child alias, lvol UUID, owning store and capacity.

The agent also performs read-only verification before granting host access
to a healthy export. Missing storage or incomplete inspection keeps the
allocation reserved. An interrupted create with unknown outcome retains its
cleanup finalizer for review.

#### First exposure and reuse

Fresh intent carries `initializationRequired` from `Planned` onward. A
controller serial lock and a host file lock under the shared `/dev` serialize
initialization and cleanup. The agent rechecks the live authorization during
long operations and checks identity before and after the pass. It records
`initializationDurationMillis` with `Initialized` before advancing to
`Publishing`. An interrupted write or a failed read-back leaves the allocation
reserved and inaccessible. A lost completion response triggers another pass
only if the API still reports `Initializing` and the allocation is unchanged.

* Linux opens the partition exclusively, matches its device number and size
  to sysfs and GPT, checks adjacent extents and uses direct I/O. It writes
  zeros across the partition, syncs and reads back the entire range.
* SPDK uses the `distort_lvol_initialize` RPC linked into the repository's
  `nvmf_tgt`. The agent requires an independent, thick, unclaimed lvol in
  the recorded store. The target checks the alias, UUID, module and geometry,
  claims the descriptor for writing and issues ordinary writes followed by
  a full read-back. It flushes when the bdev reports a write cache. A
  disconnect or device event stops further submissions. The lab can also
  request a read-only zero check on a bound volume before its first mount.

Both paths use bounded 1 MiB buffers. Provisioning includes a full write
and read of the rounded capacity. A large volume can delay other reconciles
while the controller is busy. The guarantee concerns bytes readable through
the new volume. Retired media, remapped sectors, backups and independent
copies require separate disposal procedures.

### 6.5 Plugin interfaces

File: `internal/agent/plugins/interface.go`

The agent separates two decisions.

A `TargetBackend` controls how a block device is exported:

- set up physical device ownership;
- export a volume;
- unexport a volume.

A `VolumeManager` controls how capacity is carved:

- inspect storage and verify an existing allocation without writing to it
- initialize a new storage layout when authorized
- create a volume
- clear and verify a new unpublished allocation
- delete the verified allocation

Current implementations include:

- SPDK target backend;
- kernel configfs target backend;
- SPDK lvol volume manager;
- `parted` volume manager.

The partition manager translates the user-facing default `volume-manager: partition` to:

- `spdk-lvol` when the target backend is SPDK;
- `parted` when the target backend is kernel.

This mapping is important because the CRD-facing name and internal registered plugin name are not always the same.

## 7. SPDK internals

### 7.1 What SPDK changes

The Linux kernel normally owns a PCIe NVMe controller through the `nvme` driver. SPDK needs direct user-space ownership, commonly through `vfio-pci` or `uio_pci_generic`.

The SPDK backend:

1. validates the requested nonzero node-global core mask;
2. verifies that an existing `nvmf_tgt` process was started with that mask, or starts it if absent;
3. waits for the JSON-RPC service and completes optional iobuf/framework initialization transactionally;
4. kills and reaps a newly started process if any initialization step fails, leaving a clean retry;
5. runs SPDK's setup script to change driver binding;
6. attaches the physical NVMe controller to SPDK;
7. creates or discovers an lvol store;
8. creates or discovers an lvol;
9. creates an NVMe-oF transport, subsystem, namespace, and listener.

Pending reservations constrain the backend even before the agent sets
`NVMeDevice.status.activeBackend`. After the last SPDK volume is removed,
the retained userspace binding continues to exclude kernel placement.

### 7.2 SPDK JSON-RPC

File: `internal/agent/plugins/spdk_rpc.go`

DISTORT invokes SPDK's `rpc.py` command for methods such as:

```text
bdev_nvme_attach_controller
bdev_lvol_get_lvstores
bdev_lvol_create_lvstore
bdev_lvol_create
nvmf_create_transport
nvmf_create_subsystem
nvmf_subsystem_add_ns
nvmf_subsystem_add_listener
```

The helper captures stdout and stderr and decodes JSON responses. Some SPDK methods return an unquoted UUID, so the helper accounts for that response format.

### 7.3 SPDK lvol stores and lvols

File: `internal/agent/plugins/vol_spdk_lvol.go`

An SPDK logical volume store manages allocation from a base block device. Logical volumes are bdevs created from that store.

DISTORT uses deterministic names:

```text
lvstore: lvs_<device-name>
lvol alias: <lvstore>/<external-ID>
```

The agent checks the recorded store and lvol UUIDs against live RPC inventory. An alias alone cannot identify the original volume after a restart.

The lvol's allocation metadata is associated with storage managed by SPDK, while NVMe-oF transports, subsystems, and listeners are runtime target configuration. A restart may therefore require rediscovering the former and rebuilding the latter.

### 7.4 NVMe-oF terminology

An **NQN**, or NVMe Qualified Name, identifies an NVMe subsystem. DISTORT generates:

```text
nqn.2026-02.io.distort:volume-<volume-name>
```

An **NVMe subsystem** is the target-side logical entity presented to initiators.

A **namespace** is a block storage unit exposed by the subsystem. DISTORT adds the lvol or partition bdev as a namespace.

A **listener** specifies how initiators reach the subsystem, including transport, address, and service port.

A **transport** configures the target's protocol implementation, here RDMA.

The **initiator** is the consumer-side host running `nvme connect`. The **target** is the storage-side SPDK or kernel service exporting the namespace.

### 7.5 Kernel backend

The kernel backend performs equivalent target configuration through Linux configfs under `/sys/kernel/config/nvmet`.

Instead of an SPDK lvol, the normal pairing uses an on-disk partition created
through `parted`. The backend loads kernel modules and reconciles the exact
subsystem, namespace device path, enabled state, RDMA listener address family,
address and service port, port link, and host policy. Kernel listeners use
`ipv4` or `ipv6` according to the selected portal address.

Only the agent that creates configfs port 1 writes its listener attributes.
An existing port must already match. Before a link change the agent checks
the destination and verifies sibling NQNs and namespace paths against a
fresh partition list for the provider. Healthy checks and explicit detach
do not need a peer list. Recovery may restore a missing verified link.
A conflicting listener requires [operator review](/using/#kernel-listener-conflicts).
Teardown checks the specific link destination before removing it.

Both backends implement the same Go interfaces, but their persistence, device ownership, cleanup behavior, and failure modes differ.

## 8. Complete provisioning sequence

The following is the current end-to-end sequence for dynamic provisioning.

```text
1. User creates PVC
2. Kubernetes external-provisioner observes it
3. external-provisioner calls DISTORT CreateVolume over gRPC
4. CSI ControllerServer creates NVMePartition
5. manager partition reconciler assigns claimed NVMeDevice and node
6. node's PartitionManager observes assignment
7. agent prepares physical controller
8. agent records intent, verifies and initializes the new allocation, then marks possible exposure
9. agent creates NVMe-oF export
10. agent writes NQN and portal into NVMePartition status
11. CSI CreateVolume returns volume metadata
12. external-provisioner creates/binds PersistentVolume
13. scheduler places a Pod using the PVC
14. external-attacher calls ControllerPublishVolume and CSI requests an attachment
15. provider verifies ownership, grants host access and reports AccessReady
16. kubelet calls NodeStageVolume
17. node CSI service connects and verifies the exact namespace and block device
18. node CSI service formats only a blank device and mounts the filesystem at the staging path
19. kubelet calls NodePublishVolume
20. node CSI service bind-mounts the staging path into the Pod target path
21. application performs I/O
```

The API-server portion and the CSI call can overlap in time: `CreateVolume` remains open while polling the `NVMePartition`. The manager and agent progress asynchronously.

## 9. Deletion sequence

The intended reverse sequence is:

```text
1. Pod stops using volume
2. kubelet calls NodeUnpublishVolume
3. DISTORT unmounts Pod target path
4. kubelet calls NodeUnstageVolume
5. DISTORT unmounts staging path and runs nvme disconnect
6. external-attacher calls ControllerUnpublishVolume for the old owner
7. provider verifies host revocation and releases the attachment finalizer
8. external-provisioner calls DeleteVolume according to PV reclaim policy
9. CSI requests conditional NVMePartition deletion
10. API server sets deletionTimestamp while the partition finalizer holds capacity
11. provider verifies removal of the export and the exact lvol or GPT partition
12. agent releases the partition finalizer and the API server removes the object
13. device capacity reconciler recalculates free capacity
14. a terminating claim can release its device after its last partition disappears
```

The exact PVC/PV deletion behavior also depends on the PersistentVolume reclaim policy managed by Kubernetes.

For SPDK, detach and partition deletion can each recover the controller
independently of provisioning. The agent checks the device's claim UID
and backend even if the claim is terminating. A same-boot fingerprint
of a previously verified userspace binding can authorize reopening after
the agent and daemon both exit. Live discovery must then confirm the
serial, PCI address, capacity and namespace before any destructive RPC.

The agent waits for metadata examination and checks the original base
bdev and store UUID. It requires a closed ACL and the exact namespace
mapping before removing an existing subsystem. It deletes only an
unclaimed lvol with matching UUID, alias, parent and capacity. Each
retry inspects the current inventory. The agent rechecks the export,
store, bdevs and physical controller before releasing the partition
finalizer. An empty inventory or a missing store keeps capacity reserved.

## 10. State and restart behavior

Understanding where state lives is essential for reasoning about recovery.

| State | Location | Survives component restart? |
|---|---|---|
| PVC, PV, CR specs and statuses | Kubernetes API/etcd | Yes |
| Controller work queue | Process memory | No, but objects are listed/watched again |
| Informer cache | Process memory | No, rebuilt from API server |
| SPDK target subsystems/listeners | `nvmf_tgt` runtime | Generally no unless explicitly restored |
| SPDK lvol allocation metadata | Storage managed by SPDK | Intended to be rediscovered |
| Linux mounts | Host mount namespace, depending on container propagation | Not represented by CSI process memory |
| NVMe initiator connection | Host kernel | Independent of CSI process memory |
| PCI driver binding | Host kernel/sysfs | Persists beyond an individual Go process |
| Reporter ticker | Agent process memory | Restarts with agent |

After a controller restart, existing API objects are listed into the cache and normally enqueue reconciliation. This allows the controller to reconstruct work from durable desired state.

That recovery is reliable only when reconciliation checks the complete external state. Checking only a Kubernetes status field can miss an SPDK or host failure. Checking only that an NQN exists can miss a subsystem with no namespace or listener.

## 11. Error handling and reliability model

### 11.1 Transient versus terminal failures

A transient failure may succeed later:

- API conflict;
- SPDK RPC socket not ready;
- udev delay;
- temporary device transition;
- target process restart.

These should normally return an error or scheduled requeue without permanently suppressing future work.

A terminal failure requires a change to the request or environment:

- invalid backend name;
- missing parent serial number;
- incompatible active backend;
- requested size outside supported constraints.

Production controllers should report both categories through conditions and events so operators know whether the system is retrying.

### 11.2 Partial success

External operations and Kubernetes status updates are not one atomic transaction.

For example:

1. SPDK creates an lvol.
2. The agent crashes before status is updated.
3. Kubernetes still shows the previous state.
4. Reconciliation repeats.

The correct response is to discover the existing lvol and continue. It is not safe to assume that an error means nothing changed.

The same concern applies to multi-step exports:

```text
create subsystem
add namespace
add listener
update Kubernetes status
```

A robust implementation validates and repairs every component, not only the subsystem name.

The [offline inventory check](/recovery/#offline-inventory-check) compares
two frozen captures before controllers restart. It has no write path or
automatic adoption mechanism.

### 11.3 Current recovery limitations

The current code has several areas that should be understood as engineering work rather than guaranteed production behavior:

- Exported partitions are checked periodically. SPDK validation verifies the
  exact namespace backing bdev and RDMA listener; kernel validation verifies and
  repairs the namespace and missing port link on a verified listener.
  Conflicting listener attributes block automatic repair.
- The managed `nvmf_tgt` process is observed and restarted during export
  reconciliation rather than by a separate long-running process supervisor.
- CSI `CreateVolume` uses context-bounded polling rather than a watch.
- CSI `DeleteVolume` waits for finalizer-driven cleanup within the caller's RPC
  deadline; a timeout is returned as retryable incomplete cleanup.
- `GetDeviceByNQN` resolves the live controller and checks sysfs for a
  unique namespace with the requested NQN and NSID 1. It compares the
  block device's major and minor numbers before filesystem probing.
  Publish rechecks the staging mount and the live namespace before and after binding.
- Formatting supports ext4 and XFS, preserves an existing matching filesystem, and rejects a mismatch. Custom format flags and StorageClass mount options remain unsupported.
- Only `SINGLE_NODE_WRITER` mounted volumes are admitted; additional access
  modes and raw block volumes are not implemented.
- Controller-side attachment fencing is implemented, but the corrected forced
  takeover path still requires final two-node hardware verification that the old
  consumer can no longer perform I/O.
- RDMA readiness, routable IPv4/IPv6 endpoint selection, partition export
  counts, degraded NVMe inventory health, and fail-closed placement are
  implemented.

These limitations do not mean the architecture is invalid. They identify places where a production reliability review should focus.

## 12. Deployment and process wiring

### 12.1 Manager Deployment

The manager is a Deployment and enables leader election. Leader election ensures that if multiple manager replicas exist, only one actively performs controller work for the shared leader-election identity.

Leader election protects cluster-wide reconcilers from duplicate active instances. It does not replace idempotency; leadership can change after a partial operation.

### 12.2 Agent DaemonSet

A DaemonSet schedules an agent Pod on each selected storage node. The Pod obtains its node name through the downward API:

```yaml
fieldRef:
  fieldPath: spec.nodeName
```

The agent uses this value to:

- name reported device resources;
- process only partitions assigned to its node;
- locate the Kubernetes Node's internal IP.

### 12.3 CSI controller Deployment

This Pod contains:

- the upstream `csi-provisioner`;
- the DISTORT CSI driver;
- a shared `emptyDir` containing the Unix socket.

The provisioner calls the DISTORT Controller service through that socket.

### 12.4 CSI node DaemonSet

This Pod contains:

- the upstream node-driver registrar;
- the privileged DISTORT CSI driver;
- host `/dev`;
- kubelet plugin and registration directories;
- the kubelet directory with bidirectional mount propagation.

Bidirectional mount propagation is required so mounts performed inside the CSI container become visible in the host/kubelet mount namespace and vice versa.

## 13. Repository map

```text
api/v1alpha1/
    Owned Go definitions for DISTORT Kubernetes APIs

cmd/distort-manager/
    Manager process entry point and controller registration

cmd/distort-agent/
    Agent process entry point, partition reconciler, reporter registration

cmd/distort-csi/
    CSI process entry point and Kubernetes client creation

internal/controller/
    Cluster-wide manager reconcilers

internal/agent/
    Hardware discovery, reporter, and node-local partition reconciliation

internal/agent/plugins/
    Target backends, volume managers, and SPDK RPC wrapper

internal/csi/
    CSI Identity, Controller, and Node gRPC implementations

deploy/charts/distort/
    Helm installation templates and default values

config/crd/bases/
    Generated CRD manifests

config/rbac/
    Generated or assembled Kubernetes permissions

config/samples/
    Example custom resources

internal/controller/*_test.go
    envtest-based controller tests

test/e2e/
    End-to-end test suite
```

## 14. How to read and modify this project safely

For a controller change, trace five things:

1. Which object is watched?
2. What desired state is read from its spec?
3. What external or related state is inspected?
4. Which actions are safe to repeat?
5. What event or requeue will cause recovery after a later failure?

For a CSI change, trace:

1. Which CSI actor calls the RPC: external provisioner or kubelet?
2. What idempotency does the CSI specification require?
3. Which request fields and volume capabilities must be validated?
4. Which operation changes control-plane state versus host mount/device state?
5. What happens if the RPC is repeated after partial success?

For an SPDK or host-operation change, trace:

1. Whether the state is durable or process-local;
2. whether command success can occur before the caller receives a response;
3. how the next reconciliation discovers partial state;
4. how device ownership is protected;
5. whether the operation honors context cancellation and has a timeout.

After editing Go code, the project instructions require:

```bash
make lint-fix
make test
```

After changing API types or Kubebuilder markers:

```bash
make manifests
make generate
make sync-chart-crds
make lint-fix
make test
```

End-to-end tests must run against the isolated Vagrant/K3s lab rather than a development or production cluster.

## 15. A concise mental model

The complete system can be summarized without hiding its separate responsibilities:

- Kubernetes stores durable desired and observed state.
- The external CSI provisioner converts PVC demand into a CSI `CreateVolume` call.
- The DISTORT CSI Controller service converts that call into an `NVMePartition`.
- The manager assigns the partition to a claimed physical device.
- The node agent reconciles that assignment into real storage and an NVMe-oF export.
- The agent records connection metadata in partition status.
- The CSI Node service uses that metadata to connect and mount the remote block device.
- The application's I/O then flows through NVMe-oF, outside the Kubernetes API and manager.
- Reconciliation, idempotency, status, retries, and finalizers allow independently running components to converge despite restarts and partial failures.

When debugging, identify which boundary has failed:

```text
PVC/PV and external provisioner
        |
CSI controller gRPC
        |
NVMePartition placement
        |
storage-node agent reconciliation
        |
SPDK/kernel target configuration
        |
network and NVMe initiator connection
        |
CSI node staging/publishing and mounts
```

That boundary-based approach is more reliable than treating “volume provisioning” as one indivisible operation, because in Kubernetes it is a distributed sequence involving multiple processes and multiple forms of state.
