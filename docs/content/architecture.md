---
title: "Architecture"
description: "In-depth review of the DISTORT layout, Custom Resource Definitions (CRDs), implementation codebase, SPDK engine, and microbenchmarks."
type: "page"
---

DISTORT allocates physical NVMe capacity to Kubernetes workloads and exports
it over NVMe-over-Fabrics (NVMe-oF) using RDMA. The provider can serve SPDK
logical volumes through a user-space target or GPT partitions through the
Linux kernel target.

The **NVMe management layer** records device ownership, allocations and
access grants in Kubernetes custom resources. The **CSI layer** translates
volume requests into these resources and connects consumers to the provider.
Once connected, application I/O travels directly between the nodes.

## High-Level Design

DISTORT consists of three main components:
1. **Manager (`distort-manager`)**: The centralized control plane component housing controllers for assigning claims to physical drives and scheduling NVMe partitions onto healthy nodes.
2. **Agent (`distort-agent`)**: A DaemonSet running on storage-providing nodes. It discovers physical NVMe controllers, manages SPDK logical volumes or kernel GPT partitions, and controls host access to NVMe-oF RDMA targets.
3. **CSI Driver (`distort-csi`)**: A standard Container Storage Interface implementation. It translates PersistentVolumeClaims into `NVMePartition` CRDs, maintains durable single-writer attachments, and coordinates client connections (`nvme connect`) and filesystem mounting on application nodes.

---

## Architectural Interaction & Flow

The following interactive sequence shows how the control plane and data path layers interact when provisioning disaggregated storage over RDMA:

```mermaid
graph TD
    %% Define Styles
    classDef csiLayer fill:#1e3a8a,stroke:#3b82f6,stroke-width:2px,color:#fff;
    classDef mgmtLayer fill:#312e81,stroke:#6366f1,stroke-width:2px,color:#fff;
    classDef crdClass fill:#374151,stroke:#9ca3af,stroke-width:2px,color:#67e8f9;
    classDef hardwareClass fill:#064e3b,stroke:#10b981,stroke-width:2px,color:#fff;

    %% Subgraphs for Logical Layers
    subgraph CSILayer ["CSI Layer (Kubernetes Bridge)"]
        csiprov["CSI Provisioner<br/>(PVC Watcher)"]
        csiattach["CSI Attacher<br/>(Single-Writer Ownership)"]
        csinode["CSI-Node Server<br/>(Volume Mounting)"]
    end

    subgraph MgmtLayer ["Management Layer (Hardware Control Plane)"]
        mgmt["Management Controller<br/>(Claims & Placement Schedulers)"]
        crd1[("NVMePartition<br/>CRD State")]
        attachment[("NVMeVolumeAttachment")]
        agent["NVMe-Node Agent<br/>(DaemonSet on Storage Nodes)"]
    end

    subgraph HW ["Physical Layer"]
        hw["Physical NVMe & RDMA NIC<br/>(SoftRoCE or Physical Fabric)"]
    end

    %% Interactions
    csiprov -->|"1. Creates Partition CRD"| crd1
    csiattach -->|"Requests access for a node"| attachment
    attachment -->|"Grant or revoke host access"| agent
    agent -->|"Reports AccessReady"| attachment
    mgmt -->|"2. Reserves device capacity and assigns node"| crd1
    crd1 -->|"3. Triggers Watch"| agent
    agent -->|"4. Slices & Exports Fabric Target"| hw
    csinode -->|"5. Connects after attachment is ready"| hw

    %% Assign styles
    class csiprov,csiattach,csinode csiLayer;
    class mgmt,agent mgmtLayer;
    class crd1,attachment crdClass;
    class hw hardwareClass;
```

---

## Custom Resource Definitions (CRDs)

At the core of DISTORT's declarative model are five Custom Resource Definitions that mirror the physical, logical, and attachment state of the storage fabric:

1. **`NVMeDevice`:** Represents a discovered physical NVMe storage controller on a worker node, including attributes like serial number, NUMA alignment, and the allocatable capacity of the explicitly managed namespace ID 1 after a small backend-metadata reserve. Placement excludes additional namespaces. Driver changes affect the entire controller, so all namespaces must be dedicated to DISTORT.
2. **`NVMeDeviceClaim`:** Allows administrators or automated provisioners to reserve specific `NVMeDevice` instances for dedicated workloads.
3. **`NVMePartition`:** Represents a logical slice of an `NVMeDevice`. It dictates the required capacity and, once scheduled, tracks the NVMe-oF network endpoint details (NQN, Portal IP, Port) required for client connections.
4. **`RDMAStorageNode`:** Records the agent's RDMA endpoint, heartbeat, inventory health and claimed capacity. The manager expires stale readiness. See [reading node health](/using/#reading-node-health).
5. **`NVMeVolumeAttachment`:** Records a requested node, host NQN and attachment lifetime. The provider reports the observed lifetime and access readiness in status.

---

## Logical Components

### 1. NVMe Management Layer

This layer is responsible for physical device discovery, disk partitioning, and target exports. It comprises:
* **NVMe-Management-Controller:** Deployed as a centralized replica, it handles administration and placement logic. It reconciles `NVMeDeviceClaim` objects, allowing cluster administrators to claim specific disks by serial number. When an `NVMePartition` is requested without a pre-assigned node, this controller selects the optimal `RDMAStorageNode` based on available free capacity. It commits the backend and rounded bytes on the device before authorizing placement. The agent checks that commitment before provisioning. See the [placement protocol](/internals/#52-partition-placement-reconciler).
* **NVMe-Node-Agent:** Deployed as a DaemonSet across storage-providing nodes. It performs continuous discovery by scanning the PCIe bus for NVMe controllers and reporting active RDMA-capable NICs. Its execution loop watches for `NVMePartition` CRDs assigned to its resident node, slicing the physical media and configuring the targets.

### 2. CSI Layer (Kubernetes Bridge)

This layer translates standard PersistentVolumeClaims (PVCs) into concrete storage allocations and subsequently mounts the volumes to application Pods.
* **CSI-Provisioner:** A controller that watches for new PVCs. Instead of communicating with a traditional centralized storage backend API, it creates an `NVMePartition` CRD specifying the required capacity and access mode. It then blocks until the management layer updates the partition's status with an RDMA endpoint (NQN and Portal IP), at which point it binds the resulting PersistentVolume (PV).
* **CSI-Attacher:** Calls `ControllerPublishVolume` and `ControllerUnpublishVolume`. DISTORT persists one `NVMeVolumeAttachment` per immutable partition UID and updates the target host ACL before reporting the attachment ready.
* **CSI-Node-Server:** A DaemonSet located on the compute nodes consuming the storage. During the volume staging phase, it executes `nvme connect` against the NVMe-oF cluster, connecting the Pod to the remote block device (e.g., `/dev/nvme1n1`). It verifies the NQN, namespace ID and device number before staging the filesystem. It then bind-mounts the staged filesystem into the Pod.

---

## Codebase Layout & Compilation

DISTORT is implemented in Go 1.25.3+, leveraging the `controller-runtime` and Kubebuilder frameworks to enforce operator paradigms. The system compiles into three distinct binaries located in the `cmd/` directory:

1. **`distort-manager`:** The control plane application housing the claims and placement schedulers.
2. **`distort-agent`:** The privileged hardware-interaction daemon.
3. **`distort-csi`:** Deployed per the Container Storage Interface spec, containing the Identity, Controller, and Node server gRPC implementations.

Building the binaries relies on a standard `Makefile` utilizing `go build`. Kubebuilder macros extract RBAC definitions and scheme topologies from Go structural comments, ensuring that API generations (`make manifests`) directly reflect the Go codebase.

---

## Target Orchestration Engine

DISTORT integrates the **Storage Performance Development Kit (SPDK)** to achieve high-performance I/O and reduce CPU overhead from kernel-space context switching. By leveraging SPDK, DISTORT completely bypasses the Linux kernel block layer:

* **User-Space NVMe Driver:** Physical NVMe drives are unbound from the kernel and bound to the `vfio-pci` or `uio_pci_generic` drivers, granting SPDK exclusive user-space access.
* **Discovery & RPC Control:** Hardware discovery and telemetry are orchestrated via SPDK's JSON-RPC interface, querying the `nvmf_tgt` process for controllers and serial numbers.
* **Logical Volumes (Lvol):** DISTORT creates persistent logical volumes in an on-disk SPDK store. The target process holds the runtime export configuration.
* **NVMe-oF Exporter:** Lightweight SPDK JSON-RPC commands dynamically create user-space NVMe-oF Subsystems and RDMA listeners on the fly.

During [cold SPDK cleanup](/using/#spdk-cleanup-after-a-restart), the agent
can reopen a verified userspace controller on the same host boot. It checks
the original namespace, store and lvol, verifies removal of the export and
backing storage, then releases the partition finalizer. Uncertain inventory
keeps the partition and its capacity reservation in place.

## Identity and ownership guarantees

Device authorization and volume identity are persisted in Kubernetes rather than inferred from mutable names:

- A claimed `NVMeDevice` records the claim namespace, name, and immutable UID. The agent checks the live claim before provisioning or granting access. During [claim drain](/using/#draining-a-device-claim), explicit detach and verified deletion can continue while new grants are blocked.
- Each new `NVMePartition` derives a backend-safe external identity from its immutable UID. CSI handles include namespace, name, and UID so same-named volumes in different namespaces cannot alias one another.
- The CSI node plugin derives the NQN from the handle and checks the live namespace and staging mount before publishing. See [mount verification](/internals/#nodepublishvolume).
- Name-only handles cannot prove node-side ownership. Controller deletion retains a separate compatibility check for unambiguous legacy objects.

Consumer-side ownership is also explicit. The chart declares `attachRequired: true`, the CSI controller implements `ControllerPublishVolume` and `ControllerUnpublishVolume`, and a durable `NVMeVolumeAttachment` authorizes exactly one node and host NQN at a time. The agent reserves the requested attachment UID on the partition before granting access. CSI deletes carry UID and resource-version preconditions to protect replacement objects. A competing node is rejected. Forced takeover requires an administrator to fence the old node and annotate the current attachment.

CSI checks current provider and inventory health before acknowledging
creation or publication. A failed check blocks new access while the
original allocation remains reserved. Existing sessions require independent
fencing. Follow the [recovery runbook](/recovery/) before restarting
controllers against restored metadata.

The provider retains the old attachment finalizer until it verifies revocation.
SPDK checks the host list, controllers and queue pairs. The kernel backend
disables the namespace and retires the old subsystem. Both verify the
replacement mapping and host before reporting readiness. Live writer exclusion
still needs [F25 and F36 hardware evidence](/review-findings/#open-hardware-validation).

Kernel exports on different devices share a node-wide listener. P1-01
requires [a compatible port and verified sibling mappings](/using/#kernel-listener-conflicts)
before adding an export. It leaves existing listener settings unchanged.

## Current capability boundary

DISTORT is under active development. The implemented path includes claimed-device authorization, namespace-safe volume identity, durable single-writer attachment ownership, transactional SPDK startup, exact SPDK and kernel target checks, ext4/XFS detection and formatting, fail-safe CSI request/path validation, and readiness-aware RDMA and NVMe inventory placement. Important remaining production work includes live validation of reservations during leadership handoff, CSI conformance, and final hardware recovery and fencing evidence.

For controller-by-controller behavior and recovery details, see [Project Internals](/internals/). For the prioritized defect ledger and release gates, see [Review Findings](/review-findings/).
