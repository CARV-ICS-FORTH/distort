---
title: "Stability and Review Findings"
description: "The supported DISTORT 0.5 scope, verified release gates, known limitations, and remaining validation work."
type: "page"
---

# Stability status

DISTORT 0.5 is a stable development baseline for the feature set documented
below. It is suitable for evaluation and continued development in the isolated
test environment. It is not presented as highly available or production-ready
storage.

The normal host-side release gate covers unit tests, controller `envtest`
integration tests, race detection, static analysis, generated-artifact drift,
Helm rendering, documentation builds, and E2E compilation. Hardware and data
path tests must run only in the guarded three-node Vagrant/K3s lab.

## Supported baseline

- Explicit administrator claims for physical NVMe devices.
- Capacity-aware placement on nodes with fresh RDMA and inventory health.
- SPDK logical-volume and kernel GPT-partition data paths.
- NVMe-oF/RDMA export and initiator connection.
- CSI dynamic provisioning for mounted `ext4` and `xfs` volumes.
- `SINGLE_NODE_WRITER` attachment ownership with explicit forced takeover.
- Idempotent reconciliation, stable volume identity, and finalizer-driven
  backend cleanup.

## Release gates

| Gate | Status |
|---|---|
| Unit, envtest, contract, formatting, vet, and lint suites | Required |
| Go race detector | Required |
| Generated CRD, RBAC, and Helm CRD synchronization | Required |
| Helm lint/render and Hugo build | Required |
| Tagged E2E suite compilation | Required |
| Green Vagrant/K3s hardware suite | Required for data-path changes |
| Two-node forced takeover (F25 SPDK and F36 kernel) | Pending hardware verification |
| External CSI conformance suite | Not yet run |

Run `make test-ci` for the complete host-side gate. See [Testing
Strategy](/testing/) and [Local Testing Lab](/local-testing/) for the guarded
hardware workflow.

## Storage safety work in development

As of 22 December 2026, P0-01 through P0-11 are committed on the local
development branch and have passed the host checks.
The [coverage table](/testing/#p0-storage-safety-coverage) links the host
regressions to the outstanding hardware checks for each package. None of
these changes has full lab sign-off. The released 0.5 image predates them.

The changes verify physical ownership, preserve existing allocations,
clear new ones before use and check the exported namespace. They also
protect replacement objects from stale CSI requests, allow a terminating
claim to drain and verify the original SPDK store during cold cleanup.
The manager reserves rounded bytes and a backend before assignment.
F34 and F37 passed locally with independent clients. Process overlap
and provider behavior still need [lab verification](/local-testing/#p0-08-backend-and-capacity-checks).
F35 passed locally with simulated NVMe discovery and real Linux binds in a
private namespace. [Kubelet propagation and restart checks](/local-testing/#disposable-lab-checks-for-f35)
remain open.
Review the [upgrade procedure](/using/#upgrading-allocation-recovery)
before evaluating this code.

| Recovery and takeover | Evidence required |
|---|---|
| P0-10 · F25 and F36 | Prove that the previous writer loses I/O before the replacement gains access on both backends. |
| P0-11 · F44 and F50 | Rehearse the [recovery runbook](/recovery/) and verify acknowledged writes through provider failure and metadata restoration. |

## Reliability work after P0

The repository's `docs/reports/p1-p2-remediation-plan.md` tracks remaining
reliability and operations work. P1-01 prevents an export request from
rewriting a shared kernel listener. The [local tests](/testing/#p1-reliability-coverage)
cover refusal and recovery. [Live sibling continuity](/local-testing/#guarded-b13-checks)
remains open. Review [kernel listener conflicts](/using/#kernel-listener-conflicts)
before upgrading.

P1-02 blocks new placement and grant acknowledgment when inventory
publication fails. The [node health guide](/using/#reading-node-health)
explains heartbeat expiry and the partition count. Deployed reporter
recovery and live session checks remain [open](/local-testing/#guarded-inventory-checks).

## Open hardware validation

### F25 and F36 two-node takeover verification

The implementation maintains a durable `NVMeVolumeAttachment`, rejects a
competing writer, revokes the previous target ACL before authorizing a
replacement, and requires an administrator annotation for forced takeover.
Local F36 tests cover object lifetimes, failed revocation, surviving SPDK
sessions and kernel subsystem retirement. Both [guarded cases](/local-testing/#p0-10-single-writer-takeover)
still need independent evidence of old-writer I/O rejection and denied
reconnection before the second consumer is admitted.

Until that gate passes, treat forced takeover as an experimental recovery
operation. Fence or otherwise prove the old consumer is unable to access the
volume before requesting takeover.

## Known limitations

- Data is stored on one provider device; there is no replication, automatic
  failover, or recovery from provider-device loss.
- Only mounted filesystems and `SINGLE_NODE_WRITER` are supported. Raw block,
  multi-writer, snapshots, clones, and expansion are not implemented.
- The active path is RDMA-only and assumes namespace ID 1 on managed NVMe
  controllers.
- Capacity reservation is reconciled through Kubernetes state and has not been
  proven across every manager leadership-overlap failure mode.
- For development validation, build and pin the image from the same revision
  as the CRDs, chart and controllers. Record the deployed image digest.
- Performance and failure behavior on physical NVMe/RDMA hardware still need
  broader characterization beyond the functional Vagrant lab.

These boundaries are intentional for the 0.5 backbone. New features should be
added only with a focused regression, an update to the supported baseline, and
hardware verification when they touch the data path.
