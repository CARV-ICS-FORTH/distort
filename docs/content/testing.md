---
title: "Testing Strategy"
description: "Run DISTORT unit, envtest, contract, race, Vagrant E2E, recovery, and known-defect regression suites."
type: "page"
---

DISTORT uses two deliberately separate test tracks:

- The **green suite** must pass on every change and contains all behavior that is currently expected to work.
- The **known-failure suite** contains executable acceptance tests for confirmed items in the [review findings](/review-findings/). These tests are quarantined until their corresponding fixes are implemented, so known defects remain reproducible without making every normal test run fail.

Do not weaken a regression assertion to match broken behavior. When a fix is complete, remove its `knownfailure.Require`, `requireFinding`, or `requireKnownE2E` guard so the test becomes part of the permanent green suite.

## Host-side suites

Run the standard unit and envtest suite:

```bash
make test
```

Run the complete host validation, including repository contracts, Helm lint/render, Hugo, and E2E compilation:

```bash
make test-suite
```

Run concurrency instrumentation separately because it is slower:

```bash
make test-race
```

The GitHub test workflow runs `make test-ci`. This adds a module tidy
check and race detection to `make test-suite`. Hardware E2E runs only
in the guarded three-node lab.

Controller envtest starts a local Kubernetes API server and etcd. CSI
conditional-delete tests also use envtest when `KUBEBUILDER_ASSETS` is set.
Other host tests use fake clients, scripted commands and temporary sysfs
or configfs layouts. They do not exercise live storage, kubelets, CSI
sidecars or Kubernetes garbage collection.

## P0 storage safety coverage

The 22 December 2026 development checkout has host coverage through P0-11.
The following commands reproduce the focused selection without a cluster.
Run `make test` first to install the pinned envtest assets.

```bash
KUBEBUILDER_ASSETS="$(bin/setup-envtest use 1.35 --bin-dir "$PWD/bin" -p path)"
export KUBEBUILDER_ASSETS
go test -count=1 -race -v -run '^TestF(26|27|28|29|30|31|32|33|34|35|36|37|42|44|50)' ./internal/agent/... ./internal/controller ./internal/csi ./internal/recovery ./cmd/distort-recovery
go test -count=1 -v ./internal/controller -run '^TestControllers$' -ginkgo.v -ginkgo.label-filter='F26 || F27 || F29 || F32 || F33 || F34 || F37 || F50'
```

Check for passes on `TestF30F31ConditionalDelete/envtest` and
`TestF36TakeoverBarrier`. Both skip without the assets. The controller selection ran 19 specs on this checkout.
F26 and F27 share one spec. A skipped case or empty selection leaves its
gate open.

| Package and procedure | Host coverage | Evidence still needed in the lab |
|---|---|---|
| [P0-01 · F29, F42](/local-testing/#p0-01-physical-safety-checks) | Competing claims, stale releases, device identity and host use | Visibility from the deployed agent and safe driver changes |
| [P0-02 · F27](/local-testing/#p0-02-allocation-recovery-checks) | Original allocation checks and interrupted recovery | `DISTORT_F27=1` extends the persistence cases on both backends. Compare filesystem UUIDs and hashes. |
| [P0-03 · F26](/local-testing/#p0-03-reuse-isolation-checks) | Allocation phases and first-use clearing | Use `DISTORT_F26=1` with the F26 label. Verify zeroes before formatting and preserved adjacent data. |
| [P0-04 · F28](/local-testing/#p0-04-exact-export-identity-checks) | Exact namespace, bdev, listener and consumer mapping | Live SPDK responses, sysfs and remount evidence |
| [P0-05 · F30, F31](/local-testing/#p0-05-conditional-deletion-checks) | Conditional deletes, reservation conflicts and replacement survival | Sidecar retries, garbage collection and preserved replacement access |
| [P0-06 · F32](/local-testing/#p0-06-claim-drain-checks) | Claim-first drain, lost replies and finalizer order across namespaces | Active writer, actual revocation, namespace deletion and agent outage |
| [P0-07 · F33](/local-testing/#p0-07-cold-spdk-cleanup-checks) | Cold restart, store verification, partial cleanup and retained capacity | Last-volume deletion, independent reload, sibling checksum, F5 and F17 |
| [P0-08 · F34, F37](/local-testing/#p0-08-backend-and-capacity-checks) | Concurrent backend and capacity decisions, lost replies, UID changes, migration and preflight checks | Manager processes during handoff, actual driver calls and verified cleanup |
| [P0-09 · F35](/local-testing/#p0-09-staging-mount-checks) | Mount identity and rollback, cancellation, concurrent RPCs and a separate private tmpfs test | Kubelet propagation, host sentinel, Pod mounts and remount after CSI restart |
| [P0-10 · F36](/local-testing/#p0-10-single-writer-takeover) | Two-client takeover barrier, restart, stale success, simulated SPDK session and kernel subsystem checks | Ordered F25 and F36 traces, rejected I/O and reconnect, verified data and final teardown |
| [P0-11 · F44, F50](/local-testing/#p0-11-recovery-checks) | Simulated provider outages, synced records, interrupted detach, offline inventory checks and envtest replacement | Operator review, real fault injection on both backends, isolated metadata restore, data verification and rollback |

## P1 reliability coverage

[P1-01 kernel port ownership](/local-testing/#p1-01-kernel-port-ownership)
uses the `TestB13` host tests for listener conflicts, concurrent creation,
unknown owners and sibling preservation. The separate [guarded B13
checks](/local-testing/#guarded-b13-checks) require live session and I/O evidence.

[P1-02 inventory publication](/local-testing/#p1-02-inventory-publication)
covers API failures, process inspection, placement and host grants. The
controller tests use an isolated API server to exercise heartbeat expiry
and concurrent reporter updates. Verification of the deployed reporter
and live sessions remains [open](/local-testing/#guarded-inventory-checks).

## Reproducing a known finding

Use the test's actual selector. The host cases above run in the normal
suite. `make test-regression FINDING=...` enables tests that explicitly
use the host known-failure guard. It does not filter ordinary Go tests by
name. F25 and F36 are separate guarded takeover cases. Use a clean,
smoke-tested lab for each [backend experiment](/local-testing/#p0-10-single-writer-takeover).
Select one command per fixture.

```bash
make test-e2e-regression FINDING=F25  # SPDK
make test-e2e-regression FINDING=F36  # kernel
```

Capture the failing assertion and its fixture before changing code.
Promote a guarded test only after its acceptance evidence is available.
For data-path changes, repeat the focused lab case and the full green suite.

## Vagrant E2E suites

Create the environment using the [Local Testing Lab](/local-testing/) guide, then run all currently supported full-stack behavior:

```bash
make test-env-all
```

That target resets only the guarded Vagrant cluster, verifies three ready nodes
and hardware discovery, and runs the green E2E suite. The suite uses separate
physical controllers for SPDK and kernel tests so backend state cannot leak
between them. CSI consumers are pinned through a hostname selector to the
opposite worker, proving a remote path while preserving the driver's currently
supported same-node graceful restart semantics:

| Purpose | Target node/device | Consumer node |
|---|---|---|
| Direct claimed SPDK partition and management scheduling | `distort-master` | n/a |
| CSI SPDK provisioning and persistence | `distort-worker-1` | `distort-worker-2` |
| CSI kernel provisioning and persistence | `distort-worker-2` | `distort-worker-1` |

Run one green scenario:

```bash
make test-e2e E2E_ARGS='-ginkgo.label-filter=F1'
make test-e2e E2E_ARGS='-ginkgo.label-filter=F4'
make test-e2e E2E_ARGS='-ginkgo.label-filter=F17'
make test-e2e E2E_ARGS='-ginkgo.focus=Persistence.*backend=kernel'
make test-e2e E2E_ARGS='-ginkgo.label-filter=green'
```

Run the RBAC and admission regressions together against the isolated lab:

```bash
make test-e2e E2E_ARGS="-ginkgo.label-filter='F18 || F20'"
```

The E2E suite refuses to run unless the active kubeconfig server is `https://192.168.56.10:6443` and all three expected Vagrant node names are present. A failed spec automatically captures nodes, workloads, DISTORT resources, events, and recent component logs.

## Review finding coverage

F1–F25 describe the earlier regression suite. A resolved finding applies
to that specific scenario. See [P0 coverage](#p0-storage-safety-coverage)
for the expanded failure cases and pending reruns on the candidate build.

| Finding | Automated coverage | Layer |
|---|---|---|
| F1 (resolved) | Available devices and mismatched claim UIDs cannot reach plugins; valid live ownership provisions; ownerless client placement is rejected | Agent unit + envtest + E2E admission/full stack |
| F2 (resolved) | Shell metacharacters in `spdk-core-mask` cannot execute; validation and the direct command vector are captured | Plugin, CSI, admission + Vagrant SPDK E2E |
| F3 (resolved) | Multiple kernel volumes receive distinct reusable partition numbers; deletion preserves surviving mappings | Plugin unit + Vagrant kernel E2E |
| F4 (resolved) | Same names in different namespaces receive distinct CSI IDs/NQNs/lvols; exact deletion is verified in both orders | CSI/agent unit + Vagrant SPDK E2E |
| F5 (resolved) | Exact SPDK base-bdev/lvstore/lvol identities are persisted and verified absent across partial cleanup and retry | Plugin/agent unit + Vagrant SPDK E2E |
| F6 (resolved) | Concurrent reservations, stale status/cache reads, update conflicts, and terminating-volume capacity retention | Envtest concurrency and conflict injection |
| F7 (resolved) | Capacity-range validation, negative legacy objects, upward rounding for kernel/SPDK, and persisted actual allocation | CSI, plugin, envtest, CRD contract + E2E admission/SPDK |
| F8 (resolved) | Command/udev failures, cancellation, insufficient space, and incorrect partition boundaries fail creation | Plugin unit |
| F9 (resolved) | CreateVolume retries compare a persisted fingerprint of capacity bounds, manager, filesystem, capability, and options | CSI unit + generated CRD schema |
| F10 (resolved) | Unsupported capabilities and mount flags are rejected. Read-only access is set before attachment. | CSI controller/node unit |
| F11 (resolved) | Validation precedes connection. Rollback preserves existing connections and sibling mounts. | CSI node failure-injection unit |
| F12 (resolved) | Existing stage/publish mounts must match the expected source | CSI node unit |
| F13 (resolved) | Missing hardware requeues and active claims follow device movement | Envtest |
| F14 (resolved) | Deleting an old claim cannot release a replacement claim's device | Envtest |
| F15 (resolved) | Exact allow/exclude semantics, mounted devices, failed mount inspection, and the explicit unsafe override | Agent fake-sysfs unit |
| F16 (resolved) | Live RDMA interface/IP/transport discovery, fresh readiness, no loopback fallback, and count of assigned partitions marked Exported | Agent/controller unit + Vagrant smoke |
| F17 (resolved) | Bounded RPC and exact export health checks; SPDK process crash restores the exported target | Plugin/agent unit + Vagrant recovery E2E |
| F18 (resolved) | Separate chart identities plus required/forbidden permission matrix | Repository contract + E2E RBAC |
| F19 (resolved) | Permanent plugin errors become terminal rather than hot-looping | Agent unit |
| F20 (resolved) | Unimplemented LVM is rejected by CSI, CRD, and admission | CSI + repository contract + E2E admission |
| F21 (resolved) | Every sample is concrete, schema-valid, and server-side dry-run tested; agent-owned examples are not applied by default | Envtest + repository contract |
| F22 (resolved) | Behavior-focused controller, CSI, agent, plugin, contract, and E2E suites | Entire suite |
| F23 (resolved) | Structured logging and bounded reconciler helpers remain lint-clean | `make lint`, required by `make test-suite` |
| F24 (resolved) | Documentation version matches the `go.mod` directive | Repository contract |
| F25 (SPDK lab rerun pending) | A single-writer volume cannot be concurrently attached read-write on two nodes; publish/unpublish and stale-owner recovery are idempotent | CSI controller + two-node E2E |

## Historical lab results

On 2026-08-19, a clean reset followed by the complete hardware suite produced 11 passing green specs, zero failures, and three explicitly quarantined skips. SPDK and kernel targets both passed cross-node provisioning, mounting, graceful same-node Pod recreation, persistence, and cleanup. The suite also covered concurrency-safe capacity scheduling, same-device kernel partition-number reuse, exact SPDK lvol teardown after the subsystem had already been removed, API capacity rejection, and upward-rounded allocation reporting.

On 2026-08-25, the consolidated host `make test-suite` gate passed 143 behavior tests, repository contracts, Helm lint/render, Hugo, E2E compilation, and lint with zero issues. Package coverage was 59.8% for the agent, 58.7% for agent plugins, 71.4% for controllers, and 67.6% for CSI. The focused F25 lab run proved initial SPDK attachment and competing-node rejection; its corrected takeover rerun remains pending because worker-1's virtual root disk developed ext4 corruption and raw read errors, making container-image extraction fail digest validation.

## Additional coverage beyond the review

The green suite also verifies:

- Built-in plugin registration and rejection of unknown plugin names.
- NVMe subsystem JSON parsing, malformed data, missing NQNs, and non-live paths.
- Kernel discovery metadata, capacity calculation, non-PCIe filtering, and mounted namespace exclusion.
- Filesystem alias resolution, blank-device formatting, filesystem preservation, and mismatch refusal.
- Controller placement selection, backend compatibility, insufficient capacity, capacity subtraction, and oversubscription clamping.
- Claim finalizer behavior and deletion when hardware is already absent.
- The reporter owns the RDMA endpoint and heartbeat. The manager expires stale or materially future readiness and preserves concurrent reports.
- CSI defaulting, backend-option filtering, stable compatible retries, identity capabilities, and mandatory request fields.
- Required chart/CRD artifacts and E2E package compilation.

## Interpreting failures

- A green-suite failure is a regression or an environment/setup failure and must be investigated immediately.
- A selected known-failure test should initially fail at its acceptance assertion. A compile error, timeout in the fixture, inability to start envtest, or wrong-cluster guard failure is a test infrastructure problem instead.
- Vagrant failures involving `/dev/vboxdrv`, virtualization permissions, image pulls, or host-only networking are environment failures. Product failures begin after the smoke test confirms all three nodes, workloads, NVMe devices, and RDMA nodes.
- Preserve logs, object state and finalizers when cleanup stalls. Resolve the cause and let reconciliation retry.
