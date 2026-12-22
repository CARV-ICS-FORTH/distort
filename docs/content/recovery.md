---
title: "Recovery before restarting DISTORT"
description: "Check frozen Kubernetes metadata and independently observed NVMe storage before resuming reconciliation."
type: "page"
---

**Experimental procedure for F44 and F50.** Use synthetic data in the
[isolated lab](/local-testing/) for live rehearsals. Have the storage and
control-plane owners review the freeze, restore and rollback plan before
any live experiment. The offline checks can run on a host without a cluster.
There is no automatic failover, adoption or recovery from device loss.

## Freeze and preserve evidence

1. Stop new PVCs, publish requests, deletes and workload restarts. Stop
   automation that could restart workloads, managers, CSI sidecars, agents
   or reconcilers. Record the deployed versions and pending operations.
   Stop application writes and record their last successful syncs outside
   the failure domain. Fence **every** consumer independently. Prove that
   sessions and reconnects are blocked. API silence alone proves nothing.
2. Keep the manager, agents, CSI controller, node services and garbage
   collection quiescent during restoration. Isolate the restored control
   plane before booting it. Restored Deployments and DaemonSets can start
   without operator intervention. If isolation cannot be guaranteed, stop.
   Capture the target mapping and sessions before shutting down a userspace
   target. Its volatile configuration may disappear.
3. Save a consistent control-plane backup and two identical inventory reads
   around it. Record the backup ID, UTC interval, volume UIDs, provider
   serials and PCI addresses, original node and boot IDs, claim refs,
   reservation bytes, PV and PVC UIDs, attachment IDs, host NQNs and
   filesystem UUIDs. Keep these records, manifests and independent hashes
   off-cluster with restrictive permissions. Keep credentials out of Git.
4. Inventory all media read-only, including allocations with no obvious
   owner. Use a storage-owner-approved offline copy if inspection would
   start a target, change a driver, import a store or replay a journal.
   Missing media, an unreadable store or an uncertain mapping requires
   quarantine. Never format, wipe, initialize, force-delete, remove
   finalizers or edit identity fields to make the inventory match.

## Restore under isolation

Restore only into a separate disposable control plane with the matching
schemas and controller versions. Follow the backup system's reviewed
restoration procedure. Keep the original snapshot and the isolated media
unchanged for rollback. Recreating YAML can assign different UIDs.
Never connect both control planes to the same storage.

Compare the trusted capture to a fresh read of restored objects and
independently observed media. Include allocations created after backup,
deleted volumes, same-name replacements, orphan stores and stale claims.
A disagreement blocks the entire affected controller and every sibling.
If a controller cannot be isolated individually, keep the deployment stopped.

## Offline inventory check

Build from the same revision as the schemas used for the capture. Run
from the repository root on an isolated host. Keep both inputs immutable
and save the report outside the restore environment.

```bash
go build -o bin/distort-recovery ./cmd/distort-recovery
bin/distort-recovery backup.json restored.json > review.json
```

Each file contains one JSON object. See
`internal/recovery/testdata/kernel.json` in the repository for a synthetic
example. Supply every array, using `[]` for a verified empty collection.

| Field | Required contents |
|---|---|
| `Devices`, `Claims`, `Partitions`, `Attachments` | Full JSON `.items` arrays for all NVMeDevices, NVMeDeviceClaims, NVMePartitions and NVMeVolumeAttachments across all namespaces. Preserve metadata, spec and status. |
| `PVs` | All PersistentVolumes with `.spec.csi.driver == "storage.distort.io"`. Verify each claim reference separately against its PVC and check workload bindings. |
| `Media` | One independent observation per allocation. Include `Node`, `Serial`, `PCIAddress`, `FilesystemUUID`, `SHA256` and the `Allocation` object below. Use a hex digest of the same frozen data on both reads. Keep the per-record sync log separately. |
| `StoreUUIDs` | Every observed SPDK store UUID, including empty and unclaimed stores. |
| `Unknown` | Strings describing anything unclassified, missing or unreadable, including unmapped disks, namespaces or targets. Any entry blocks return. |
| `Complete` | Set to `true` only after independently establishing coverage of every provider and every object. |

For `Allocation`, record `VolumeName`, `BackendVolumeID` and integer
`CapacityBytes`. For kernel add `DiskUUID`, `PartitionUUID`, `StartBytes`
and inclusive `EndBytes`. For SPDK add `BaseBdev`, `VolumeStoreName`,
`VolumeStoreUUID` and `VolumeUUID`. Never derive the observation from
partition status. Verify the backend path, GPT label or lvol name, and
the mapping to the physical controller independently.

- Exit 0 (`review`) means the supplied inventories agree and pass the
  consistency checks. It still requires operator review.
- Exit 1 (`quarantine`) lists discrepancies in `Problems`. Hold the freeze.
- Exit 2 indicates a usage, file or JSON error. Keep the freeze for any
  nonzero exit, interruption or missing report.

The command has no cluster or storage client. It compares typed objects
by identity, ignoring top-level resource versions and managed fields.
It deliberately flags even potentially benign changes, legacy or
unfinished allocations and missing evidence. It cannot prove the capture
was exhaustive or trustworthy, inspect PVCs, sessions or boot state, apply
fences, or detect changes after capture. Recheck those independently.
Repeating a comparison on unchanged input should yield the same report.

## Controlled return and rollback

1. Review every difference with both owners. Record decisions against
   immutable identifiers. Unmatched media needs a separate reviewed
   adoption or data recovery plan. The checker only reports discrepancies.
2. Once the entire inventory agrees, keep workloads and provisioning
   frozen. Confirm the original provider, driver binding, namespace,
   endpoint and exclusive access policy. A reboot invalidates same-boot
   SPDK evidence. Verify the original physical identity again. Preserve
   fences if that cannot be done without a driver transition.
3. Rehearse on an isolated copy with one verified provider. Re-enable
   reconciliation only when all objects visible to it are safe to reconcile.
   Verify each reservation and total free capacity before permitting new
   placement. Confirm fresh node and inventory conditions, export mapping,
   owner UID and attachment readiness. Admit one verified consumer at a time.
   Keep every other initiator fenced.
4. Verify filesystem integrity on a copy, then verify every acknowledged
   record, adjacent volume and checksum from a fresh consumer mount.
   Recheck capacity and access, repeat verification, then resume workloads
   and provisioning in stages. Save elapsed recovery time and manual steps.
5. On any failure stop admission, fence consumers again and return all
   reconcilers to the frozen state. Retain the failed inventory, receipts
   and diagnostics. Revert the isolated control plane and media together to
   the preserved consistent pair, then repeat the comparison. Never roll
   back metadata alone over newer media. Unresolved differences stay
   quarantined. Record who made the decision and what evidence is missing.
