# DISTORT P1 and P2 remediation plan

**Baseline, 22 December 2026** — [December audit](audit-2026-12-16.md), local
`dev` through P0-11 at `1d8e038`. The [P0 implementation and evidence
record](p0-remediation-plan.md#implementation-and-evidence) covers all eleven
packages locally. Every hardware gate remains open. Production remains
**no-go**. The baseline image 0.5.0 predates these fixes.

## Scope and order

P1-01 and P1-02 are committed locally. P1-03 is next. Work in table
order unless a dependency requires a different sequence. P1 covers reliability, interoperability and
deployment safety. P2 covers operation at scale and repeatable release
evidence. The twelve P1 and six P2 packages group related changes. Package
counts differ from defect counts. IDs B, D and F retain their meanings in
the [audit catalogue](audit-2026-12-16.md#proposed-acceptance-catalogue).
See [progress](#progress) for completed checks.

| Audit scope | Disposition |
|---|---|
| B01–B12, B16, B18, B24, B28, B30 | Retain P0 regressions. Revisit reservation, ownership and recovery boundaries in P1-03, P1-06, P1-07, P1-09 and P2-04. |
| B23 | P0-01 distinguishes a stopped SPDK process from failed inspection. P1-02 covers both outcomes with process fixtures. |
| B13–B15, B17, B19–B22, B25–B27, B29 | Twelve findings still need implementation or evidence. B14 already refuses changed endpoints and B20 reports a generic failure. Retain those safeguards. |
| D02, D03, D05–D07, D09 | Preserve the P0 documentation and hardware qualifications. |
| D01, D04, D08 | P1-02 documents heartbeat ownership and the export counter. Document full Linux prerequisites in P1-10. |
| F1–F37, F42, F44, F50 | Keep existing checks and the [guarded P0 procedures](linux-validation-handoff-p0-01-to-03.md). Re-run affected cases for each change. |
| F38–F41, F43, F45–F49 | Ten additional acceptance scenarios mapped below. A simulated result provides partial evidence only. |

## P1 reliability and deployment

| Package and dependencies | Change and host regression | Additional acceptance evidence |
|---|---|---|
| **P1-01** · B13 · [Kernel port ownership](#p1-01-kernel-port-ownership) | Protect configfs port 1 across disks. Test conflicting and foreign links, partial state, interrupted creation, retries and same-endpoint sharing. | Live sibling I/O and reconnect remain uninterrupted during a rejected change and independent teardown. |
| **P1-02** · B22, B23, D01, D04 · [Inventory publication](#p1-02-inventory-publication) | Inject failed device reads, creates, spec and status patches, missing-device writes, and failed process inspection. Mark partial publication degraded. Prove placement and grants wait for a complete scan. Correct manager heartbeat expiry and explain that the export count comes from partition status. | Observe API failure and recovery from the deployed reporter. Verify session health independently and confirm a stopped reporter expires. |
| **P1-03** · B17, F47 · Orphan detection · after 02 | Use independent envtest clients. Interrupt create before and after allocation, lose the response, retry and recreate a PVC name. Correlate partition UID, fingerprint, PV handle, attachment and reservation. Report suspected orphans with age and reason. Never reclaim from absence or age alone. | Interrupt the provisioner in the lab. Delayed binding clears the report, true orphans retain data, finalizers and capacity pending review. |
| **P1-04** · B19–B21, B26 · Provisioning errors | Reject clone and snapshot sources before any write. Preserve actionable failure reasons and distinguish permanent mask conflicts from transient startup faults. Bound total RPC readiness time by caller and startup deadlines. Test cancellation, slow replies, retries and zero backend calls on invalid input. | Verify actual sidecar retry behavior and SPDK startup timing. Existing exports survive a conflicting request. |
| **P1-05** · B27 · CSI service roles · after 04 | Trace chart commands and sockets. Register identity plus only the selected service. Test both roles over local gRPC, capability discovery, invalid configuration and access to the opposite service. Render both chart variants. | Check registration, probes, provision, attach, publish and teardown with deployed sidecars. |
| **P1-06** · B25, F45 · Fragmentation · after 02 | Simulate GPT holes, alignment, reserved bytes and concurrent managers. Use verified usable extents for placement. Recheck under the controller lock. Test stale geometry and alternate devices. Never abandon a committed reservation on an uncertain outcome. | Fragment disposable media. Verify adjacent checksums, actual extents, retry placement and capacity after cleanup. |
| **P1-07** · B18, F43 · CSI concurrency · after 05 | Extend P0-09 with barriers around stage, publish, unpublish and unstage. Cancel each operation during connect, format, bind and rollback. Use the race detector and private mount namespaces where supported. Check for leaked locks and cross-volume interference. | Repeat across kubelet and CSI restarts. Confirm mount propagation, one format, no lost writer and no stale session. |
| **P1-08** · B14, B29, F38 · Endpoint recovery · after 01, 05 | Keep the stable endpoint requirement until a verified migration protocol exists. Test existing PV context, restart, old and new addresses, IPv4 and IPv6 listener arguments, target readback and failed rollback. Reject stale publication and never silently redirect an active writer. | Restage an existing PV after address change with independent fencing and original data. Verify native IPv6. Record unsupported cases explicitly. |
| **P1-09** · B24, F41, F49 · Upgrade and restart · after 03, 06, 08 | Exercise old and current CRDs, active, pending, legacy and deleting fixtures. Simulate kernel renumbering and path reuse. Require matching GPT IDs, owner and extent. Check rollback and blocked incompatible versions using rendered manifests and envtest. | Upgrade with existing volumes, reboot, renumber, remount and tear down only the intended allocation. Compare sibling hashes, reservations and finalizers. |
| **P1-10** · D08, F46 · CSI conformance and test publication · after 04, 05, 07 | Document Linux prerequisites. Pin a compatible conformance runner. Run applicable identity and controller cases against isolated sockets and simulated providers. Publish separate counts for passed, failed, unselected, unsupported and skipped tests. Check generated files, chart rendering and coverage changes. | Run applicable node and full lifecycle cases with disposable storage. Archive versions, capability matrix, JUnit and regression logs for the candidate. |
| **P1-11** · B15, F39, F40 · Backend coexistence and XFS · after 01, 06, 08 | Test listener conflicts, separate controllers, filesystem probing and preservation with fake inventories. Block unsafe coexistence or document a verified isolation policy. Check XFS options, interrupted format and mismatch refusal. | Require simultaneous verified writes on two disks on one provider, independent restarts and cleanup, XFS persistence and remount on each backend. Keep mixed operation unverified until demonstrated. |
| **P1-12** · [Security and deployment](audit-2026-12-16.md#5-security-and-deployment) · after 05, 09 | Review Secret and cluster permissions against actual component calls. Test distinct service accounts, restricted manager and CSI controller contexts, privileged placement, host paths and digest overrides in rendered charts. Document trusted fabric and administrative boundaries. | Verify allowed and denied operations with actual identities, rollouts and recovery. Confirm host visibility and privileged isolation. Record any privileges still required and why. |

## P1-01 kernel port ownership

The [kernel backend](../../internal/agent/plugins/backend_kernel.go) uses a
single node-wide configfs port. The per-device lock cannot protect the
listener shared by different serials. A request to change one export must
never disconnect a sibling, including for a short interval.

1. Reproduce B13 in a temporary tree. Snapshot the listener attributes,
   subsystem links, namespace and host ACL. Include a foreign target, a
   wrong link at the requested NQN and a sibling on a different disk.
2. Check the listener and link identities before changing an existing
   subsystem. Configure a new port only after exclusive creation. Treat an
   existing listener as immutable. Refuse mismatches and unreadable state.
   Never unlink all subsystems for rollback or reconfigure a shared port.
3. Preserve retry of a missing owned link, compatible multi-volume operation,
   verified detach and narrow cleanup. Reject conflicting link destinations
   on both repair and teardown. Check interrupted changes, simultaneous
   requests and restart with the race detector.
4. Follow the [host and guarded procedures](../content/local-testing.md#p1-01-kernel-port-ownership).
   Save the original failure, test selection and before/after state. Require
   independent observation of live continuity before signing off.

**Observed locally** — Before the change the second request replaced
`192.0.2.10` with `192.0.2.99` and the original export failed verification.
Repair replaced a misdirected link and teardown deleted it. The
[port regressions](../../internal/agent/plugins/kernel_port_test.go) now
check refusal, sibling preservation, interruption and concurrent creation.
The [agent test](../../internal/agent/kernel_port_test.go) confirms that a
new UID cannot inherit the previous peer mapping. Temporary files cannot
demonstrate uninterrupted hardware sessions.

## P1-02 inventory publication

**Observed locally at `7e627e3`** — Seven of eight injected failures left
`NVMeInventoryReady=True`. A failed device list already blocked readiness
but appeared as a discovery failure. The manager also accepted inventory
from a previous node generation and could overwrite a concurrent reporter
update when expiring a heartbeat. P0-01 already distinguished a stopped
SPDK process from failed inspection.

- The [reporter](../../internal/agent/reporter.go) separates discovery from
  publication. API failures set `NVMeInventoryReady=False` with reason
  `NVMePublicationFailed` while preserving source health, ownership and the
  last complete capacity totals. A complete retry can finish initial device
  status after an interrupted create.
- Placement and provider access require current observations. The agent
  checks again before and after a target grant. Losing readiness during a
  grant prevents acknowledgment. It does not prove that the target denied
  access. CSI retries must preserve the attachment owner.
- The manager uses a resource version when expiring `Ready`. If the node
  status write itself fails, the old report can remain usable until the
  heartbeat expires. The [operator guide](../content/using.md#reading-node-health)
  distinguishes reported partitions from live sessions.
- Run the [focused checks](../content/local-testing.md#p1-02-inventory-publication)
  with the [failure fixtures](../../internal/agent/publication_test.go).
  Deployed API faults, recovery, stopped reporting and independent session
  and I/O checks require the guarded lab.

## P2 operations and release evidence

| Package and dependencies | Local work and acceptance checks | Evidence still needed |
|---|---|---|
| **P2-01** · Observability · after P1-02, 03, 04 | Separate reported state, verified health and unknown observations. Instrument placement, capacity, ownership, errors, RPC duration, heartbeat age and stuck cleanup. Test transitions, bounded label counts and absence of sensitive values. | Compare telemetry with actual target, workload and API events during failures. Verify alert routing and recovery instructions. |
| **P2-02** · Scale and soak · F48 · after P2-01 | Build bounded synthetic workloads with hundreds and thousands of objects. Measure API calls, queue depth, retries, status writes, processes, descriptors, goroutines and memory before and after drain. Repeat with latency and cancellation. | Sustain checksummed writes through churn and recovery. Record duration, load, resource trends, leak thresholds and final inventory. |
| **P2-03** · Performance and compatibility · after P1-11, P2-01 | Version the workload definitions, CPU checks, sample format and statistical summaries. Test parsers and timeout handling on recorded data. Record CPU, kernel, RDMA stack, SPDK, image, transport and backend versions. | On dedicated expendable hardware compare repeated equivalent runs, throughput, IOPS, latency percentiles, CPU and recovery cost. Record raw data and variance. Never infer RDMA performance from a host simulation. |
| **P2-04** · Recovery operations · after P1-03, 09, 12 | Extend the [recovery runbook](../content/recovery.md) and offline fixtures for upgrade drift, partial inventories, lost status and restore ordering. Exercise repeated comparison, quarantine and rollback. | Rehearse F44 and F50 under isolation with independent receipts, downtime, manual interventions and operator review. Prove recovery and safe refusal on each backend. |
| **P2-05** · Supply chain and releases · after P1-10, 12 | Review immutable inputs, chart and image digest correspondence, build provenance, SBOM, signatures and release workflow checks. Test verification against missing, substituted and mismatched artifacts without publishing. | Require verifiable artifacts, license review, host and hardware results and a signed release decision tied to the tested digest and revision. |
| **P2-06** · Operational acceptance · after P2-02–05 | Consolidate compatibility, monitoring, upgrade, rollback, incident and support procedures. Reconcile documentation with exact supported features. Design separate MD/RAID checks for membership, degraded capacity, replacement, reboot and cleanup if that feature is introduced. | Review every [production criterion](audit-2026-12-16.md#12-production-acceptance-criteria). Require independent review of residual risks, unsupported features and release scope. RAID and monitoring proposals confer no readiness credit. |

## Evidence and completion

- For each package record the exact revision and fixture, failing baseline,
  fix, repeat runs, skipped cases, residual risk and reviewer decision.
  Reproduce failures on fakes first. Use a fresh fixture for each destructive
  experiment. Keep logs free of credentials and workload data.
- Host work includes builds, unit tests, isolated API server and etcd,
  race checks, fake configfs, local sockets, Helm and Hugo. Use at most one
  isolated Docker container when needed. No cluster, host NVMe operations,
  shared configfs changes or live fault injection on this machine.
- Run `make lint-fix`, `make build`, `make test-ci`, focused regressions
  and `git diff --check`. Check actual selected tests and generated diffs.
  Follow the [P0 rollout procedure](p0-remediation-plan.md#rollout-and-rollback)
  for compatibility, stopping conditions and rollback. Preserve original
  data, reservations, finalizers and fences on uncertainty.
- Run repository hardware E2E only in the [guarded Vagrant/K3s lab](../content/local-testing.md).
  Dedicated physical evaluation is separate. Retain identity, access,
  checksum, timing, rollback and final cleanup evidence before resetting.
  Local passes never close a hardware gate.

### Progress

| Package | Local evidence | Outstanding |
|---|---|---|
| P1-01 | `7e627e3`. Build, lint, host CI, focused race checks and 50 B13 repetitions passed. | Shared listener and sibling I/O in the guarded lab |
| P1-02 | First commit after `7e627e3`. Build, lint, host CI, six selected controller specs, focused race checks and ten B22/B23 race repetitions passed. | Deployed publication failure and recovery, heartbeat expiry and live sessions |
| P1-03–12 and P2-01–06 | Planned | Host, integration and release checks listed above |
