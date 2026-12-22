---
title: "DISTORT"
description: "Cloud-native Disaggregated Storage over RDMA with DISTORT"
type: "home"
---

## Welcome to DISTORT

DISTORT provisions NVMe storage for Kubernetes workloads over RDMA.
An administrator claims a physical controller, then a workload requests
a volume through a PersistentVolumeClaim. The storage node exports an
SPDK logical volume or a Linux GPT partition. CSI connects and mounts
the volume on the consumer node.

DISTORT is under development. Review the [open safety checks](/review-findings/#storage-safety-work-in-development)
before evaluating it. The [host tests](/testing/#p0-storage-safety-coverage)
run without a cluster. Hardware validation requires the isolated lab.

### Control plane and data path

```mermaid
graph TD
    classDef k8s fill:#326ce5,stroke:#fff,stroke-width:2px,color:#fff;
    classDef engine fill:#1f2937,stroke:#3b82f6,stroke-width:2px,color:#fff;
    classDef hardware fill:#059669,stroke:#fff,stroke-width:2px,color:#fff;

    subgraph Orchestration [Kubernetes control plane]
        PVC["PVC and attachment requests"] --> CSI["CSI controller"]
        CSI --> CRD["Partitions and attachments"]
        MGMT["Manager"] --> CRD
        CRD --> AGENT["Provider agent"]
    end

    subgraph DataPath [Storage data path]
        Consumer["Consumer NVMe initiator"] <-->|NVMe over RDMA| Target["SPDK or Linux kernel target"]
        Target <--> NVMe["Physical NVMe device"]
    end

    AGENT -.->|Configures access| Target
    Node["CSI node plugin"] -.->|Connects and mounts| Consumer
    class PVC,CRD,MGMT,CSI,AGENT,Node k8s;
    class Target,Consumer engine;
    class NVMe hardware;
```

---

### Getting Started

Explore the different sections of the documentation to understand and consume DISTORT:

- **[Architecture](/architecture/)**: Read our high-level design, component roles, interactive control sequence, and implementation layout.
- **[Project Internals](/internals/)**: Follow the controller, agent, CSI, and storage data paths in detail, including recovery boundaries.
- **[Using DISTORT](/using/)**: Learn how to discover underlying storage controllers, claim hardware drives using `NVMeDeviceClaim` specs, and request StorageClasses.
- Use the [recovery runbook](/recovery/) to compare frozen metadata with observed storage before restarting controllers.
- **[Local Testing Lab](/local-testing/)**: Keep a three-node Vagrant/K3s cluster running for fast redeploys, manual storage checks, and automated E2E tests.
- **[Testing Strategy](/testing/)**: Run the green suite and the finding-keyed regression tests used to drive each review fix.
- **[Review Findings](/review-findings/)**: Track confirmed defects, resolved regressions, acceptance criteria, and production-readiness gates.
- **[Contributing](/contributing/)**: Build, generate, validate, and submit changes using the repository's supported workflows.
