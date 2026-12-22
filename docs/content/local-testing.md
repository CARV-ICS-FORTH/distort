---
title: "Local Testing Lab"
description: "Create a persistent three-node Vagrant/K3s lab with virtual NVMe and SoftRoCE for manual and automated DISTORT testing."
type: "page"
---

The local lab is the recommended environment for developing DISTORT without using a real storage cluster. It keeps a three-node K3s cluster running between test cycles, so the normal inner loop is:

```text
edit code -> build image -> load image into the VMs -> Helm upgrade -> test
```

There is no need to uninstall the Helm release or rebuild the VMs for each change.

For a host-only checkout, use the [P0 test selection](/testing/#p0-storage-safety-coverage)
and [P1 host checks](/testing/#p1-reliability-coverage). These use local
processes and fixtures. Skip all VM, deployment, reset and
hardware steps until the disposable lab is available.

## What the lab provides

| VM | Private IP | Kubernetes role | Emulated storage/network |
|---|---:|---|---|
| `distort-master` | `192.168.56.10` | K3s server and schedulable node | Virtual NVMe controller, two 1 GiB namespaces, SoftRoCE |
| `distort-worker-1` | `192.168.56.11` | K3s agent | Virtual NVMe controller, two 1 GiB namespaces, SoftRoCE |
| `distort-worker-2` | `192.168.56.12` | K3s agent | Virtual NVMe controller, two 1 GiB namespaces, SoftRoCE |

The two namespaces per controller deliberately exercise multi-namespace
discovery. DISTORT currently manages only namespace ID 1 under both kernel and
SPDK backends. After its one-percent backend-metadata reserve and 1 MiB
allocation alignment, each lab `NVMeDevice` advertises 1012 MiB. Namespace ID 2
is excluded from placement and shares the same controller driver.

The default low-resource profile gives the master 3 GiB RAM, each worker
1.25 GiB RAM, two virtual CPUs per VM, and 256 MiB of hugepages per node. The
first-time target builds the image while the VMs are stopped and caps SPDK and
Go build parallelism to avoid competing with the IDE. The lab deployment also
uses smaller SPDK iobuf pools and a bounded RDMA shared receive queue that fit
its 256 MiB hugepage reservation; production Helm defaults are unchanged. The
lab values in `vagrant/helm-values.yaml` request one CPU for the agent, leaving
headroom for CSI and system Pods on each two-vCPU VM. The agent has no CPU limit,
so SPDK can still use otherwise-idle lab CPU without CFS quota throttling. The
same controls are available to production installations that prefer predictable
DMA-memory use over maximum queue capacity. Because Vagrant provisions the host
hugepages, the lab also tells SPDK setup not to replace that reservation with
its own default. Plan for at least 12 GiB of host memory,
4 GiB of swap, and 30 GiB of free disk space. The first image build is slow
because it builds SPDK; later builds reuse the container cache.

Override the profile only on a larger host:

```bash
DISTORT_MASTER_MEMORY_MB=3072 \
DISTORT_WORKER_MEMORY_MB=2560 \
DISTORT_VM_CPUS=2 \
DISTORT_HUGEPAGES_2MI=256 \
make test-env-create
```

This topology exercises the real agent, manager, CSI controller, CSI node service, SPDK, kernel NVMe target, NVMe-oF, and Kubernetes scheduling paths. It does not reproduce real NVMe/RDMA performance, physical device failure, multipath behavior, or production network faults.

## Host prerequisites

Install:

- [Vagrant 2.3 or newer](https://developer.hashicorp.com/vagrant/install).
- [VirtualBox 7 or newer](https://www.virtualbox.org/wiki/Downloads), including its host kernel/system extension permissions.
- [Docker](https://docs.docker.com/engine/install/). The Makefile exposes `CONTAINER_TOOL`, but Docker is the tested implementation.
- [`kubectl`](https://kubernetes.io/docs/tasks/tools/), [Helm 3](https://helm.sh/docs/intro/install/), GNU Make, Git, and Go matching `go.mod`.
- Hardware virtualization enabled in BIOS/UEFI on Linux hosts.

After installation, start Docker and verify the tools before cloning/booting anything:

```bash
vagrant --version
VBoxManage --version
docker info
kubectl version --client
helm version --short
go version
```

On Linux, a VirtualBox error mentioning `/dev/vboxdrv` means its kernel module was not built or loaded; install the matching kernel headers/DKMS package and reboot before continuing. Run the local prerequisite check from the repository root:

```bash
make test-env-prereqs
```

### macOS support

The same workflow should work on an Intel Mac supported by the installed VirtualBox and Bento Ubuntu box versions. Approve the VirtualBox system software when macOS asks, then reboot if required.

Apple Silicon is not currently a supported lab host. This Vagrantfile depends on VirtualBox PCIe NVMe emulation and an amd64 Ubuntu guest/image path; changing only the Vagrant box is not enough to prove SPDK/VFIO behavior. On Apple Silicon, use an amd64 Linux development machine or a remote Linux host for this hardware-oriented suite. Unit and envtest tests can still run locally when the Go dependencies support the host.

## First-time setup

All commands below run from the repository root.

For the complete first-time setup in one command, run:

```bash
make test-env-create
```

That command performs the following three steps. They are also separate targets so a failed stage can be retried without repeating the earlier work.

### 1. Start the persistent cluster

```bash
make test-env-up
```

This provisions the three VMs, installs the Kubernetes 1.35-compatible K3s version pinned in the Vagrantfile, configures the private network, creates virtual NVMe devices, allocates hugepages, and creates a SoftRoCE device on each node. It then writes the lab credentials to `./kubeconfig.yaml`.

The small runtime resource provisioner runs on every `vagrant up`, including
for persistent VMs. This keeps the live hugepage reservation aligned with the
Vagrantfile instead of retaining an older profile from the VM's first creation.

Provisioning downloads the Ubuntu box, OS packages, and K3s, so it requires internet access and can take several minutes on the first run.

### 2. Build and deploy DISTORT

```bash
make test-env-deploy
```

The target:

1. Builds `localhost/distort:0.5.0-dev` on the host.
2. Copies generated CRDs into the chart.
3. Imports the image into K3s on all three VMs.
4. Applies the CRDs and performs `helm upgrade --install`.
5. Restarts the DISTORT workloads and waits for every rollout.

It intentionally preserves the VMs and Helm release. Run the same target after each code change, or use its equivalent alias:

```bash
make test-env-redeploy
```

### 3. Check readiness

```bash
make test-env-smoke
make test-env-status
```

The smoke test fails unless it sees three `Ready` Kubernetes nodes, healthy manager/CSI controller deployments, one ready agent and CSI node Pod per node, at least one discovered `NVMeDevice` per node, and an `RDMAStorageNode` per node. The status target prints the corresponding objects for inspection.

For direct `kubectl` commands, opt in to the isolated kubeconfig explicitly:

```bash
export KUBECONFIG="$PWD/kubeconfig.yaml"
kubectl get nodes -o wide
kubectl get nvmedevices,rdmastoragenodes -o wide
```

The Make targets do not trust the shell's existing `KUBECONFIG`. Before mutating cluster state they verify that the generated file targets `https://192.168.56.10:6443` and contains `distort-master`. This prevents an accidental reset or deployment against an unrelated cluster.

## Fast daily workflow

Use the cheapest relevant test first:

```bash
# Go/controller tests without the VMs
make test

# Build, load, Helm-upgrade, and wait for the changed runtime
make test-env-redeploy

# Inspect the deployed system
make test-env-smoke
make test-env-status

# Run all hardware/full-stack tests
make test-e2e
```

Do not run `helm uninstall` between changes. A redeploy explicitly restarts the workloads because the image keeps the local development tag `localhost/distort:0.5.0-dev`.

If a test leaves device state behind, reset the isolated storage lab without destroying or reinstalling it:

```bash
make test-env-reset
```

The reset deletes all DISTORT claims and partitions in the isolated cluster, stops target processes, disconnects initiators, restores the virtual NVMe devices, and restarts device discovery. It is deliberately guarded and should never be copied into a real cluster workflow. If deletion blocks, preserve finalizers and collect agent and controller logs before the next reset. See the [claim drain procedure](/using/#draining-a-device-claim).

## Automated full-stack tests

For the complete green/known-failure workflow and the finding-by-finding coverage matrix, see [Testing Strategy](/testing/).

Run the complete ordered Ginkgo suite:

```bash
make test-e2e
```

To reset the lab, run its smoke checks, and execute the complete green suite in one command:

```bash
make test-env-all
```

The suite currently covers:

1. Agent discovery and direct NVMe partition/SPDK export.
2. Device claim binding and capacity-based scheduling.
3. CSI provisioning, remote mounting, and data persistence for the SPDK and kernel backends.
4. Admission rejection of client-supplied placement without an owning claim.
5. Namespace-safe CSI, NQN, and lvol identities with deletion verified in both orders.

Run a focused scenario while developing:

```bash
make test-e2e E2E_ARGS='-ginkgo.focus=Discovery'
make test-e2e E2E_ARGS='-ginkgo.focus=Claim Binding'
make test-e2e E2E_ARGS='-ginkgo.focus=backend=kernel'
make test-e2e E2E_ARGS='-ginkgo.label-filter=F1'
make test-e2e E2E_ARGS='-ginkgo.label-filter=F4'
```

Because the suite is ordered and some later cases depend on earlier setup, a focused test may need its own fixture before it becomes independently runnable. Use `make test-env-reset` before retrying after an interrupted or failed storage test.

## P0-01 physical safety checks

Run `make test` on Linux first. The controller suite includes an F29 envtest
with two independent clients racing for one device and a stale release after
the winner changes. The agent and plugin tests simulate bind failures and
assert which backend calls ran.

Use only the guarded three-node lab for hardware checks. Deploy the changed
agent, run the lab smoke checks and verify the disposable serial
`SN-distort-worker-2` and both virtual namespaces. Leave the boot disk out of
every fixture. Start without claims, partitions or active consumers.

From the repository root, run `bash vagrant/test-device-guard.sh unused`.
The wrapper checks the cluster and nodes, then runs a read-only Linux test
binary inside the deployed worker agent. It exercises the real host-use and
preflight checks without calling driver setup. Repeat with one fixture at a
time. Replace `unused` with the case name in the table.

| Case | Fixture on the disposable worker controller | Expected observation |
|---|---|---|
| `unused` | Clean controller, kernel driver | Eligible for SPDK setup |
| `host` | Host-only mount of namespace 1, absent from the agent mount table | Host mount detected |
| `partition` | Mounted first child partition of namespace 1 | Child mount detected |
| `secondary` | Mounted namespace 2 | Secondary mount detected |
| `swap` | Active block swap on the virtual controller | Swap detected |
| `holder` | Unmounted device-mapper mapping on a namespace or child | Holder detected |
| `inspection` | Clean controller. Probe injects a failing `lsblk` with the discovery override enabled | Inspection fails and setup stays blocked |

Remove each fixture safely before the next case and verify the unused control
again. Record the serial, PCI mapping, driver, host mount table, swap, holders,
sentinel checksums and probe output before and after each run. Keep the
fixtures quiescent when comparing checksums.

Separately exercise F29 end to end on clean disposable controllers. Provision
and remount on each backend, restart the agent with an existing volume and
check that missing RPC inventory blocks writes after a full agent restart.
Run F17 with only the target process interrupted. Check SPDK RPC
claim flags, store ownership, original allocation identity and data on recovery.
With a lab fault injected between preflight and postflight, verify `TerminalDevicePostflightFailed`, no storage
or export calls and no automatic second bind. Save the partition, device and
claim UIDs, driver and backend traces with the before/after checksums. The
read-only probe alone cannot establish these end-to-end results.

## P0-02 allocation recovery checks

Run the standard host suite on amd64 Linux, including the CSI tests. Run
the F27 cases separately when diagnosing a failure.

```bash
make test
go test -count=1 -race -run F27 ./internal/agent/...
go test -count=1 ./internal/controller -run TestControllers -ginkgo.label-filter=F27
```

Use the guarded three-node lab exclusively for the hardware cases. Deploy
the updated CRDs and agent from the same revision. Verify the lab endpoint,
nodes, disposable serials, kernel tools and SPDK version before the run.
The following command resets the disposable lab and runs its normal suite
with extra F27 steps in both CSI persistence cases.

```bash
DISTORT_F27=1 make test-env-all
```

For each backend the test syncs a 4 MiB random file, records its SHA-256,
filesystem UUID and allocation status, then deletes the consumer Pod. After
detach it disables the kernel target namespace or removes the SPDK runtime
subsystem. It waits for repair, remounts the volume and compares the original
UID, allocation fields, filesystem UUID and checksum. Save the F27 log lines
and backend traces. Re-run F4 and F5 on clean fixtures and focus F17 separately
for target-process recovery.

```bash
make test-e2e E2E_ARGS='-ginkgo.label-filter=F4'
make test-e2e E2E_ARGS='-ginkgo.label-filter=F5'
make test-e2e E2E_ARGS='-ginkgo.label-filter=F17'
```

**Additional fault testing requires a separate disposable fixture.** Keep
the original virtual media intact. After syncing and detaching a consumer,
make only its backing media unavailable, or inject a read failure. Confirm
that new access is refused and no wipe, label, store creation, volume
creation or replacement export occurs. Restore the original media and verify
the original filesystem UUID, backend IDs and checksums. Repeat with a
renumbered Linux controller, delayed SPDK metadata examination, an interrupted
create and an interrupted status write. Verify that direct `blkid` probes
return the GPT disk and partition UUIDs for blank and formatted partitions,
and that the pinned SPDK RPCs report the store UUID and lvol ownership.
Capture the commands, API conditions, backend calls and data hashes for
each case. The automated runtime interruption does not remove any media.

## P0-03 reuse isolation checks

Run the native host checks on amd64 Linux, including the complete CSI suite.

```bash
make test
make test-race
go test -count=1 -race -run 'F26|F27' ./internal/agent/...
go test -count=1 ./internal/controller -run TestControllers -ginkgo.label-filter=F26
```

The standalone callback tests use an in-memory bdev and the pinned SPDK
v26.01 headers. Set `SPDK_SOURCE` to a configured checkout with
`include/spdk/config.h`. The test uses no devices or SPDK libraries.

```bash
f26_dir=$(mktemp -d)
cc -I"$SPDK_SOURCE/include" -fsanitize=address,undefined \
  test/spdk/initialize_test.c -o "$f26_dir/initialize_test"
"$f26_dir/initialize_test"
```

### Disposable Linux lab

Use only the guarded three-node Vagrant/K3s lab. The reset destroys lab
storage. Start with clean 1 GiB namespace fixtures. Build the image from
this revision with the updated SPDK target and install the matching CRDs.
Leave `TEST_ENV_SKIP_IMAGE_BUILD` unset. Confirm that the kernel and SPDK
agents use the new image. On SPDK, check that `rpc_get_methods` lists
`distort_lvol_initialize` after target startup.

```bash
make test-env-reset
make test-env-deploy
make test-env-smoke
DISTORT_F26=1 make test-e2e E2E_ARGS='-test.timeout=60m -ginkgo.label-filter=F26'
```

F26 extends F3 with immediate PVC binding. Confirm both backend specs run
without skips. Each uses a 432 MiB source A, an adjacent 400 MiB volume B
and a 432 or 352 MiB replacement C. A receives a marker file and 300 MiB
of random data. B remains mounted while A is deleted and C is provisioned.
Before any consumer can format C, the test checks its full logical range
for zeros. It compares GPT offsets and lengths on Linux. For thick SPDK
lvols it verifies the store identity and calculates a lower bound on reuse
from A + B + C minus the store capacity. This establishes overlap without
assuming contiguous SPDK cluster numbers. The test checks ext4 and XFS,
same and changed filesystem types, absence of the old files, and B and C
checksums after detach and remount. Save the F26 output and agent logs.

### Interruption and recovery evidence

Repeat on separate, clean lab fixtures for each backend. Capture partition
status changes, target state, host access, storage identities and timestamps.

1. Slow the virtual disk and interrupt the provider agent during
   `Initializing`. Confirm that no target or authorized attachment appears.
   Restart with the same media and controller binding. Check that the same
   allocation is fully verified before publication. If the controller guard
   cannot establish ownership, verify that the volume stays inaccessible
   and investigate the binding. Never bypass the guard.
2. Repeat with I/O failure, cancellation, a delayed status response and a PVC
   deletion during the pass. Check that deletion retains the reservation
   until the writer has stopped and cleanup is complete. Confirm no adjacent
   partition or second namespace changes. Measure the pass duration and
   ensure that CSI retries do not start concurrent passes.
3. After writing and syncing C, record its filesystem UUID and checksums.
   Detach the consumer, restart the provider, then remount. Verify the same
   identifiers, duration, B and C checksums, and no new initialization.
   Run the [F27 export recovery checks](#p0-02-allocation-recovery-checks)
   on a clean lab as well. A successful remount alone does not establish
   that the original bytes were cleared before formatting.

## P0-04 exact export identity checks

Run the F28 host regressions without a cluster or physical devices.

```bash
go test -count=1 -race -run '^TestF28' ./internal/agent/plugins ./internal/csi
```

The tests simulate RPC failures and lost replies, record target mutations
and construct Linux namespace layouts in temporary directories. A missing
listener can be restored on a verified namespace with access disabled.
An empty subsystem left after interrupted creation requires operator review.
Do not delete a conflicting subsystem to make the check pass.

For live evidence, use only the guarded three-node lab. Repeat the
[F27 recovery exercise](#p0-02-allocation-recovery-checks) and retain the
following observations before interruption and after remount.

1. On the provider, capture redacted SPDK 26.01 `nvmf_get_subsystems`,
   `bdev_get_bdevs` and `bdev_lvol_get_lvstores` results. Match the partition's
   NQN, lvol UUID, store UUID, base bdev and capacity. Require one namespace
   at NSID 1, one expected RDMA listener and only the attached host.
2. On each backend's consumer, compare `nvme list-subsys -o json` with
   `/sys/class/nvme/<controller>/subsysnqn`. Follow the block device's
   `device` link to that controller or the subsystem containing it. Verify
   `/sys/class/block/<device>/nsid` is 1 and compare `dev` with the mounted
   device's major and minor numbers. Retain the filesystem UUID and hashes.
3. Use a separate disposable SPDK fixture with no consumer for NSID 2,
   an extra namespace and a conflicting listener. Record RPC traces and
   attachment status. Require refusal before host authorization, with no
   subsystem deletion. On an ambiguous consumer mapping, confirm no
   filesystem probe, format or mount ran.

## P0-05 conditional deletion checks

Run `make test` and `make test-race` on the host. For a verbose trace with
independent clients against a temporary API server and etcd, use the
envtest binaries installed by Make.

```bash
KUBEBUILDER_ASSETS="$(bin/setup-envtest use 1.35 --bin-dir "$PWD/bin" -p path)" \
  go test -count=1 -race -v ./internal/csi ./internal/agent \
  -run '^Test(F30|F31|ControllerAttachment|ControllerUnpublish|VolumeIdentityAndDeletion|DeleteVolume|LegacyDeleteVolume)'
```

Confirm that `TestF30F31ConditionalDelete/envtest` ran. Without the assets
variable, that subtest skips. Compare the original UID and resource version
in each delete with the competing write and the survivor. Withdrawing
force-detach must prevent takeover even when the UID stays the same.
If the grant wins, deletion must conflict. If deletion wins, the agent must
fail to reserve the partition. Inspect the replacement's finalizers and
status and verify that the old attachment waiter finishes.

Envtest does not exercise owner garbage collection, sidecars or storage
hardware. In the guarded lab, repeat F4 and the attachment fencing exercise
on disposable volumes. Check that pending attachments without grants are
collected after partition deletion, that no new ACL appears on a terminating
volume and that a replacement retains its data and host access.

## P0-06 claim drain checks

After `make test` installs the envtest assets, run the focused F32 tests.

```bash
go test -count=1 -race -v ./internal/agent ./internal/agent/plugins ./internal/csi -run '^TestF32'
KUBEBUILDER_ASSETS="$(bin/setup-envtest use 1.35 --bin-dir "$PWD/bin" -p path)" \
  go test -count=1 -v ./internal/controller -run '^TestControllers$' -ginkgo.label-filter=F32 -ginkgo.v
```

Both envtest specs should pass. Compare the timestamped claim, attachment
and partition transitions. The tests drive reconcilers with independent API
clients, simulate provider state and lose two replies after mutations. They
also cover a missing claim and a new claim with the old name. The plugin
tests use local RPC, GPT and configfs fixtures.

In the guarded three-node lab only, repeat on disposable kernel and SPDK
volumes. Use two namespaces on one claim. Save each volume's identity and
the checksum of a stable file on the sibling. While a Pod writes to the
first volume, request claim deletion without waiting. Verify continued I/O,
unchanged host access and rejection of a competing publish. Stop the Pod,
wait for detach and delete its PVC. Verify the sibling checksum and access
before draining it. Repeat with concurrent namespace deletion and a temporary
provider agent outage.

Record UTC timestamps, UIDs, conditions, finalizers and provider inventory.
Confirm that the original host loses access before attachment release,
the exact export and backing allocation disappear before partition release,
and the device stays claimed until the last partition is gone. Restore the
agent and verify eventual cleanup without removing finalizers. Follow the
[drain procedure](/using/#draining-a-device-claim) if progress stops.

## P0-07 cold SPDK cleanup checks

Run `make test` first to install envtest. The focused F33 checks use fake
hardware, scripted SPDK commands and the local Kubernetes API server.

```bash
go test -count=1 -race -v ./internal/agent ./internal/agent/plugins -run '^TestF33'
KUBEBUILDER_ASSETS="$(bin/setup-envtest use 1.35 --bin-dir "$PWD/bin" -p path)" \
  go test -count=1 -v ./internal/controller -run '^TestControllers$' -ginkgo.label-filter=F33 -ginkgo.v
```

Check that an unloaded or changed store blocks cleanup. Compare the RPC
trace with the original UUIDs. The simulated deletion with a sibling
must issue a single attach, unexport and lvol delete despite lost replies.
The restart test also interrupts finalizer release after verification.
The envtest case checks that a 65 MiB request reserves 68 MiB throughout
termination and that capacity updates preserve the binding fingerprint.

### Disposable lab checks for F33

Use the isolated three-node lab with disposable data only. Install the
[updated device CRD](/using/#spdk-cleanup-after-a-restart) first.

1. Provision a single SPDK volume on a provider with no other volumes.
   Record the device and claim UIDs, driver, binding fingerprint, serial,
   PCI address, base bdev, store UUID, lvol UUID, alias, NQN and free bytes.
   Capture `bdev_lvol_get_lvstores`, `bdev_get_bdevs` and `nvmf_get_subsystems`.
2. Drain the consumer, stop the test target and request deletion before
   export health recovery can restart it. Use timestamped logs to confirm
   that cleanup started the target. Repeat after restarting the provider
   agent on the same host boot. Verify no driver setup, allocation, export
   creation or new grant during cleanup.
3. Repeat with a sibling volume. Save a stable file checksum before the
   interruption. After recovery, independently reload the original store
   under exclusive lab control. Confirm the same parent and sibling UUIDs,
   the original checksum and absence of the deleted lvol and export.
   Verify there are no leaked attachments and capacity was released once.
4. Withhold inventory temporarily. Verify that finalizers and reserved
   bytes remain until it recovers. Preserve evidence and investigate
   changed identities. Never reset a driver to guess the controller.

Repeat the existing F5 and F17 checks on clean lab fixtures.

```bash
make test-e2e E2E_ARGS='-ginkgo.label-filter=F5'
make test-e2e E2E_ARGS='-ginkgo.label-filter=F17'
```

## P0-08 backend and capacity checks

Run `make test` first to install envtest. Both checks run without a cluster.

```bash
go test -count=1 -race -v ./internal/agent -run '^TestF34F37'
go test -count=1 -race -v ./internal/controller -run '^TestControllers$' -ginkgo.no-color -ginkgo.v -ginkgo.label-filter='F34 || F37'
```

The controller selection runs 13 specs. Look for two independent clients
reading the same empty device before either writes. Each order of SPDK and
kernel must leave only the first backend authorized. Two 700 MiB requests
on 1 GiB must leave one entry. Check the UID, backend, bytes and device
version after each result. A 65 MiB request must keep exactly 68 MiB through
lost replies, retries and finalizer cleanup. The agent fixtures also remove
a reservation during preflight and require zero setup calls.

### Disposable lab checks for F34 and F37

1. Use the guarded three-node lab and a clean candidate with the
   [updated CRDs](/using/#upgrading-allocation-recovery). Save device,
   partition and claim UIDs, resource versions, driver state and actual
   allocatable bytes. Keep inventory and RDMA heartbeats fresh while
   delaying provider setup.
2. Race two backend choices on a fresh controller in both orders, resetting
   only the disposable fixture between runs. Check that the losing request
   cannot reach driver setup. Repeat with failed and terminating partitions.
3. Exercise independent manager processes during leadership handoff. Request
   two volumes that each fit but whose rounded sum exceeds capacity. Trace
   the device, assignment, authorization and backend calls across each write.
   Verify one winner and no transient overcommit or duplicate reservation.
4. Interrupt cleanup, check sibling data and confirm bytes remain charged
   until finalizer completion. Check that the last SPDK deletion retains
   the binding. Record image IDs and manager logs with the storage inventory.

These are manual hardware checks. The F34 and F37 labels select host specs.

## P0-09 staging mount checks

Run the CSI regressions for F35 and the earlier capability, rollback and
mount checks (F10–F12) without a cluster.

```bash
go test -count=1 -race -v -run '^Test(F35|Node|Staging|Published|MountInfo|ExistingMount|F28Stage|NVMeConnect|IsMountPoint)' ./internal/csi
```

The fixtures exercise namespace lookup, mount replacement, conflicting
node operations, cancellation and restarts. A missing or mismatched
stage must return `FailedPrecondition` before any bind is attempted.

### Private Linux mount test

Run this separate test as an unprivileged user on a Linux host that
allows private user and mount namespaces. It uses `unshare` and tmpfs.
The normal suite does not enable the `mounttest` build tag.

```bash
go test -count=1 -tags=mounttest -exec 'unshare --user --map-root-user --mount --propagation private' -v ./internal/csi -run '^TestF35PrivateMountNamespace$'
```

The test substitutes the NVMe lookup and exercises the Linux mount
operations directly. Check that writable binds accept writes, read-only
binds return `EROFS`, retries reuse the existing target, and rollback
preserves a replacement filesystem. Removing the stage after cloning
must leave the underlying sentinel unchanged. If namespaces are blocked,
record the limitation and keep the isolation flags in place.

### Disposable lab checks for F35

1. In the guarded lab, use a disposable volume and save a file checksum.
   Capture the handle, NQN, namespace, device number and mount IDs from
   the host and CSI node plugin. Keep a second consumer mount for comparison.
2. With the test workload stopped, remove only its staging mount while
   retaining the directory. Place a sentinel in the exposed directory.
   Request publication to a new target and require `FailedPrecondition`.
   Inspect host and Pod mount tables. No bind or new host file may appear.
3. Restage and verify the checksum and sentinel separately. Repeat writable
   and read-only publication across a CSI node restart. Confirm the sibling
   remains usable and that unstage waits for the last bind to be removed.
   Repeat for ext4 and XFS on both SPDK and kernel targets.

## P0-10 single-writer takeover

Run the host checks after `make test` has installed envtest assets.

```bash
KUBEBUILDER_ASSETS="$(bin/setup-envtest use 1.35 --bin-dir "$PWD/bin" -p path)"
export KUBEBUILDER_ASSETS
go test -count=1 -race -v -run '^TestF(36|32KernelRevocation|28SPDKHostAccess)' ./internal/agent/... ./internal/csi
```

Check that `TestF36TakeoverBarrier` passed. Two clients use a real API
server and etcd. The provider acknowledgement is simulated. The other
tests use a fake agent environment, temporary configfs trees and scripted
SPDK replies. An outstanding session, unverified queue or failed removal
must block B. A duplicate request must preserve the correct owner.

### Guarded takeover experiments

**Only in the disposable three-node lab.** These cases deliberately
keep A writing during controlled revocation. Operational takeover still
requires [prior administrator fencing](/using/#single-writer-access-and-forced-takeover).
Use a matching candidate image and a fresh fixture for each backend. Verify
the device serial and smoke checks before each run. Run
`make test-e2e-regression FINDING=F25` for SPDK or
`make test-e2e-regression FINDING=F36` for kernel.

1. Capture the observer sequence, API events and target logs. A syncs
   numbered records and provides a checksum. The competing request must
   fail while A can still write.
2. The test installs `test.distort.io/observe-revocation` on A with the
   fault injection. This extra finalizer blocks B even after the agent
   releases its own finalizer. Inspect the provider's closed SPDK ACL,
   controllers and queue pairs or the absence of the old kernel subsystem.
3. Require a positive I/O error and explicit NVMe reconnect rejection.
   A timeout, missing process, generic command error or read-only filesystem
   is inconclusive. The test must stop with the barrier held. Save the
   evidence and reset the disposable fixture. Never strip finalizers.
4. Only after A's Pod has been removed can the observer release the barrier.
   Require a distinct B UID and ID, exclusive access, original media and
   filesystem IDs, matching records and a synced B write. Verify detach
   and inspect the provider after partition cleanup.
5. Separately repeat with delayed revocation, lost replies and provider
   restarts. Deliver a delayed A unpublish after B is ready. Remount B and
   verify both sets of records against the independent checksums. These
   fault variations still require manual orchestration.

## P0-11 recovery checks

After `make test`, run the host cases without a cluster.

```bash
KUBEBUILDER_ASSETS="$(bin/setup-envtest use 1.35 --bin-dir "$PWD/bin" -p path)"
export KUBEBUILDER_ASSETS
go test -count=1 -race -v -run '^TestF(44|50)' ./internal/agent ./internal/csi ./internal/recovery ./cmd/distort-recovery
go test -count=1 -v ./internal/controller -run '^TestControllers$' -ginkgo.v -ginkgo.label-filter=F50
```

Require both backend subtests of `TestF44RecoverAcknowledgedWrites`,
`TestF44ProviderOutage`, the F50 snapshot and decoder tests and one F50
controller spec. The agent uses temporary files, in-memory receipts and
simulated hardware. Envtest exercises placement and replacement UIDs with
synthetic media. These runs cannot establish durability across power loss.

### Guarded recovery experiments

**Manual, disposable three-node lab only.** Review the [recovery runbook](/recovery/)
with the storage and control-plane owners before the first experiment.
Confirm the serial, candidate image and smoke checks on a fresh fixture
for each row and backend. Keep the lab isolated from real storage.

1. For F44, provision two volumes on one provider. From a remote consumer,
   append checksummed records tagged with partition UID and sequence. Sync
   each record. Have an observer outside the lab durably record each
   successful acknowledgement and its digest. Capture the identities in
   the runbook and a clean baseline for both volumes.
2. Interrupt one component at a time during writes, during restoration of
   the export and during cleanup. For cleanup, detach and delete only a
   disposable third volume. Preserve the two witnesses. Set a deadline
   before each fault, observe past the 45-second heartbeat window for a
   stopped reporter and record blocked, retried and failed operations.

| Fault | Evidence to collect before restoring the original provider |
|---|---|
| Stop the SPDK target or interrupt the kernel export | Target logs, namespace and listener state, host policy and agent retry conditions |
| Stop the provider agent | Last heartbeat, attachment UID and observations before and after expiry |
| Halt the provider VM | API events, outstanding syncs, driver and boot identity on return |
| Isolate the storage link while preserving management | RDMA conditions, consumer errors, outstanding sessions and reconnect attempts |

3. Require no replacement, format, second writer, false success, premature
   finalizer removal or released reservation during uncertainty. A fresh
   heartbeat cannot prove that I/O succeeded. Capture API state, logs and
   timings before intervening. Keep fences in place on ambiguous identity.
4. Restore the original component. Verify physical and export identities,
   ownership, both filesystem UUIDs, reservation totals and the cleanup
   result. Check filesystem integrity on a copy. Remount and verify every
   acknowledged record on its own volume against the independent log.
   Report unacknowledged writes separately. Repeat verification and save
   elapsed recovery time, manual steps and diagnostics before any reset.
5. For F50 use a separate isolated control-plane and media copy. Follow the
   runbook for a consistent restore and then independent stale cases with
   an extra allocation, a deleted volume, same-name replacement, missing
   store, stale claim and conflicting reservation. Compare twice while
   frozen. Require quarantine before mutation in each stale case. Rehearse
   rollback while stopped. For the consistent case verify original data,
   exclusive access and capacity after controlled return. Preserve both
   inventories, reports, decisions, checksums and unresolved items.

## P1-01 kernel port ownership

Run the B13 checks from the repository root on Linux. They use temporary
configfs trees and a fake API client. No cluster or real device is required.

```bash
go test -count=1 -race -v -run '^(TestB13|TestKernelExport|TestF32Kernel|TestF36Kernel|TestExportObservation)' ./internal/agent/...
go test -count=50 -race -run '^TestB13' ./internal/agent/...
```

Check both packages for selected passes. Require the peer lookup to reject
a replacement UID. Competing IPv4 and IPv6 creators must leave one complete
listener. Conflicting requests must leave sibling links, host grants and
namespace paths unchanged. Retrying after a partial setup must preserve
the incomplete listener for review. A verified missing link must recover
on a compatible port. Include the older F32 and F36 cases to catch detach
and takeover regressions.

### Guarded B13 checks

**Pending, disposable Vagrant/K3s lab only.** Use synthetic data, a matching
candidate and successful smoke checks. Keep port 1 isolated from real
workloads. These are manual cases. A Go test filter cannot run them.

1. Establish two kernel exports on the same provider. Repeat across physical
   controller identities when the fixture provides two disposable disks.
   Mount remotely and sync numbered records on each. From an independent
   observer record checksums, timestamps, NVMe sessions and all four port
   attributes, links, host ACLs, namespace mappings and attachment IDs.
2. With the sibling still writing, exercise a conflicting export request
   using a controlled lab fixture. Confirm the conflict reaches the kernel
   backend. A request rejected earlier by CSI provides no port evidence.
   Observe continuously for link removals, failed writes or reconnects.
   Preserve the original live endpoint throughout the test.
3. Restart the agent, retry the conflicting request and check the same
   evidence again. Exercise a missing link on a quiesced volume and then
   detach and remove only that volume. The sibling must stay connected.
   Remount the sibling and verify every acknowledged record.
4. Use a separate clean fixture with a test-owned unrelated subsystem,
   then an incomplete listener. Require refusal without any changes to
   the fixture. Record logs and conditions. Stop on any ambiguous identity
   or unexpected mutation, preserve evidence and reset only the disposable
   lab. Follow the [port conflict guidance](/using/#kernel-listener-conflicts).

## P1-02 inventory publication

Run `make test` first to install envtest assets. These checks use a fake
API client, temporary process fixtures, simulated targets and an isolated
API server with etcd. They require no cluster or host storage access.

```bash
go test -count=1 -race -v -run '^Test(B22|B23|Reporter|F29Reporter|F29Collision|F30AgentSerializesGrants|F44)' ./internal/agent ./internal/csi
go test -count=10 -race -run '^Test(B22|B23)' ./internal/agent
KUBEBUILDER_ASSETS="$(bin/setup-envtest use 1.35 --bin-dir "$PWD/bin" -p path)" \
  go test -count=1 -v ./internal/controller -run '^TestControllers$' -ginkgo.no-color -ginkgo.v -ginkgo.label-filter=B22
```

Confirm all eight device and list failures degrade the aggregate while
healthy discovery sources remain true. A retry must recover without losing
a claim. A stopped SPDK daemon and failed inspection must give different
results. Check both simulated backends and the CSI outage cases. A failed
report before a grant must prevent access. A failure during a grant must
prevent acknowledgment. Confirm the six B22 controller specs ran, including
the stale-generation placement case and the heartbeat update race.

### Guarded inventory checks

**Pending in the disposable Vagrant/K3s lab.** Use a matching development
build and synthetic volumes. Record the image ID, resource versions, node
generation, conditions, heartbeat times, claims, reservations and attachment
IDs before and after each step.

1. With one remote consumer writing numbered records, use a lab fixture to
   interrupt a device status write for one provider while allowing node
   status writes. Confirm `NVMePublicationFailed` with healthy sources.
   Check that a new request restricted to that provider gains no placement
   or access. Restore writes and observe a complete report and one grant.
2. Separately stop reporting for longer than 45 seconds. Check that readers
   refuse stale observations and that the manager records `StaleHeartbeat`
   on reconciliation. Restart reporting and verify recovery on the original
   endpoint with the same owners and reservations.
3. Compare `status.activeExports` with assigned, non-deleting partitions
   marked `Exported`. Independently capture target state, host access,
   consumer sessions and acknowledged record checksums across both faults.
   Retain discrepancies and logs before teardown. Repeat for both backends.

## Manual end-to-end test

This exercise claims a discovered device, dynamically provisions a volume, writes data, recreates the consumer Pod, and verifies persistence. It uses the kernel target backend; replace `kernel` with `spdk` only after resetting the lab because a physical controller cannot safely switch backends while allocations exist.

### 1. Create a test namespace and choose a device

```bash
export KUBECONFIG="$PWD/kubeconfig.yaml"
kubectl create namespace distort-test --dry-run=client -o yaml | kubectl apply -f -
kubectl get nvmedevices \
  -o custom-columns=NAME:.metadata.name,NODE:.spec.nodeName,SERIAL:.spec.serialNumber,STATE:.status.state,CAPACITY:.spec.totalCapacity
```

Copy the serial number of one `Available` device into the following manifest:

```bash
DEVICE_SERIAL='SN-distort-worker-1'

sed "s/DEVICE_SERIAL/$DEVICE_SERIAL/" <<'EOF' | kubectl apply -f -
apiVersion: storage.distort.io/v1alpha1
kind: NVMeDeviceClaim
metadata:
  name: manual-device
  namespace: distort-test
spec:
  serialNumber: DEVICE_SERIAL
EOF

kubectl wait -n distort-test nvmedeviceclaim/manual-device \
  --for=jsonpath='{.status.active}'=true --timeout=120s
```

### 2. Create a StorageClass, PVC, and consumer Pod

```bash
kubectl apply -f - <<'EOF'
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: distort-manual-kernel
provisioner: storage.distort.io
volumeBindingMode: WaitForFirstConsumer
parameters:
  target-backend: kernel
  volume-manager: partition
  filesystem: ext4
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: manual-volume
  namespace: distort-test
spec:
  accessModes:
    - ReadWriteOnce
  resources:
    requests:
      storage: 500Mi
  storageClassName: distort-manual-kernel
---
apiVersion: v1
kind: Pod
metadata:
  name: manual-consumer
  namespace: distort-test
spec:
  containers:
    - name: shell
      image: busybox:1.36
      command: ["sh", "-c", "sleep 3600"]
      volumeMounts:
        - name: data
          mountPath: /data
  volumes:
    - name: data
      persistentVolumeClaim:
        claimName: manual-volume
EOF

kubectl wait -n distort-test pod/manual-consumer \
  --for=condition=Ready --timeout=180s
kubectl get -n distort-test pvc,pod,nvmedeviceclaim,nvmepartition -o wide
```

If the Pod does not become ready, inspect events before changing anything:

```bash
kubectl describe -n distort-test pvc/manual-volume
kubectl describe -n distort-test pod/manual-consumer
kubectl get events -n distort-test --sort-by=.lastTimestamp
make test-env-logs
```

### 3. Verify data survives Pod recreation

```bash
kubectl exec -n distort-test manual-consumer -- \
  sh -c 'echo distort-local-lab > /data/proof.txt && sync'

kubectl delete pod -n distort-test manual-consumer --wait=true

kubectl apply -f - <<'EOF'
apiVersion: v1
kind: Pod
metadata:
  name: manual-consumer
  namespace: distort-test
spec:
  containers:
    - name: shell
      image: busybox:1.36
      command: ["sh", "-c", "sleep 3600"]
      volumeMounts:
        - name: data
          mountPath: /data
  volumes:
    - name: data
      persistentVolumeClaim:
        claimName: manual-volume
EOF

kubectl wait -n distort-test pod/manual-consumer \
  --for=condition=Ready --timeout=180s
kubectl exec -n distort-test manual-consumer -- cat /data/proof.txt
```

The final command must print `distort-local-lab`.

### 4. Clean up the manual test

Delete the consumer before the claim so CSI can unstage and unpublish the volume normally:

```bash
kubectl delete pod -n distort-test manual-consumer --wait=true
kubectl delete pvc -n distort-test manual-volume --wait=true --timeout=180s
kubectl delete nvmedeviceclaim -n distort-test manual-device --wait=true --timeout=120s
kubectl delete storageclass distort-manual-kernel
kubectl delete namespace distort-test
```

Then confirm that no allocation remains:

```bash
kubectl get nvmedeviceclaims,nvmepartitions -A
kubectl get nvmedevices,rdmastoragenodes -o wide
```

## Diagnostics and recovery

```bash
# Recent logs for all DISTORT containers
make test-env-logs

# Shell into a storage node
make test-env-ssh NODE=distort-worker-1

# Vagrant and Kubernetes status
make test-env-status
```

Useful node-level checks after opening the VM shell are:

```bash
sudo nvme list
rdma link
sudo systemctl status rdma-link
sudo lsblk
sudo dmesg --level=err,warn | tail -n 100
```

When debugging SPDK, first identify the agent Pod on the provider node:

```bash
AGENT_POD=$(kubectl get pod -n distort-system \
  -l app.kubernetes.io/component=agent \
  --field-selector spec.nodeName=distort-worker-1 \
  -o jsonpath='{.items[0].metadata.name}')

kubectl exec -n distort-system "$AGENT_POD" -- \
  /opt/spdk/scripts/rpc.py bdev_get_bdevs
kubectl exec -n distort-system "$AGENT_POD" -- \
  /opt/spdk/scripts/rpc.py nvmf_get_subsystems
```

Stop and start the persistent VMs without deleting them:

```bash
cd vagrant
vagrant halt
vagrant up
cd ..
make get-kubeconfig
make test-env-status
```

Destroy the lab only when you want to reclaim its virtual disks and VM state:

```bash
make test-env-destroy
```

The destroy target permanently removes the three lab VMs and their virtual NVMe contents. The next `make test-env-up` performs full provisioning again.

## Test strategy for the review backlog

Use three levels while implementing items from the [review findings](/review-findings/):

- Unit/envtest: validation, reconciliation, idempotency, conflicts, malformed objects, and injected command failures. Run with `make test`.
- Focused Vagrant E2E: one backend or recovery sequence using `E2E_ARGS` while preserving the cluster.
- Full Vagrant E2E: both target backends, cross-node mounting, deletion, restart, and persistence using `make test-e2e`.

Keep destructive media, VFIO, SPDK, and NVMe-oF assertions in the isolated Vagrant suite. Envtest provides a real API server and etcd but does not provide kubelets, CSI mounting, host devices, RDMA, or SPDK.

## Validation history

On 22 December 2026, the Linux host checks through P0-11 passed, including
the focused controller and CSI envtest cases. The new hardware scenarios
remain open. The older lab runs below and in the [test history](/testing/#historical-lab-results)
predate the remediation work.

On 2026-08-17, the measured profile was 3072 MiB RAM for the master, 1280 MiB for each worker, two CPUs per VM, and 128 × 2 MiB hugepages per node. Helm revision 6 was healthy on three Ready nodes. A clean reset and full run passed eight green specs, failed none, and skipped four quarantined findings. The lab used iobuf pools `4096`/`256`, RDMA SRQ depth `128`, and host-managed hugepages; these are constrained functional-lab settings, not production sizing recommendations.
