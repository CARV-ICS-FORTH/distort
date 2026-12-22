# Linux validation handoff for P0-01 through P0-11

**22 December 2026.** The local `dev` branch contains P0-01 through P0-11. The recovery commit is `1d8e038`. See the [implementation and evidence table](p0-remediation-plan.md#implementation-and-evidence) for the commit sequence and remaining gates.

- **Next step** is operator review of the [F50 recovery runbook](../content/recovery.md) before live experiments. Rehearse both [P0-11 scenarios](p0-remediation-plan.md#p0-11-recovery-acceptance) after the earlier hardware checks.
- **Host-only validation** starts at [section 2](#2-run-native-checks-on-amd64-linux). The focused race run and 19 selected controller specs passed without a cluster.
- **Hardware sign-off** remains open for all eleven packages. Sections 3–5 require the guarded disposable lab. Use a clean candidate containing P0-11 and record the actual commit and image ID. Check the target CPU compatibility issue under P0-04 first.

For work after P0, use the [P1 and P2 plan](p1-p2-remediation-plan.md),
the [B13 host and lab procedures](../content/local-testing.md#p1-01-kernel-port-ownership)
and the [B22 and B23 checks](../content/local-testing.md#p1-02-inventory-publication).
The selections below cover P0.

## Local validation record

### P0-11 recovery

Before the fix, the CSI fixture returned success for create retries and
same-node publish during simulated provider failures. A force-approved
takeover could change the owner in the immediately acknowledging fixture.
The updated tests reject these requests when the provider is absent,
stale, unhealthy, unverified or at a different address. The CSI controller
needs the chart's new `get` permission for `rdmastoragenodes`.

F44 used two simulated volumes per backend. After restarts, target loss,
link failure, missing inventory and a changed portal, the agent tests
verified six synced records per backend against independent digests.
Interrupted detach held the finalizer and both capacity reservations.
Temporary files and fake targets cannot establish NVMe durability.

F50 compared independent synthetic inventories and exercised scheduler
placement and same-name UID replacement in envtest. The offline checker
returned 0 for review, 1 for a changed checksum and 2 for an unknown JSON
field. No actual backup, device recovery or controller restart on restored
media has been tested. See the [host and lab procedures](../content/local-testing.md#p0-11-recovery-checks).

### P0-10 at `9c99302`

The baseline F36 kernel test failed with `granted through unrestricted access`.
The simulated SPDK trace included `nvmf_subsystem_add_host` for B while an old
controller, orphan queue or incomplete inventory remained. The corrected
race run passed the following checks.

- Two independent envtest clients held A through stale approval and repeated
  B requests. Only after simulated provider acknowledgement could B get a
  new UID and ID. Delayed A unpublishes preserved B.
- Restarted agent fixtures held the finalizer across a lost response and
  a surviving session. A changed partition version prevented a late success.
  An export observation failure cleared prior readiness.
- Scripted SPDK and temporary configfs tests covered session inventories,
  unexpected hosts, wrong symlinks, interrupted removal and retries.
  The kernel fixture models group removal with regular files.

One network-disabled, read-only `kampia99/distort:0.5.0` container confirmed
the installed CLI accepts the subsystem NQN for both controller and queue
queries. No live RPC, device, RDMA I/O or cluster was used. Both guarded
cases compiled. The [takeover procedure](../content/local-testing.md#p0-10-single-writer-takeover)
still requires live evidence.

### P0-09 at `46547fa`

The baseline F35 test recorded one bind attempt and `OK` for an ordinary
directory. After the fix it recorded zero attempts and `FailedPrecondition`.
The race run also covered competing operations, cancellation, lost mounts,
replaced targets, restart retries and protection of sibling consumers.

The separate [private mount test](../content/local-testing.md#p0-09-staging-mount-checks)
used an unprivileged user namespace and tmpfs. Writable and read-only
publishes and retries passed. Writes to the read-only clone returned
`EROFS`. An interrupted publish removed only its own bind. The replacement
filesystem and the host sentinel survived. The kernel reused a mount ID
across sequential binds, so rollback retains the exact clone descriptor.
The test simulated device discovery. Kubelet propagation, NVMe/RDMA,
ext4 and XFS persistence and CSI restart under load remain lab checks.

### P0-08 at `02749b6`

Two envtest clients paused after reading an empty 1 GiB device. The original
scheduler admitted both requests in all three cases. With the new scheduler
the losing manager never published a placement. Both reads of the committed
device after the first and second reconciles returned the same version.

| First request | Competing request | Before | After |
|---|---|---|---|
| Kernel 64 MiB | SPDK 64 MiB | Both authorized | One kernel reservation |
| SPDK 64 MiB | Kernel 64 MiB | Both authorized | One SPDK reservation |
| SPDK 700 MiB | SPDK 700 MiB | 1,400 MiB assigned | One 700 MiB reservation |

The interrupted-write cases lost the reply after each of the pin, device,
authorization and assignment writes. A fresh client recovered one 68 MiB
entry for a 65 MiB request, leaving 956 MiB. The agent refused invalid
commitments before setup. See [F34 and F37](../content/local-testing.md#p0-08-backend-and-capacity-checks)
for reproduction and pending process and hardware checks. Upgrade both
CRDs and verify migration before starting new agents.

### P0-07 at `1b2fc7c`

**17 December 2026.** Local changes based on P0-06 commit
`136f5e6` passed Linux builds, lint, host tests, envtest, the race suite,
repository contracts, CRD synchronization, Helm lint and rendering, and
the Hugo build. The E2E package compiled with its build tag. No cluster,
container or storage hardware was used.

Before the fix, `TestF33ReinspectOriginalStoreAfterDelete` accepted a lost
delete reply after the original store disappeared from inventory. The
agent now waits for positive evidence from the original loaded store.
Install the updated `NVMeDevice` CRD before upgrading agents. Check
`status.spdkBindingFingerprint` while the controller is still visible.
This supports cleanup across a same-boot agent restart. A reboot or driver
change invalidates this evidence.

| F33 local check | Observed result |
|---|---|
| Scripted target startup and delayed inventory | Empty store listing blocked progress. After loading `store-id`, one attach, one subsystem deletion and one UUID-specific lvol deletion changed `[lvol-uuid, sibling]` to `[sibling]`. Lost replies caused no duplicate mutation. |
| Last volume, export already absent | Two passes issued one lvol delete. The original base and store remained visible. |
| Fresh reconciler before every retry | Lost replies after revocation, unexport, lvol deletion and verification, followed by a failed finalizer write, preserved protection until the final successful pass. |
| Kubernetes 1.35 envtest | A terminating 65 MiB request kept 68 MiB reserved. Free capacity returned from 10172 MiB to 10 GiB after release of the test finalizer. The binding fingerprint survived both status updates. |

SPDK commands and hardware identities were simulated. Run the
[F33 lab checks](../content/local-testing.md#p0-07-cold-spdk-cleanup-checks)
on the guarded lab, including an independent store reload, sibling checksum,
and F5 and F17. P0-08 covers backend and capacity reservations.

### P0-06 at `136f5e6`

**17 December 2026.** Local changes based on P0-05 commit
`bc78c2b` passed Linux host tests, lint, Go builds and the race suite.
Before the fix, `TestF32ClaimDrain/terminating` left the attachment in
place with zero revocation calls. Both F32 envtest specs passed against
Kubernetes 1.35. Independent clients drove the claim and provider paths.
The API server and etcd were real. The target ACLs and lvol inventory
were simulated. The second spec covered missing and replaced claims.

The first spec used two same-named partitions in different namespaces.
Times are UTC and UIDs are abbreviated. Each lost reply followed the
simulated mutation. A retry had to confirm cleanup before release.

| Time | F32 observation |
|---|---|
| 10:51:59.115 | Claim `6aade071` reported `WaitingForPartitions` and retained device ownership. |
| 10:51:59.139 | Partition `11709798` reported `RevocationUnverified` after the lost ACL reply. Attachment protection remained. |
| 10:51:59.149 | The retry confirmed revocation and attachment `8d049059` was gone. |
| 10:51:59.159 | The lost deletion reply left `11709798` protected with `TeardownUnverified`. |
| 10:51:59.179 | The first partition was gone. The sibling still had its allocation and host access. |
| 10:51:59.192 | Sibling `0161b5a1` reported `WaitingForDetach` after partition deletion was requested first. |
| 10:51:59.201 | Attachment `314e4cca` was gone after revocation. |
| 10:51:59.210 | The sibling partition was gone after backing cleanup. |
| 10:51:59.218 | The claim was gone and device `d790ddd4` had no owner at version 247. |

No cluster, container or hardware was used for P0-06. Follow the
[F32 lab checks](../content/local-testing.md#p0-06-claim-drain-checks)
for live writer continuity, sibling checksums, target fencing, namespace
deletion and agent outage recovery. Upgrade the CSI controller's claim
read permission with the chart. P0-07 covers cold SPDK teardown.

### P0-05 at `bc78c2b`

**17 December 2026.** Local changes based on P0-04 commit
`81e8460` passed Linux host tests, envtest, race checks, lint and Go builds.
Before the fix, the fake API accepted both stale deletes. The replacement
partition disappeared and unpublish timed out waiting for the replacement
attachment. The table shows a subsequent Kubernetes 1.35 envtest run using
two clients. Each delete carried the original UID and resource version.
UIDs are abbreviated. The test re-read survivors and checked their UIDs,
versions and deletion timestamps.

| Case | Original UID / version | Competing write UID / version | Outcome |
|---|---|---|---|
| F30 partition | badb136b / 219 | 40bd5802 / 221 | UID conflict, replacement unchanged |
| F30 legacy | 2ad4a13f / 223 | f763b2c8 / 225 | UID conflict, replacement unchanged |
| F31 unpublish | 55832e30 / 228 | d18891d0 / 230 | UID conflict, old request completed |
| F31 empty node | c6f032ac / 233 | badc8f93 / 235 | UID conflict, replacement unchanged |
| F31 forced revoke | e9a4adee / 238 | 2461f73a / 240 | UID conflict, no takeover |
| F31 annotation withdrawn | f8a59d4d / 243 | f8a59d4d / 244 | Version conflict, permission revoked |
| F30 grant first | 3e3b9ec9 / 246 | 3e3b9ec9 / 248 | Version conflict, retry refused while attached |
| F30 delete first | 9bf44bb0 / 250 | Pending attachment created | Delete succeeded, reservation returned NotFound |

Follow the [conditional deletion checks](../content/local-testing.md#p0-05-conditional-deletion-checks)
for reproduction and pending lab coverage. No cluster or Docker container
was used for P0-05.

### P0-04 at `81e8460`

**17 December 2026.** The working tree based on `eb2d7b3b56ad99540e305de4e841fec9d0d2d62a` passed native Linux amd64 builds, lint, host tests, envtest and the race suite with Go 1.26.8. The original F28 regression failed with `NSID 2 accepted: <nil>`. The new tests use simulated RPC responses and fake sysfs. See the [F28 lab checks](../content/local-testing.md#p0-04-exact-export-identity-checks) before sign-off.

One isolated container using `kampia99/distort:0.5.0` (digest `sha256:994fe401cac93e5be11166726c4e6ff2f7cd3e3e9d9fe20f624cc955bf9c37e4`) confirmed the SPDK 26.01 headers and the CLI option `nvmf_subsystem_add_ns -n NSID`. The shipped `nvmf_tgt` exited with an illegal instruction on both `--version` and memory-only startup. No live RPC fixtures were captured. Check target compatibility on the lab CPU before deployment. This release image predates the working tree. All hardware gates below remain open.

### P0-01 through P0-03

The original 16 December handoff covered these three commits. Include them in the combined lab run.

| Change | Linux evidence still needed |
|---|---|
| `c8425bf` P0-01 | F29 ownership and driver safety, F42 host-use detection from the deployed agent |
| `2670384` P0-02 | F27 recovery of the original allocation and data on both backends, plus F4, F5 and F17 |
| `a45b733` P0-03 | F26 isolation before formatting, preservation across restart, and integration of the new SPDK target RPC |

The macOS-compatible race suite, envtest, contracts, Helm checks, Linux-targeted Go vet and standard lint passed. The SPDK callback test passed with simulated I/O. Later Linux host runs included the native CSI suite. Building the candidate image, real SPDK I/O and the hardware scenarios remain open. See the [remediation plan](p0-remediation-plan.md) for acceptance criteria.

## 1. Optional read-only inventory for an authorized cluster

Skip this section for host testing and when no cluster is available.

**If the live cluster holds real workloads or data, use only the read-only inventory below on it.** Run the host tests separately. All deployment, reset, controller probes, hardware E2E and fault injection in this handoff belong exclusively in the repository's disposable three-node Vagrant/K3s lab. A live development or production cluster cannot substitute for that lab.

Use an explicitly selected, authorized context. Replace the context name and adjust the release namespace if necessary. Keep the output private.

```bash
LIVE_CONTEXT='replace-with-reviewed-context'
kubectl --context="$LIVE_CONTEXT" cluster-info
kubectl --context="$LIVE_CONTEXT" get nodes -o wide
kubectl --context="$LIVE_CONTEXT" -n distort-system get deploy,ds,pods -o wide
kubectl --context="$LIVE_CONTEXT" get nvmedevices,rdmastoragenodes -o wide
kubectl --context="$LIVE_CONTEXT" get nvmedeviceclaims,nvmepartitions,nvmevolumeattachments -A -o wide
kubectl --context="$LIVE_CONTEXT" get crd nvmepartitions.storage.distort.io nvmedevices.storage.distort.io -o yaml
```

Record unhealthy workloads, missing CRDs, stale readiness, terminating objects and existing volumes lacking stable identifiers. Before any future upgrade, inventory owners, UIDs, storage IDs, capacities and independent checksums. Finish in-flight allocations first. Older unfinished allocations without fresh initialization intent need review. Never add that intent manually or clear an existing volume. See [upgrade guidance](../content/using.md#upgrading-allocation-recovery).

**Stop live-cluster work here.** No production rollout is part of this handoff.

## 2. Run native checks on amd64 Linux

Start in the repository root in a fresh Bash session. Use Go matching
[go.mod](../../go.mod), a C compiler, Make, Helm 3 and Hugo. The
[lab prerequisites](../content/local-testing.md#host-prerequisites),
including Vagrant and VirtualBox, apply to sections 3–5.

A working tree is sufficient for focused local checks. Record its changes
alongside the base SHA. For release evidence, use a clean checkout containing
every package under test. Keep the same shell for the remaining command
blocks. The log helper preserves failures through `tee`. Stop on any failure
and collect diagnostics before retrying.

```bash
set -euo pipefail
umask 077
unset KUBECONFIG LOCAL_KUBECONFIG KUBECTL VAGRANT_NODES TEST_ENV_SKIP_IMAGE_BUILD
unset DISTORT_RUN_KNOWN_FAILURES DISTORT_FINDING DISTORT_F26 DISTORT_F27 E2E_ARGS
git status --short
test -f internal/csi/publish.go
test -f internal/csi/bind_linux.go
RUN_DIR=$(mktemp -d "$HOME/distort-linux-XXXXXXXX")
echo "$RUN_DIR"
run_logged() {
  local name=$1
  shift
  "$@" 2>&1 | tee "$RUN_DIR/$name.log"
}
{ date -u; git rev-parse HEAD; uname -a; go version; helm version --short; } | tee "$RUN_DIR/host.txt"
git status --short > "$RUN_DIR/checkout.txt"
run_logged host make test-ci
KUBEBUILDER_ASSETS="$(bin/setup-envtest use 1.35 --bin-dir "$PWD/bin" -p path)"
export KUBEBUILDER_ASSETS
run_logged focused go test -count=1 -race -v -run '^TestF(26|27|28|29|30|31|32|33|34|35|36|37|42|44|50)' ./internal/agent/... ./internal/controller ./internal/csi ./internal/recovery ./cmd/distort-recovery
run_logged api go test -count=1 -v ./internal/controller -run '^TestControllers$' -ginkgo.v -ginkgo.label-filter='F26 || F27 || F29 || F32 || F33 || F34 || F37 || F50'
grep -F -- '--- PASS: TestF30F31ConditionalDelete/envtest ' "$RUN_DIR/focused.log"
grep -F -- '--- PASS: TestF36TakeoverBarrier ' "$RUN_DIR/focused.log"
grep -F -- '--- PASS: TestF44RecoverAcknowledgedWrites/' "$RUN_DIR/focused.log"
grep -F -- '--- PASS: TestF44ProviderOutage ' "$RUN_DIR/focused.log"
grep -F -- '--- PASS: TestF50Quarantine ' "$RUN_DIR/focused.log"
grep -F 'F50 quarantined' "$RUN_DIR/api.log"
grep -E 'Ran [1-9][0-9]* of [0-9]+ Specs' "$RUN_DIR/api.log"
git diff --check
```

On Linux hosts that permit private user and mount namespaces, also run
the following as a regular user. Record a blocked namespace setup separately.
Do not run the test in the host mount namespace.

```bash
run_logged mounts go test -count=1 -tags=mounttest -exec 'unshare --user --map-root-user --mount --propagation private' -v ./internal/csi -run '^TestF35PrivateMountNamespace$'
```

Require native CSI coverage including `TestIsMountPoint` and `TestNVMeConnectHonorsContextCancellation`. Use no macOS overlay or exclusions. F29 must show a single winning claim and rejection of stale release. The API must reject premature publication, phase rollback and changes to verified identities. If the one-second SPDK startup test times out, retain the failure and rerun `go test -count=1 -race ./internal/agent/plugins` alone. Report both outcomes.

Run the [standalone C callback test](../content/local-testing.md#p0-03-reuse-isolation-checks) with configured SPDK v26.01 headers and sanitizers. Record a missing dependency as blocked. The deployed target still requires the live I/O checks below.

## 3. Prepare the isolated Linux lab

The lab targets overwrite the checkout’s `kubeconfig.yaml`. Use a separate checkout if that file holds an unrelated configuration.

**Destructive boundary.** [The reset](../../vagrant/clean-node.sh) disconnects sessions, resets drivers and wipes NVMe metadata across the VMs, including namespace 2. It also deletes claims and partitions across namespaces. Confirm all storage is disposable, no physical disks are passed through, and boot media are excluded. Save any prior evidence first. Never override a failing guard.

```bash
test -z "$(git status --porcelain)"
git ls-files --error-unmatch internal/csi/publish.go internal/csi/bind_linux.go internal/csi/bind_linux_test.go
export LOCAL_KUBECONFIG="$PWD/kubeconfig.yaml"
export KUBECONFIG="$LOCAL_KUBECONFIG"
export TEST_ENV_IMAGE_TAG="p0-$(git rev-parse --short=12 HEAD)"
run_logged prerequisites make test-env-prereqs
```

Choose **one** setup path.

* **New lab** — run `run_logged create make test-env-create`. This builds the image, provisions the VMs, deploys and runs smoke checks.
* **Already running disposable lab** — run `make test-env-guard`, inspect `kubectl get nodes -o wide` and `make test-env-status`, then confirm the inventory below before running `run_logged reset-existing make test-env-reset` and `run_logged deploy make test-env-deploy`. If stale storage prevents reset, preserve diagnostics and investigate before proceeding.

Require endpoint `https://192.168.56.10:6443` and exactly three Ready nodes named `distort-master`, `distort-worker-1` and `distort-worker-2`. Each must have its disposable `SN-<node>` controller with two 1 GiB namespaces. Only namespace 1 is managed. Verify the PCI mapping, driver and serial inside each guest before any destructive step. An endpoint check alone is insufficient.

```bash
run_logged guard make test-env-guard
run_logged smoke make test-env-smoke
run_logged inventory make test-env-status
run_logged environment bash vagrant/verify-env.sh
kubectl -n distort-system get pods -l app.kubernetes.io/component=agent \
  -o 'custom-columns=NODE:.spec.nodeName,IMAGE:.spec.containers[0].image,ID:.status.containerStatuses[0].imageID' \
  | tee "$RUN_DIR/agents.txt"
kubectl get crd nvmepartitions.storage.distort.io -o yaml > "$RUN_DIR/partition-crd.yaml"
kubectl get crd nvmedevices.storage.distort.io -o yaml > "$RUN_DIR/device-crd.yaml"
grep -F spdkBindingFingerprint "$RUN_DIR/device-crd.yaml"
grep -F 'reservations:' "$RUN_DIR/device-crd.yaml"
grep -F 'reservationIntent:' "$RUN_DIR/partition-crd.yaml"
```

Confirm all three agents use the checkout's image. Check the CSI controller can read device claims across namespaces. Follow the [upgrade order](../content/using.md#upgrading-allocation-recovery) for the CRDs, RBAC and binaries. Check the installed CRD for `allocationPhase`, `Initializing`, `Initialized`, `initializationRequired`, `initializationDurationMillis`, GPT GUIDs and byte boundaries. A stock or cached SPDK target cannot perform the new initialization. Once SPDK starts during a test, verify `rpc_get_methods` includes `distort_lvol_initialize` using the provider agent's `/opt/spdk/scripts/rpc.py`. Check the image build log if the method is missing.

## 4. Run the hardware checks in order

**A. P0-01 first.** Start clean with no claims or consumers. On `SN-distort-worker-2`, run `run_logged unused bash vagrant/test-device-guard.sh unused` and `run_logged inspection bash vagrant/test-device-guard.sh inspection`. Then use the [F42 fixture table](../content/local-testing.md#p0-01-physical-safety-checks) one fixture at a time. The wrapper probes the fixture you prepare. It does not create it.

| Argument to `bash vagrant/test-device-guard.sh` | Required outcome |
|---|---|
| `unused` | Eligible, kernel driver unchanged |
| `inspection` | Injected inspection failure blocks setup even with discovery override |
| `host`, `partition`, `secondary` | Detect host-only namespace 1 mount, mounted first child, or namespace 2 mount respectively |
| `swap`, `holder` | Detect active swap or a device-mapper holder |

Remove each fixture safely, recheck `unused` and compare quiescent sentinel hashes and driver ownership. Stop on any missed disqualifier or unexpected write. F42 alone cannot demonstrate safe driver transitions.

**B. P0-02 full suite and focused reruns.** Each `test-env-all` below resets the disposable lab. Save volatile evidence between runs. F27 is enabled inside the two CSI persistence cases by an environment variable. A Ginkgo F27 label filter alone will miss them.

```bash
run_logged f27-full env DISTORT_F27=1 make test-env-all E2E_ARGS='-test.timeout=60m'
grep -E 'F27 (before|after) recovery' "$RUN_DIR/f27-full.log"
```

Require a before/after pair for **each** backend, the same allocation IDs, filesystem UUID and SHA-256 after detach, runtime export interruption and remount. Confirm the original F3 case also executed. Run F4, F5 and F17 separately on fresh fixtures.

```bash
for finding in F4 F5 F17; do
  run_logged "$finding" make test-env-all E2E_ARGS="-test.timeout=30m -ginkgo.label-filter=$finding"
done
```

F4 must isolate same-named volumes across namespaces, F5 must delete only the intended SPDK lvol and F17 must recover after target-process loss. F17 kills the target process. A full agent restart is a separate case.

**C. P0-03 reuse matrix.** Use a clean fixture again. Both the environment flag and the F26 label are needed.

```bash
run_logged f26 env DISTORT_F26=1 make test-env-all E2E_ARGS='-test.timeout=60m -ginkgo.label-filter=F26'
grep -E 'F26 (verified|minimum SPDK|after remount)' "$RUN_DIR/f26.log"
```

Require two passing backend specs and eight completed cycles in total. Each backend covers ext4→ext4 and XFS→XFS at 432 MiB, plus ext4→XFS and XFS→ext4 at 352 MiB. Verify overlap using the kernel disk GUID, offsets and lengths or a positive SPDK reuse lower bound on the same thick store. Require every byte of C to read as zero before formatting, no old file after mount, and unchanged B and C hashes after remount. See the [F26 procedure](../content/local-testing.md#p0-03-reuse-isolation-checks).

**D. P0-04 through P0-09.** Use independent fixtures and save the evidence from each run before resetting. The host scenario IDs below also identify manual lab procedures. A Ginkgo label alone will not exercise them.

| Procedure | Required observation |
|---|---|
| [F28 exact export identity](../content/local-testing.md#p0-04-exact-export-identity-checks) | Capture target UUIDs, NSID, listener, ACL and consumer sysfs mapping. Reject a conflicting layout before access or filesystem probing. |
| [F30 and F31 conditional deletion](../content/local-testing.md#p0-05-conditional-deletion-checks) | Check F4, sidecar retries and garbage collection. Replacement objects, host access and data survive stale requests. |
| [F32 claim drain](../content/local-testing.md#p0-06-claim-drain-checks) | Trace writer I/O, explicit detach, ACL removal, exact storage deletion and last device release across namespaces. Repeat with an agent outage. |
| [F33 cold teardown](../content/local-testing.md#p0-07-cold-spdk-cleanup-checks) | Confirm a live binding fingerprint first. Delete the last volume with a stopped target and repeat after agent restart. Independently reload the store, check sibling data and rerun F5 and F17. |
| [F34 and F37 reservations](../content/local-testing.md#p0-08-backend-and-capacity-checks) | Capture device versions, manager handoff, backend calls and rounded capacity through delayed cleanup. |
| [F35 staging mount integrity](../content/local-testing.md#p0-09-staging-mount-checks) | Capture both mount tables and RPC results. Confirm no writes to the host directory, then restage, restart CSI and verify checksums. |

**E. P0-10 ordered takeover.** Run each [guarded case](../content/local-testing.md#p0-10-single-writer-takeover)
on its own clean fixture after smoke checks. Select F25 for SPDK and F36
for kernel. Save the numbered observer trace, API events, provider state,
old I/O and reconnect errors, attachment UIDs, media and filesystem IDs,
checksums and final inventory. Stop if the observer barrier remains.
Preserve diagnostics before resetting the disposable fixture.

**F. P0-11 recovery.** Follow the [guarded recovery experiments](../content/local-testing.md#guarded-recovery-experiments)
on independent fixtures. Preserve sync receipts outside the failure domain,
measure downtime and capture blocked operations. Keep restored metadata
isolated from the original media. Require operator review of the frozen
inventory comparison before restart. Record the rollback rehearsal too.

## 5. Separate fault runs and sign-off

Use independent disposable fixtures and synthetic data. These cases need controlled injection and observation beyond the automated suite. Capture evidence before restoring each fault.

| Fault | Pass condition |
|---|---|
| F29 binding changes between preflight and postflight | `TerminalDevicePostflightFailed`, no storage mutation or export and no automatic second bind |
| F27 missing media, replacement identity, Linux renumbering or delayed SPDK examination | No new access, wipe, store creation or substitute volume while unverified. Restore original media and confirm original identifiers and data. A path change requires matching stable IDs. |
| F27 interrupted creation or lost API response | One allocation at most. Unknown outcomes keep the reservation. Recovery uses the exact verified result. |
| F26 slow disk, I/O failure, cancellation, lost completion response or PVC deletion during initialization | No publication until verification is durable. No concurrent passes. Cleanup waits for the writer. Compare adjacent data and namespace 2 before reset. |
| F25 and F36 delayed or lost revocation, provider restart and delayed A unpublish | B stays blocked during uncertainty. Repeat after grant, verify B alone retains access and remount to check both writers’ acknowledged records. |
| Agent restart during initialization and again after synced writes | Only a verified never-published allocation may resume clearing. After exposure, preserve data, filesystem UUID and completion duration. Missing controller inventory must block writes. Record blocked recovery separately from successful recovery. |

**On failure, stop before the next reset.** Save `make test-env-logs`, `make test-env-status`, events, current and previous agent logs where available, and `kubectl get nvmedevices,nvmedeviceclaims,nvmepartitions,nvmevolumeattachments -A -o yaml` from the guarded lab. Capture before/after UIDs, PCI/driver state, backend call traces, hashes and timings during the run because test cleanup can remove objects. Never force-remove finalizers or edit identity fields to bypass a failure.

Return one row per scenario and backend with the run directory or sanitized artifact link. Keep kubeconfigs, credentials and raw sensitive inventory out of Git. A skipped case, a zero-spec filter or a missing artifact leaves the corresponding gate open.

| SHA / image ID | UTC | Scenario / backend | Pass, fail or blocked | Evidence and next action |
|---|---|---|---|---|
| | | | | |
