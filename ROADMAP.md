# DISTORT Development Roadmap

## Project Vision

**DISTORT (DISaggregated STorage Over Rdma Transport)** is a high-performance, Kubernetes-native disaggregated storage engine designed to bridge physical NVMe-over-Fabrics (NVMe-oF) RDMA storage directly with containerized workloads.

By offloading the control plane to a declarative Kubernetes Custom Resource Definition (CRD) state machine while maintaining an ultra-lightweight, user-space polling data path via SPDK, DISTORT delivers bare-metal storage speeds at microseconds of latency without standard software-defined storage (SDS) middleware overhead.

## Guiding Principles

* **Zero-Over-Head Data Path:** Bypasses the traditional Linux kernel block layer using SPDK user-space polling drivers (`vfio-pci`) to maximize IOPS and eliminate context-switch or interrupt handling latencies.
* **Declarative Control Plane:** Orchestrates physical hardware operations (discovery, claims, partitions, and bindings) entirely via Kubernetes CRD controllers, aligning bare-metal disaggregated storage with standard GitOps paradigms.
* **RDMA-First Fabric:** Specifically optimized for high-speed RDMA transports (physical RoCE, InfiniBand, iWARP) and local software emulation (SoftRoCE) to ensure bare-metal performance.
* **Explicit Hardware Control:** Empowers cluster administrators with precise, secure hardware allocation controls via declarative `NVMeDeviceClaim` mappings.

## Storage safety priorities

The [P0 remediation plan](docs/reports/p0-remediation-plan.md#implementation-and-evidence)
tracks implementation and verification for each finding. P0-01 through P0-11
have local test coverage. Hardware validation remains open for all eleven.
The [Linux handoff](docs/reports/linux-validation-handoff-p0-01-to-03.md)
lists the checks that require the isolated lab.

P0-08 adds device reservations for competing managers (F34 and F37).
P0-09 verifies the live staging mount before publishing to a Pod (F35).
P0-10 checks attachment lifetimes and provider revocation before takeover.
[SPDK and kernel takeover](docs/content/local-testing.md#p0-10-single-writer-takeover)
still need live evidence. P0-11 exercises simulated provider failures and
adds an [offline inventory check](docs/content/recovery.md#offline-inventory-check).
The [recovery experiments](docs/content/local-testing.md#guarded-recovery-experiments)
still need operator review and isolated lab runs.

## Reliability and operations

The [P1 and P2 remediation plan](docs/reports/p1-p2-remediation-plan.md)
tracks twelve reliability and deployment packages and six operations
packages. P1-01 covers [shared kernel ports](docs/content/using.md#kernel-listener-conflicts).
The host regressions cover conflicts and verified sharing. Continuity of
live I/O still needs the [guarded B13 checks](docs/content/local-testing.md#guarded-b13-checks).
P1-02 gates placement and access on [complete inventory reports](docs/content/using.md#reading-node-health).
[Deployed reporter recovery](docs/content/local-testing.md#guarded-inventory-checks)
remains open. P1-03 covers orphan detection.

## Technical Features Roadmap

- [ ] **Telemetry, Observability, and Auditing:** Develop a telemetry daemon exporting real-time SPDK block metrics (IOPS, bandwidth, latency) to Prometheus, profile CPU polling utilization versus idle loops, and emit native Kubernetes Events during volume lifecycle transitions for cluster-wide diagnostics.
- [ ] **NUMA-Aware Schedulers:** Place `NVMePartition` allocations on the same NUMA socket as the active RDMA NIC, minimizing internal PCIe bus crossings and latency.
- [ ] **Quality of Service (QoS) Throttling:** Enable block-level rate-limiting of IOPS, bandwidth, and burst limits per partition using SPDK's built-in block-level throttling mechanisms.
- [ ] **Additional volume managers** — Explore LVM alongside the existing SPDK logical volume and kernel GPT implementations.
- [ ] **Exploration: Advanced CSI Capabilities:** Explore support for online volume expansion (resizing lvol and remote file systems dynamically), zero-copy volume snapshots and clones (`bdev_lvol_snapshot`), and NVMe-oF native multipathing for high-availability path failover and load balancing.
- [ ] **Exploration: Fabric Security & Multi-Tenancy:** Explore secure NVMe-oF DH-HMAC-CHAP target authentication, transparent hardware-accelerated AES-XTS block-level data encryption at rest (`bdev_crypto`), and network isolation using VLANs or namespace-level policies.
- [ ] **Exploration: Logical Volume Mirroring (High Availability):** Explore replication of `NVMePartition` block devices across different physical `RDMAStorageNode` hosts for distributed data protection and high availability.

## Get Involved!

DISTORT is an open, cloud-native project. We welcome contributions, RFCs, and discussions to shape the future of high-performance disaggregated storage in Kubernetes! Feel free to open issues or pull requests.
