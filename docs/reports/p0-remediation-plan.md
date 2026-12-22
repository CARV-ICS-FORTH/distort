# DISTORT P0 storage safety remediation plan

**Status on 22 December 2026.** P0-01 through P0-11 are committed on the local `dev` branch and have passed the host checks. No package has full hardware sign-off. The production decision remains **no-go**.

**Next steps** — Review the [recovery runbook](../content/recovery.md) with the storage and control-plane owners. Follow the [Linux validation handoff](linux-validation-handoff-p0-01-to-03.md) for the outstanding guarded lab checks across all eleven packages. Keep hardware gates open until the evidence is recorded.

**Baseline** — [Audit of 16 December 2026](audit-2026-12-16.md), revision `51402d96df4003ae0496e0d496b2f4ba867dcdfb`, version 0.5.0. The findings identify source-level gaps and risks. Reproduce the relevant behavior before claiming a runtime failure.

**Goal** — Protect existing data through allocation, recovery, ownership changes and destruction. A new volume must never expose another volume's data. An established volume must retain its original identity and contents. Inability to establish safety must stop the affected operation and leave actionable evidence.

## 1. Scope and sequencing

The ten P0 priorities in audit section 11 map to work packages below. The plan also includes every P0 scenario in audit section 8. F25 remains a guarded hardware test. F26–F37 and F42 now have host coverage. Selection varies by test layer. See the [coverage and selection guide](../content/testing.md#p0-storage-safety-coverage). The additional safety work under B10, B12, B16, B18, B24 and B28 is limited to dependencies of these P0 fixes. The [P1 and P2 plan](p1-p2-remediation-plan.md) tracks the remaining audit work.

| Order | Work package | Audit findings | Required scenarios | Depends on | Suggested owner |
|---|---|---|---|---|---|
| 1 | [P0-01 Physical device safety](#p0-01-physical-device-safety) | B04, B12, B30, D03, D05–D06 | F29, F42 | Baseline | Agent and claims |
| 2 | [P0-02 Allocation and recovery](#p0-02-allocation-and-recovery) | B02, B16, B24 | F27 | 01 | Agent and storage plugins |
| 3 | [P0-03 Reuse isolation](#p0-03-reuse-isolation) | B01, D09 | F26 | 01, 02 | Volume managers |
| 4 | [P0-04 Exact export identity](#p0-04-exact-export-identity) | B03, D02 | F28 | 02 | SPDK and CSI node |
| 5 | [P0-05 Conditional deletion](#p0-05-conditional-deletion) | B05, B06, B28 | F30, F31 | Baseline | CSI controller |
| 6 | [P0-06 Revocation during claim deletion](#p0-06-revocation-during-claim-deletion) | B07, B12 | F32 | 01, 05 | Manager and agent |
| 7 | [P0-07 Cold SPDK teardown](#p0-07-cold-spdk-teardown) | B08 | F33 | 02, 04, 06 | SPDK and agent |
| 8 | [P0-08 Backend and capacity reservations](#p0-08-backend-and-capacity-reservations) | B09, B10, B12 | F34, F37 | 01, 02 | Scheduler and claims |
| 9 | [P0-09 Staging mount integrity](#p0-09-staging-mount-integrity) | B11, B18 | F35 | 04 | CSI node |
| 10 | [P0-10 Single-writer takeover](#p0-10-single-writer-takeover) | B06, B07, D07 | F25, F36 | 04–07, 09 | CSI and both targets |
| 11 | [P0-11 Recovery acceptance](#p0-11-recovery-acceptance) | B02, B08, disaster recovery | F44, F50 | 01–10 | Integration and operations |

### Implementation and evidence

The package sections below retain the original requirements and acceptance scenarios. The table records what has been implemented and the evidence still needed. Follow each scenario link for its reproduction steps.

| Package | Revision | Local evidence | Outstanding lab evidence |
|---|---|---|---|
| P0-01 | `c8425bf` | [F29 and F42](../content/local-testing.md#p0-01-physical-safety-checks) cover claim conflicts, device identity and host use with simulated hardware. | Validate host visibility from the deployed agent, driver transitions and adjacent namespace safety. |
| P0-02 | `2670384` | [F27](../content/local-testing.md#p0-02-allocation-recovery-checks) covers interrupted creation, identity mismatch and recovery without replacement. | Recover both backends and compare filesystem UUIDs and hashes. Repeat F4, F5 and F17. |
| P0-03 | `a45b733` | [F26](../content/local-testing.md#p0-03-reuse-isolation-checks) covers initialization intent, zero verification, interruption and simulated SPDK I/O. | Verify the custom RPC, reused extents before formatting, sibling hashes and remounts on both backends. |
| P0-04 | `81e8460` | [F28](../content/local-testing.md#p0-04-exact-export-identity-checks) checks SPDK namespace and listener identity and CSI sysfs mappings with fixtures. | Capture live SPDK 26.01 responses, match consumer device numbers and confirm data after repair. |
| P0-05 | `bc78c2b` | [F30 and F31](../content/local-testing.md#p0-05-conditional-deletion-checks) exercise UID and version conflicts, replacement lifetimes and grant ordering against the API server. | Check sidecar retries, garbage collection and replacement access and data during F4 and attachment tests. |
| P0-06 | `136f5e6` | [F32](../content/local-testing.md#p0-06-claim-drain-checks) traces claim ownership and finalizers through two namespaces, simulated ACL removal and lost replies. | Verify continued I/O during drain, actual revocation, namespace deletion, agent outage and sibling checksums. |
| P0-07 | `1b2fc7c` | [F33](../content/local-testing.md#p0-07-cold-spdk-cleanup-checks) covers same-boot controller recovery, conflicting inventories, repeat deletion and capacity retention. | Delete the last volume with a stopped target, repeat after agent restart, independently reload the store, verify a sibling and rerun F5 and F17. |
| P0-08 | `02749b6` | [F34 and F37](../content/local-testing.md#p0-08-backend-and-capacity-checks) cover independent manager clients, backend conflicts, lost writes, claim changes, legacy assignments and cleanup. | Repeat with overlapping manager processes, delayed provider setup, real driver transitions and verified teardown. |
| P0-09 | `46547fa` | [F35](../content/local-testing.md#p0-09-staging-mount-checks) covers missing and replaced mounts, overlapping RPCs, cancellation and retries. A private Linux namespace exercised real writable and read-only binds on tmpfs. | Check kubelet propagation, host and Pod mount tables, the sentinel and remounts across a CSI restart on both backends. |
| P0-10 | `9c99302` | [F36](../content/local-testing.md#p0-10-single-writer-takeover) exercises CSI and finalizer ordering with envtest, agent restart, configfs retirement and simulated SPDK controllers and queues. | Run guarded F25 and F36 separately. Prove I/O rejection, failed reconnect, preserved records and cleanup on each backend. |
| P0-11 | `1d8e038` | [F44 and F50](../content/local-testing.md#p0-11-recovery-checks) cover provider outages, simulated I/O, interrupted detach, frozen inventories and envtest UID replacement. | Review the runbook, interrupt each backend during real I/O and rehearse isolated restore and rollback. |

The P0-04 release-container probe stopped with an illegal instruction before live RPC capture. Use a candidate image built from the reviewed checkout and verify CPU compatibility before running the lab suite. Host checks can proceed independently.

### Baseline and test discipline

1. On a disposable Linux checkout, record commit, architecture, tool versions, kernel, CRD versions, Helm values and image digests. Capture the full host suite and the pre-existing startup test flake separately. Establish which failures are environmental.
2. Add a minimal regression for each defect. Save the original failing assertion and the fixed result. When a hardware risk cannot be safely reproduced, use an instrumented fake and document the limitation. Do not induce data corruption to establish a baseline.
3. Exercise the success path, refusal path, partial success, cancellation, process restart, and duplicate requests. Check actual backend calls, identities and bytes alongside Kubernetes status. Use barriers to force interleavings. Sleeps alone do not make a concurrency test deterministic.
4. Use Go unit tests for branches, command traces and fake sysfs. Use envtest with independent clients against a real API server and etcd for resource versions, finalizers and competing writers. Envtest has no normal cluster controller suite by default, so drive reconcilers explicitly and verify garbage collection, sidecars and kubelet behavior in the lab.
5. Run hardware E2E **only** in the [guarded three-node Vagrant/K3s lab](../content/local-testing.md). Verify the existing endpoint and node guards, disposable device inventory and successful smoke checks. Keep boot media excluded. Never use a development or production cluster. Use controlled synthetic data and separate fixtures where destructive cases could contaminate later results.
6. For API changes, document versioning, migration, ownership and downgrade behavior. Follow the project CLI and regeneration workflow. Review generated CRDs, RBAC, DeepCopy output and Helm copies. Do not hand-edit generated files. Treat suggested fields and conditions below as design proposals.

### Common safety rules

- Persist authorization, allocation intent, physical identity and readiness as distinct facts. An external name proves neither existence nor safe initialization.
- Distinguish **present and verified**, **confirmed absent in the correct inventory**, **mismatched or ambiguous**, and **observation unavailable**. The last two must never trigger formatting, replacement, broad cleanup or a new access grant.
- Preserve the original storage identity across retries. A Linux path, alias, node name, partition name or recreated Kubernetes object is insufficient proof by itself.
- Record a generation-aware condition with a stable reason, the relevant identity and the safe next action. Bound retries on unavailable dependencies. On a conflict, re-read and re-evaluate the operation. Never retry a destructive write against whichever object now occupies a name.
- Keep existing data, finalizers and capacity reservations when cleanup cannot be verified. No routine recovery procedure should depend on forced finalizer removal.

## P0-01 Physical device safety

**Location** — [Discovery](../../internal/agent/nvme_discovery.go), [controller verification](../../internal/agent/device_guard.go), [host use](../../internal/agent/host_usage.go) and [claim binding](../../internal/controller/nvmedeviceclaim_controller.go).

**Required behavior.** Only the exact authorized, eligible physical controller can change ownership or driver. Discovery alone must have no destructive side effects.

**Implementation steps**

1. Define one serial identity policy across discovery, claim matching, object naming, locking and accounting. Preserve original hardware values. Detect collisions and duplicate serials before combining records. Do not silently rename existing device objects during migration.
2. Read current claim, device and partition directly from the API before mutation. Verify UIDs, generation, node, claim reference, placement, backend reservation and deletion state. Protect claim acquisition, movement and release with resource-version checks. Serialize local mutation per physical controller.
3. Before setup or reset, resolve the local PCI controller, driver, serial and managed namespace from the correct source. Reapply allow/exclude policy. Examine all namespaces, partitions, mounts, swap, holders and stacked devices using host-visible information. Distinguish expected existing DISTORT users from foreign users. Incomplete visibility must block destructive changes, including when a discovery-only override is configured.
4. Verify identity again after binding and before storage setup. Handle SPDK-bound hardware through trusted inventory. Do not reset a controller to discover its identity. If the driver transition is uncertain, quarantine the operation for inspection.

**Tests and acceptance**

| Test | Setup and fault | Required result |
|---|---|---|
| F29 unit | Extend [agent tests](../../internal/agent/partition_manager_test.go) with swapped PCI slot, wrong serial, same serial on two controllers, missing NSID 1, changed policy, stale claim UID and missing inventory | Zero bind, reset, wipe, partition, lvol or export calls. Reason identifies the failed check |
| F29 envtest | Pause two claim reconcilers after reading one available device. Race acquisition, then release the old UID after a new owner binds | One owner wins. Stale writes conflict. No incorrect release or simultaneous active claims after reconciliation |
| F29 unit and lab | Change the observed binding between preflight and postflight. Repeat with a valid device and an unchanged existing allocation | Mismatch blocks storage mutation. Valid provisioning works. Recovery preserves the known disk |
| F42 lab | On disposable virtual controllers, exercise a host-only mount, mounted child partition, active second namespace, swap, a stacked-device holder and inspection failure. Include an unused control device | Agent sees each disqualifier from its real Pod. No affected controller changes driver or contents. The control device remains eligible |

**Exit evidence** — Before/after PCI mapping, driver ownership, host usage, device and claim UIDs, sentinel checksums and backend call trace. Update operator guidance about exclusive controller use.

## P0-02 Allocation and recovery

**Location** — [Partition status](../../api/v1alpha1/nvmepartition_types.go), [allocation state machine](../../internal/agent/allocation.go) and [storage inspection](../../internal/agent/plugins/inspect.go).

**Required behavior.** An existing volume may recover its original storage and rebuild an export. It may never silently receive a replacement allocation.

**Implementation steps**

1. Introduce explicit read-only inspection in the plugin contract. Persist intent before physical creation, then record verified allocation identity before initialization or export. Use immutable identity checks on subsequent writes. Capture kernel disk identity, partition GUID and extent boundaries, or SPDK base namespace, store UUID, lvol UUID and capacity.
2. Separate first allocation, interrupted creation, existing storage recovery and deletion. Require active ownership for new allocations. An early ExternalID alone cannot qualify for recovery. An interrupted create with unknown outcome must be inspected before any retry.
3. If an exact existing allocation is confirmed, repair only the missing runtime export. If the backing store is missing, mismatched or unobservable, block new access, keep the old identity and report the reason. Never create a store, label a disk, allocate a new extent or overwrite identity to repair an established volume.
4. For legacy objects lacking stable identifiers, provide an inspect-only path. Adopt only with independent evidence of identity and ownership. Preserve data and require operator review when ambiguous. Prevent a new version from interpreting missing initialization metadata as permission to clear legacy data.

| Observed state | Permitted action | Forbidden action |
|---|---|---|
| Fresh authorized request, no prior attempt | Persist intent, allocate once and verify | Export before initialization |
| Create response or status write lost | Inspect durable evidence and reconcile the exact result | Blind creation or repeated destructive initialization |
| Known allocation, runtime export missing | Restore the original export after verification | Allocate, format or replace |
| Known allocation, storage missing or wrong | Record unavailable or mismatch and retain reservation | Substitute an empty volume |
| Inspection failed or store loading | Retry observation with backoff | Infer absence from incomplete inventory |

**F27 tests**

- Run the [recovery tests](../../internal/agent/allocation_test.go). Inject missing kernel partition, changed partition GUID, swapped extent, missing SPDK store, alias reused under a different UUID, capacity drift, unavailable RPC and partial inventory. Assert zero create, wipe, format or export calls on unverified storage.
- Fail after every external operation and before each status write. Restart with a fresh reconciler. Require at most one allocation, original identity retention and no duplicate initialization after data becomes visible.
- In the lab, write and sync a checksum corpus, remove only the runtime export, then recover. Verify unchanged backend identifiers, filesystem UUID and checksums. Simulate unavailable backing media separately. Restoration of original media must recover the same data. The missing-media case must never return a newly usable empty PV.

**Exit evidence** — Recovery decision table covered on both plugins, transition traces, before/after identifiers and data hashes. Re-run F4, F5 and F17.

## P0-03 Reuse isolation

**Location** — [Initialization](../../internal/agent/initialization.go), [backend checks](../../internal/agent/plugins/initialize.go), [SPDK callback](../../internal/agent/plugins/spdk/initialize.c) and [reuse tests](../../test/e2e/reuse_isolation_test.go).

**Required behavior.** A newly authorized allocation exposes no previous owner's readable contents. Existing volumes retain their data across retries, restart and remount.

**Implementation steps**

1. Define the guarantee as logical isolation of every addressable byte at first exposure. Document separate expectations for physical media disposal. Removing a partition or filesystem signature alone is insufficient.
2. Apply initialization only to a positively identified new allocation with a durable never-published state. For the kernel path, use an extent-bounded clearing mechanism with a verified read-back guarantee. Permit hardware offload only where its returned-data semantics are established. Establish the corresponding SPDK behavior with evidence.
3. Persist successful initialization before granting access. Refuse export on interruption, I/O failure or uncertainty. Resume clearing only when identity and never-published state are provable. Once exposure is possible, prohibit automatic clearing. Do not change CSI's preservation of a matching filesystem on an existing volume.
4. Keep adjacent allocations and all unmanaged namespaces outside the operation. Coordinate cancellation, delayed cleanup and reuse through the reservation model. Record initialization duration and handle slow disks without duplicate work.

**F26 tests**

- Unit-test the state machine with fake extents, offsets and adjacent guard regions. Inject short writes, I/O errors, cancellation, crash before completion, lost status response and restart after exposure. Assert exact byte bounds, no access grant on failure and no clear on recovered or legacy storage.
- Extend F3 with a known pattern and file on A, a second checksum corpus on neighboring volume B and a replacement C. Prove physical extent reuse by comparing offsets and lengths. A reused partition number alone is insufficient. Verify pre-format logical contents using a lab-only inspection fixture before any new filesystem can obscure old bytes.
- Repeat same-size and smaller allocations, same and changed filesystems, ext4 and XFS with sizes supported by the test environment. Verify the old marker is absent, C mounts successfully, B stays intact and C survives remount. Repeat the isolation guarantee for SPDK lvol reuse.
- Restart during initialization and after C has accepted writes. The first case must remain inaccessible until initialization completes. The second must preserve C's data.

**Exit evidence** — Matched extent records, before/after bytes or hashes, adjacent-volume checksums, first-exposure ordering and evidence of no reinitialization after restart.

## P0-04 Exact export identity

**Location** — [SPDK inspection](../../internal/agent/plugins/backend_spdk.go), [kernel checks](../../internal/agent/plugins/backend_kernel.go) and [initiator discovery](../../internal/csi/nvme.go).

**Implementation steps**

1. Decode namespace ID and enough bdev metadata to compare with the persisted allocation. Require exactly one namespace, NSID 1, matching stable lvol/store identity, expected NQN, intended RDMA address and service, and authorized host policy.
2. Check for ambiguous aliases, unexpected additional namespaces and wrong listeners. Re-read state after creation or repair. Separate missing runtime configuration from unobservable state and conflicting ownership. Never remove an unverified foreign subsystem during automatic repair.
3. Resolve the actual initiator namespace through Linux metadata and validate its relationship to the expected NQN and NSID before filesystem probing. Do not infer identity solely from a controller-name suffix. Preserve safe retry behavior when device discovery is delayed.

**F28 tests**

- Run the [SPDK export tests](../../internal/agent/plugins/plugins_test.go) with absent/zero NSID, expected bdev only at NSID 2, unexpected NSID 1 plus correct NSID 2, extra namespace, duplicate alias, wrong lvol UUID, missing listener, malformed response and RPC timeout. Only the single verified mapping may pass.
- Run the [CSI NVMe tests](../../internal/csi/nvme_test.go) with reordered controller numbers, multiple paths, missing namespace and wrong NQN. No probe, format or mount may run on ambiguity.
- In the isolated lab, compare target RPC inventory and consumer sysfs to the persisted UUIDs. Exercise safe export reconstruction and verify original data. Use a disposable fixture for deliberately invalid layouts. Require refusal before client access.

**Exit evidence** — Redacted RPC fixtures from the pinned SPDK version, namespace mappings, RPC traces proving no mutation on observation failure and consumer-side data checks.

## P0-05 Conditional deletion

**Location** — [CSI partition deletion](../../internal/csi/controller_server.go), [publish and unpublish](../../internal/csi/controller_attachment.go), [grant reservation](../../internal/attachment/identity.go) and [agent reconciliation](../../internal/agent/partition_manager.go).

**Implementation steps**

1. Bind deletion to the exact observed Kubernetes UID. Where permission depends on mutable state such as the force-detach annotation, include resource version and revalidate it on conflict. Cover ordinary unpublish, forced takeover, legacy deletion and agent cleanup.
2. Track the old attachment UID and attachment ID while waiting. A replacement ends the old lifetime. Re-read the new owner before any takeover decision. Never let a stale request revoke a replacement or report the new object as belonging to the caller.
3. Recheck partition lifetime, deletion timestamp and request fingerprint during creation polling, before returning success and before authorizing an attachment. Serialize conflicting publish/delete transitions using durable state. An attachment check and an independent partition delete are not atomic.
4. Apply the same identity checks to status and finalizer changes. Handle absence idempotently. Treat an old handle whose partition was replaced as already removed. Preserve safe errors for ambiguous legacy names.

**Tests and acceptance**

| Test | Deterministic interleaving | Required result |
|---|---|---|
| F30 | Pause immediately before the API delete, remove the original partition, recreate the same namespace/name with a new UID, then resume | Replacement survives unchanged. Old request completes idempotently or returns a safe retry. No cleanup against replacement |
| F30 | Replace the object during CreateVolume polling. Start publish while delete is pending | No response using another request's identity. No grant on a terminating allocation. No destructive cleanup while valid access remains |
| F31 | Pause old unpublish or forced revoke after authorization. Replace attachment A with B at the same name, then resume | B retains UID, ACL, status and finalizer. A's waiter exits without waiting for B to disappear |
| F31 | Revoke the annotation before delete, inject a resource-version conflict and repeat duplicate RPCs, including empty-node unpublish | Re-evaluation respects current authorization. No stale takeover and no duplicate ownership |

Use API interceptors to assert delete preconditions in [conditional deletion tests](../../internal/csi/conditional_delete_test.go). Repeat against envtest for actual API enforcement. Include before-read, in-gap and during-wait variants. Re-run F4 and the existing attachment tests.

**Exit evidence** — Ordered API trace showing original/replacement UIDs, conditional requests, conflicts and unchanged replacement state.

## P0-06 Revocation during claim deletion

**Location** — [Claim finalizer](../../internal/controller/nvmedeviceclaim_controller.go), [attachment drain](../../internal/agent/drain.go), [target revocation](../../internal/agent/plugins/revoke.go) and [CSI publish guard](../../internal/csi/controller_attachment.go).

**Required behavior.** A terminating claim prevents fresh allocations and grants. An existing user can still drain safely. Revocation and verified cleanup must be possible without a fresh provisioning authorization.

**Implementation steps**

1. Separate authorization to allocate, restore, grant, revoke and destroy. Handle an attachment deletion request before the active-claim check. Restrict revocation to the exact partition, attachment lifetime and verified target.
2. Maintain existing access during orderly drain according to a documented policy. Block competing grants. A deleting claim must not implicitly remove mounted data or permit a new allocation.
3. Confirm provider-side revocation before releasing the attachment finalizer. Confirm unexport and backing cleanup before releasing partition protection and capacity. Release claim ownership last, conditionally on the original UID. Keep missing or ambiguous dependencies visible.
4. Trigger reconciliation on dependent changes and retain a bounded retry for outages. Surface what a finalizer is waiting for and which recovery step is safe.

**F32 tests**

- In [agent drain fixtures](../../internal/agent/drain_test.go), use a terminating claim with live partitions and both active and deleting attachments. Verify no create or new grant. A verified detach may proceed. Reject a stale attachment or foreign NQN.
- In envtest, run the claim, partition and attachment paths in controlled orders. Include deletion of claim first, concurrent deletion, missing claim, replacement UID, multiple volumes, two namespaces and repeated reconciliation after a lost response. Verify finalizer order and ownership retention.
- In the lab, delete the claim while a Pod is writing, then orderly drain the Pod and delete the PVC. Repeat during namespace deletion and a temporary agent outage. Check the surviving volume in a multi-volume case. Require eventual cleanup after dependencies recover, without manually stripping finalizers.

**Exit evidence** — Timestamped condition and finalizer history, target ACL removal, exact backend cleanup, preserved sibling checksums and eventual device release.

## P0-07 Cold SPDK teardown

**Location** — [Cleanup controller](../../internal/agent/spdk_cleanup.go), [binding fingerprint](../../internal/agent/device_guard.go), [SPDK startup and unexport](../../internal/agent/plugins/backend_spdk.go) and [lvol verification](../../internal/agent/plugins/vol_spdk_lvol.go).

**Required behavior.** Success means the intended export and allocation are conclusively absent. An empty RPC listing from a daemon that has not loaded the required controller is inconclusive.

**Implementation steps**

1. Add cleanup-specific recovery that can restore access to the authorized controller and existing store without provisioning, creating a store or granting hosts. Apply P0-01 checks before binding. Bound startup and RPC waits.
2. Locate the exact base namespace, store UUID and lvol UUID. Verify inventory readiness before interpreting an empty result. Stop on a wrong store, reused alias, conflicting UUID or missing hardware. Distinguish a provably never-allocated request from an uncertain partial creation.
3. Revoke and confirm access removal, unexport and verify disappearance, delete only the matching lvol and re-inspect the loaded store. If an RPC succeeded but its response was lost, check state before repeating. Preserve unrelated lvols.
4. Keep finalizers and reserved bytes until verification completes. On restart after a successful delete but before finalizer release, accept verified absence without re-creating anything. Record a precise reason when manual recovery is needed.

**F33 tests**

- Extend [teardown retries](../../internal/agent/spdk_cleanup_test.go) and [lvol identity tests](../../internal/agent/plugins/cleanup_test.go) with stopped daemon, transient RPC failure, empty startup inventory, delayed store loading, missing controller, wrong store, alias collision and partial identity. Require no false success or destructive call on incomplete evidence.
- Inject failures after revocation, unexport, lvol deletion and final verification, including lost responses. Restart the reconciler after every failure. Only the exact intended object may disappear.
- In the lab, request deletion of the last SPDK volume while the daemon is stopped so another volume cannot incidentally restart it. Repeat with a sibling volume and after an agent restart. Independently reload the original store, inspect its contents and verify the sibling's checksum.

**Exit evidence** — Before/after inventory of the correct store, confirmed absence after restart, retained reservations during uncertainty and no leaked attachments or lvols. Re-run F5 and F17.

## P0-08 Backend and capacity reservations

**Location** — [Scheduler](../../internal/controller/nvmepartition_controller.go), [capacity calculation](../../internal/controller/nvmedevice_controller.go), [backend assignment](../../internal/agent/device_guard.go) and [release](../../internal/agent/partition_manager.go).

**Baseline at `1b2fc7c`.** Two independent clients read the same empty 1 GiB device. The per-process mutex allowed both 700 MiB assignments. Both mixed-backend orders also authorized both requests before agent startup.

**Implemented locally.** A [partition intent](../../api/v1alpha1/nvmepartition_types.go) selects one device revision. A conditional [device status write](../../api/v1alpha1/nvmedevice_types.go) commits the backend and rounded bytes before publication. The [capacity reconciler](../../internal/controller/nvmedevice_controller.go) includes pre-upgrade assignments and collects deleted UIDs. The [agent check](../../internal/placementauth/reservation.go) verifies the exact commitment before setup and grants. See the [upgrade procedure](../content/using.md#upgrading-allocation-recovery) for the 2,048-entry limit and migration order.

**Required invariants**

- Every authorized assignment has exactly one durable reservation keyed by immutable partition UID on one physical device.
- The sum of rounded pending, allocated and terminating reservations never exceeds allocatable capacity. An assignment cannot consume the same bytes twice.
- A device has at most one compatible backend across all unresolved reservations. Agent startup delay and overlapping manager processes cannot weaken the decision.

**Implementation steps**

1. Select one durable concurrency boundary per physical device. A possible design is a bounded reservation ledger on the device with optimistic resource-version writes. Review size limits, ownership of status fields, migration and alternatives before implementation. A process-local mutex alone cannot serialize independent controllers.
2. Include device and claim identity, partition UID, rounded bytes and backend in a reservation. Bind a partition to one candidate through a conditional transition before admitting the device reservation. Revalidate claim, capacity, readiness and all existing backend commitments. On conflict, re-read and recompute. Avoid two providers independently reserving the same partition.
3. Publish placement authorization only after a durable reservation. The agent must verify the matching commitment before setup. Make recovery idempotent across interrupted reservation, status and spec writes. Preserve immutable placement fields. Do not retry by moving an allocation whose physical creation is uncertain.
4. Reconcile stale intent explicitly. Release only after verified cleanup or affirmative evidence that provisioning never started. A timeout alone cannot release capacity. Keep the backend lock through the final terminating allocation and respect SPDK binding after the last lvol. Seed existing assignments safely before enabling enforcement.

**Tests and acceptance**

| Test | Setup | Required result |
|---|---|---|
| F34 | Hold agent startup. Submit kernel and SPDK partitions for one empty disk concurrently in both arrival orders | One backend wins. Other request remains unassigned or selects a compatible disk. No attempt to bind the losing backend |
| F34 | Repeat with active backend empty, existing commitments pending, failing, terminating or cleaning up | No incompatible admission until safe release. Same-backend capacity remains usable |
| F37 | Extend [F6](../../internal/controller/nvmepartition_controller_test.go) with two independent reconcilers and clients. Synchronize after both read 1 GiB free. Request two 700 MiB volumes | Exactly one reservation and assignment, at most 1 GiB committed throughout |
| F37 | Exercise rounding boundaries, identical request retries, replacement UIDs, competing devices, changed claim and leader loss after each write | No duplicate reservation, overcommit or grant lacking a valid reservation. Restart converges without freeing uncertain storage |
| F37 | Repeat with independent manager processes in the isolated lab during handoff and delayed cleanup | Observe every reservation transition and actual backend allocation. No interval violates either invariant |

Use envtest barriers around reads and writes, including injected conflicts against the same device. Verify intermediate states as well as final totals. Record a deterministic trace for the winning and losing requests.

**Exit evidence** — Reservation history, rounded byte sums, backend setup call history, leadership timeline and clean recovery after interruption.

## P0-09 Staging mount integrity

**Location** — [Stage, publish and bind operations](../../internal/csi/node_server.go) and [mount verification](../../internal/csi/mountinfo.go).

**Baseline at `02749b6`.** An ordinary staging directory produced one bind attempt and CSI success in the regression fixture. The fixed path returns `FailedPrecondition` before cloning a mount.

**Implemented locally.** [Operation locking](../../internal/csi/node_operations.go) covers the volume NQN and all participating paths. [Publish verification](../../internal/csi/publish.go) resolves the live namespace from the immutable handle and rechecks both mounts after attachment. The [Linux bind implementation](../../internal/csi/bind_linux.go) sets read-only access on a detached clone and retains its descriptor for rollback. [Cleanup](../../internal/csi/node_cleanup.go) checks the device and remaining consumers before disconnecting. No new CRDs or RBAC are required.

**Required behavior.** Publishing is allowed only from the verified staging mount of this volume. An ordinary directory, another volume's staging mount or a stale path cannot satisfy the request.

**Implementation steps**

1. Serialize conflicting stage, publish, unpublish and unstage operations per volume and protect shared target paths. Define lock order and bounded cancellation. Keep cleanup scoped to resources acquired by the current call.
2. Derive or resolve the expected volume identity and live namespace. Check the staging mount record, device major/minor, filesystem, mount root and access mode. Use a recoverable mapping across CSI restart. Refuse ambiguous legacy identities.
3. Revalidate after binding, including read-only requests. Detect source replacement between verification and bind. On failure roll back only the new bind, preserving legitimate existing mounts and connections. Return a clear precondition error for a missing or wrong source.
4. Confirm idempotent retries when the correct mount already exists. Never allow a missing source mount to redirect application writes into the kubelet directory.

**F35 tests**

- Extend [mountinfo](../../internal/csi/mountinfo_test.go) and [node request tests](../../internal/csi/node_request_test.go). Include an existing empty directory, unrelated filesystem, wrong volume with matching filesystem, mismatched device, unreadable mountinfo, wrong mount root and stale bind. Assert no bind command on failed validation.
- Inject loss or replacement of the staging mount between check and bind. Race publish with unstage, cancel during remount, and repeat correct read-only and writable publishes. Require no leaked bind, unexpected disconnect or disruption of a sibling mount.
- In the guarded Linux lab, remove a disposable staging mount while leaving its directory, issue publish, inspect both host and Pod mount tables and check a host-directory sentinel. Require refusal and zero host fallback writes. Restage and confirm persistence across CSI restart.

**Exit evidence** — Expected and actual mount records, node RPC results, unchanged host sentinel and successful normal remount. Re-run F10–F12.

## P0-10 Single-writer takeover

**Location** — [Controller attachment](../../internal/csi/controller_attachment.go), [agent access reconciliation](../../internal/agent/partition_manager.go), [SPDK ACLs](../../internal/agent/plugins/backend_spdk.go), [kernel ACLs](../../internal/agent/plugins/backend_kernel.go), [guarded F25 and F36](../../test/e2e/regression_e2e_test.go), [ordered takeover probe](../../test/e2e/takeover_test.go).

**Local result.** The original implementation granted access through unrestricted kernel policy and called SPDK add-host while an old controller or queue remained. The new F36 tests reject both transitions. A simulated lost response and surviving session keep the old finalizer. A separate two-client API test verifies that the waiting CSI request cannot replace the old UID until release. The compiled lab probe uses an additional test finalizer to prevent B from acquiring access before independent observations complete. The [handoff](linux-validation-handoff-p0-01-to-03.md#p0-10-at-9c99302) distinguishes this experiment from operator fencing.

**Required behavior.** The current owner retains exclusive write access until verified revocation. A replacement must remain blocked whenever fencing is uncertain. Preserve the documented requirement for an administrator to fence the old node before approving forced takeover. A lost heartbeat or unreachable API is insufficient.

**Implementation steps**

1. Pin all observations, status updates, revocation and grants to one partition and attachment lifetime. Validate the force-detach approval against the current owner. Protect updates against replacement and ignore stale success conditions.
2. Revoke old target access and verify that prior sessions cannot continue or reconnect. Inspect provider state before granting a new host. On failure, hold the old finalizer and block takeover. Do not treat ACL edits alone as proof that an established session ended.
3. Authorize the new host, verify the exact ACL and backend mapping, then publish readiness for the new attachment ID. Recheck after provider or agent restart. Ensure rollback, duplicate RPCs and delayed unpublish cannot undo the new owner's access.
4. Keep operator fencing and the controlled backend-revocation experiment separate. Any test intentionally keeping an old writer active belongs only in the isolated fault-injection lab. Prevent simultaneous writable filesystem mounts in the test harness. An inability to observe revocation must fail the test before permitting a second writer.

**F25 SPDK and F36 kernel validation**

| Step | Stimulus | Evidence and pass condition |
|---|---|---|
| 1 | Attach A, write uniquely numbered records and sync them | A has the only authorized host identity. Record acknowledged data and initial attachment UID/ID |
| 2 | Request B concurrently, repeat A and provide an invalid or stale approval | A stays usable and B is denied. No alternative host or session appears |
| 3 | Delay or fail revocation, including lost RPC replies and agent restart | B never reaches ready. Record the pending state and verify no new grant |
| 4 | Complete the controlled revocation and test old-session access and reconnect | Confirm old access is denied before granting B. Correlate provider-side session events, ACL state, controller events and independently observed I/O |
| 5 | Authorize B and mount only after the handoff is proven | B has a different attachment lifetime, reads the acknowledged data and persists new records |
| 6 | Deliver delayed A unpublish, duplicate B publish and another restart | B remains the sole writer and the original media identity is unchanged. Normal detach cleans all access |

Instrument the provider and both consumers on a common ordered timeline. Use barriers around revoke and grant, monotonic sequence IDs, bounded I/O and an independent observer. Distinguish a rejected write from a hung process, cached read, dead Pod or failed test probe. A timeout with no positive fencing evidence is inconclusive. Checking a failure marker and then reading an already-ready replacement is insufficient to establish order.

**Exit evidence** — Ordered revocation and grant trace for each backend, acknowledged record checksums, old-host reconnect denial, provider inventory and clean final teardown. Keep F25 and F36 guarded until their respective hardware runs pass. Follow the [testing policy](../content/testing.md) when promoting either case into the normal suite.

## P0-11 Recovery acceptance

**Location** — [Provider checks](../../internal/rdmahealth/readiness.go), [CSI outage tests](../../internal/csi/provider_test.go), [agent recovery tests](../../internal/agent/recovery_test.go), [offline command](../../cmd/distort-recovery/main.go), [inventory comparison](../../internal/recovery/review.go), [envtest restore scenario](../../internal/controller/nvmepartition_controller_test.go) and [local results](linux-validation-handoff-p0-01-to-03.md#p0-11-recovery).

**Local implementation** — CSI verifies provider health and export readiness before returning a volume or publishing access. The agent withdraws stale verification on observation failure. Two simulated volumes per backend exercise recovery and interrupted detach. The [offline checker](../content/recovery.md#offline-inventory-check) compares frozen inventories without changing storage or Kubernetes. A clean comparison still requires manual review.

**Open evidence** — The [guarded experiments](../content/local-testing.md#guarded-recovery-experiments) require the isolated lab. Host tests cannot prove write durability, actual session fencing or control-plane restoration.

### F44 — Provider failure during verified I/O

1. On each backend, provision two volumes on a disposable provider and use a remote consumer. Write sequence-numbered, checksummed records and independently log successful sync acknowledgments. Record partition UID, physical identity, filesystem UUID, endpoint and attachment lifetime.
2. Separately interrupt the target process, agent, provider VM and storage link. Exercise interruption during normal I/O, export restoration and cleanup. Bound each observation and collect failure diagnostics before resetting fixtures.
3. Verify that loss of visibility cannot cause replacement creation, formatting, new ownership, false cleanup or capacity release. Track which operations fail, block or retry. This test assumes no automatic high availability.
4. Restore the original provider and verify every acknowledged record against the independent log. Unacknowledged writes may have an uncertain outcome. Check both volumes, filesystem integrity, ownership, export identity and reservation totals. Record recovery time and manual interventions.

**Pass condition** — No acknowledged data loss, cross-volume access, unexpected identity changes, overlapping writers or false success. If the original storage is unavailable, the system must accurately report that condition and deny unsafe access.

### F50 — Kubernetes metadata restoration

1. Design and review an operator runbook before running the experiment. Freeze provisioning, grants and destructive reconciliation. Fence consumers. Capture a consistent inventory of claim, device, partition, PV, attachment and reservation identities plus backend UUIDs, extents and checksums outside the cluster being restored.
2. In an isolated disposable fixture, exercise a consistent restore and a stale restore. Include an allocation created after the backup, a volume deleted after the backup, a recreated object with the same name and a changed UID, and a missing store. Start with fake inventories and envtest. Use the guarded lab for actual Kubernetes and media recovery.
3. Compare restored state to read-only physical inventory before enabling writers. Quarantine unmatched media, stale claims, orphaned stores and conflicting reservations. Require explicit evidence and review for adoption. Never infer ownership from a name alone or run broad cleanup against a restored snapshot.
4. Re-enable verified volumes in controlled order. Re-establish ownership, validate data and then reconcile capacity. Repeat the procedure to establish idempotency. Validate the rollback procedure with controllers still quiesced if reconciliation cannot proceed.

**Pass condition** — Consistent restores recover the original data. Stale restores identify every discrepancy before mutation. No automatic creation, formatting, deletion or export of ambiguous media occurs. Preserve the reconciliation inventory, decisions, checksums and unresolved items.

## 2. Validation and release procedure

Use these commands for release verification. See the [handoff](linux-validation-handoff-p0-01-to-03.md) for recorded results. Use a disposable Linux checkout with the dependencies in the [audit](audit-2026-12-16.md#10-linux-validation-requirements). Record all results against the implementation commit.

### Host validation

```sh
make test-ci
go tool cover -func=cover.out
```

The CI target includes the race suite and compiles the tagged E2E package. Use the [focused host commands](../content/testing.md#p0-storage-safety-coverage) for the new F-series regressions. An extra race run is useful after timing-sensitive changes. Run focused unit and envtest cases repeatedly with independent clients. Measure coverage of new refusal, retry and recovery paths. An empty selection or skipped acceptance case cannot count as a pass.

### Guarded lab validation

Only after confirming a disposable [Vagrant/K3s lab](../content/local-testing.md), its credentials, spare disk space and expected node identities, use the existing targets. The full lab target resets storage. Preserve diagnostics before resets.

```sh
make test-env-create
make test-env-smoke
make test-env-all
make test-e2e-regression FINDING=F25
```

Use the creation target for a new lab and the documented redeploy workflow for an existing lab. Run `make test-e2e-regression FINDING=F36` on a separate clean kernel fixture after smoke checks. Both takeover cases use the known-failure guard. F26 needs an explicit opt-in and F27 extends existing persistence tests. Follow the [lab sequence](linux-validation-handoff-p0-01-to-03.md#4-run-the-hardware-checks-in-order) for selection and manual fault cases.

### Evidence bundle for each work package

| Record | Minimum content |
|---|---|
| Provenance | Commit, image digest, chart values, CRDs, Kubernetes, kernel, SPDK, nvme-cli and filesystem tool versions |
| Reproduction | Test ID, command, fixture, pre-fix failure or documented reproduction limit, injection point and expected invariant |
| Control plane | Resource UIDs and versions, conditions, finalizers, reservation totals, sanitized API and component logs |
| Data plane | Device mapping, namespace and store identities, ACLs, sessions, mount records and independently recorded checksums |
| Outcome | Post-fix result, repetitions, timing, unexpected failures, skipped cases, cleanup state and reviewer decision |

Retain sanitized evidence outside disposable VMs. Omit credentials, kubeconfigs and sensitive workload data. Distinguish infrastructure failures, inconclusive experiments and assertion failures. Rerun inconclusive cases before closure.

### Rollout and rollback

1. Review schema compatibility, RBAC, operator instructions and old allocation handling before rollout. Test an upgrade fixture containing active, pending, terminating and legacy volumes. Block incompatible mixed controller versions.
2. Inventory existing storage before enabling changed reconciliation. Start with one disposable provider. Verify identity and reservations without destructive action, then permit new allocations and controlled recovery.
3. Stop rollout on identity drift, unexplained writes, unauthorized access, lost acknowledgments, reservation inconsistency or false deletion. Quiesce mutation, preserve evidence and retain finalizers. A binary downgrade is safe only when the older controller understands the persisted state. Otherwise keep controllers paused and use a reviewed forward recovery.
4. Re-run the complete host and guarded hardware suites on the candidate revision. Review documentation against observed behavior and retain signed-off results for every open safety item.

### Closure checklist

These boxes record final acceptance. Leave them open until reviewers have the required evidence from the candidate revision, including the applicable hardware runs.

- [ ] F29 and F42 prove device eligibility and host visibility before mutation.
- [ ] F27 proves that recovery preserves established identity or refuses safely.
- [ ] F26 proves isolation on actual reused extents and survival of existing data.
- [ ] F28 proves the exact SPDK and consumer namespace mapping.
- [ ] F30 and F31 prove stale operations cannot mutate replacement objects.
- [ ] F32 proves claim-first and concurrent cleanup converge safely.
- [ ] F33 proves cold teardown against verified storage inventory.
- [ ] F34 and F37 prove backend and capacity exclusivity under independent managers.
- [ ] F35 proves a missing or incorrect staging mount never redirects application writes.
- [ ] F25 and F36 prove ordered single-writer handoff on both backends.
- [ ] F44 and F50 prove data preservation through provider and metadata recovery.
- [ ] The normal suites, compatibility review, recovery runbook and release evidence are complete.

Closing P0 removes the identified urgent safety blockers. Production approval still requires a separate review of the [remaining acceptance criteria](audit-2026-12-16.md#12-production-acceptance-criteria), including the outstanding P1 risks and platform evidence.
