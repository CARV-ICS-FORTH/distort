package plugins

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

const f27Bytes int64 = 64 << 20

func TestF27KernelInspectionAndDeletion(t *testing.T) {
	const renumber = "renumber"
	const missing = "missing"
	for _, fault := range []string{renumber, "disk GUID", "partition GUID", "extent", "capacity", missing, "duplicate", "live extent", "read error", "legacy"} {
		t.Run(fault, func(t *testing.T) {
			disk := installFakePartedDisk(t)
			disk.initialized = true
			disk.partitions = []partedPartition{{number: 2, start: 1 << 20, end: (65 << 20) - 1, name: "original"}}
			diskGUID, partGUID := "disk-id", "part-id"
			probeGUID = func(_ context.Context, _, tag string) (string, error) {
				if tag == "PTUUID" {
					return diskGUID, nil
				}
				return partGUID, nil
			}
			manager := &PartedVolumeManager{}
			inspect := func() (VolumeIdentity, error) {
				return manager.InspectVolume(t.Context(), disk.devicePath, "nvme0", "original", f27Bytes)
			}
			recorded, err := inspect()
			if err != nil {
				t.Fatal(err)
			}
			if recorded.DiskUUID != diskGUID || recorded.PartitionUUID != partGUID || recorded.CapacityBytes != f27Bytes {
				t.Fatalf("incomplete identity: %+v", recorded)
			}
			switch fault {
			case renumber:
				recorded.BackendVolumeID = "/dev/nvme8n1p2"
			case "disk GUID":
				diskGUID = "other"
			case "partition GUID":
				partGUID = "other"
			case "extent":
				disk.partitions[0].start += 512
				disk.partitions[0].end += 512
			case "capacity":
				disk.partitions[0].end -= 512
			case missing:
				disk.partitions = nil
			case "duplicate":
				disk.partitions = append(disk.partitions, disk.partitions[0])
			case "live extent":
				checkKernelExtent = func(string, int64, int64) error { return syscall.EIO }
			case "read error":
				disk.printErr = syscall.EIO
			case "legacy":
				recorded.PartitionUUID = ""
			}
			n := len(disk.partitions)
			current, err := inspect()
			if err == nil {
				err = CompareAllocation(recorded, current)
			}
			if (err == nil) != (fault == renumber) {
				t.Fatalf("inspection returned %+v %v", current, err)
			}
			if fault == missing && !errors.Is(err, ErrVolumeAbsent) {
				t.Fatal(err)
			}
			if len(disk.partitions) != n || disk.wipeCalls != 0 || disk.mklabelCalls != 0 {
				t.Fatal("inspection mutated the disk")
			}
			err = manager.DeleteVolume(t.Context(), disk.devicePath, "nvme0", "original", recorded)
			if fault == renumber || fault == missing {
				if err != nil || len(disk.partitions) != 0 {
					t.Fatalf("delete verified path: %v", err)
				}
			} else if err == nil || len(disk.partitions) != n {
				t.Fatalf("unsafe delete: %v", err)
			}
		})
	}
}

func TestF27ReadOnlyKernelProbe(t *testing.T) {
	disk := installFakePartedDisk(t)
	bin := t.TempDir()
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	writeTestExecutable(t, bin, "wipefs", `
[ "$1" = "--no-act" ] || exit 99
printf '%s' "${SIGNATURE:-}"`)
	writeTestExecutable(t, bin, "blkid", `
[ "$1" = "-p" ] && [ "$2" = "-s" ] && [ "$4" = "-o" ] && [ "$5" = "value" ] || exit 99
case "$3" in
  PTUUID) echo '12345678-9abc-4def-b012-123456789abc' ;;
  PART_ENTRY_UUID) echo "${GUID:-missing}" ;;
  *) exit 99 ;;
esac`)
	probeGUID = readGUID
	inspect := func() (VolumeIdentity, error) {
		return (&PartedVolumeManager{}).InspectVolume(t.Context(), disk.devicePath, "nvme0", "test", f27Bytes)
	}
	if _, err := inspect(); !errors.Is(err, ErrStorageAbsent) {
		t.Fatalf("blank: %v", err)
	}
	t.Setenv("SIGNATURE", "ext4")
	if _, err := inspect(); err == nil || errors.Is(err, ErrStorageAbsent) {
		t.Fatalf("foreign signature accepted: %v", err)
	}
	disk.initialized = true
	plan, err := inspect()
	if !errors.Is(err, ErrVolumeAbsent) || plan.DiskUUID == "" {
		t.Fatalf("plan %+v: %v", plan, err)
	}
	disk.partitions = []partedPartition{{number: 1, name: "test", start: plan.StartBytes, end: plan.EndBytes}}
	if _, err := inspect(); err == nil {
		t.Fatal("malformed GUID accepted")
	}
	t.Setenv("GUID", "01234567-89ab-4cde-b012-0123456789ab")
	id, err := inspect()
	if err != nil || id.PartitionUUID != os.Getenv("GUID") {
		t.Fatalf("GUID %+v: %v", id, err)
	}
	if disk.wipeCalls != 0 || disk.mklabelCalls != 0 {
		t.Fatal("probe mutated a disk")
	}
}

func TestF27SPDKInspectionDoesNotMutate(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "calls")
	t.Setenv("TRACE", log)
	old := spdkRPCExecutable
	t.Cleanup(func() { spdkRPCExecutable = old })
	spdkRPCExecutable = writeTestExecutable(t, dir, "rpc.py", `
echo "$1" >> "$TRACE"
case "$1" in
  bdev_wait_for_examine) [ "${LOADING:-}" != yes ] || exit 8 ;;
  bdev_lvol_get_lvstores) echo "$STORES" ;;
  bdev_get_bdevs) echo "$BDEVS" ;;
  *) exit 99 ;;
esac`)
	const stores = `[{"name":"lvs_base","base_bdev":"base","uuid":"store-id"}]`
	const bdevs = `[{"name":"base","claimed":true},{"name":"child","uuid":"volume-id","aliases":["lvs_base/owner"],"block_size":4096,"num_blocks":16384,"driver_specific":{"lvol":{"lvol_store_uuid":"store-id"}}}]`
	t.Setenv("STORES", stores)
	t.Setenv("BDEVS", bdevs)
	inspect := func() (VolumeIdentity, error) {
		return (&SPDKLvolManager{}).InspectVolume(t.Context(), "base", "base", "owner", f27Bytes)
	}
	original, err := inspect()
	if err != nil || original.VolumeUUID != "volume-id" || original.VolumeStoreUUID != "store-id" || original.CapacityBytes != f27Bytes {
		t.Fatalf("unexpected identity %+v %v", original, err)
	}
	for _, tc := range []struct{ name, stores, bdevs string }{
		{"missing store", "[]", bdevs},
		{"missing volume", stores, `[{"name":"base","claimed":true}]`},
		{"replacement store", strings.ReplaceAll(stores, "store-id", "new-store"), strings.ReplaceAll(bdevs, "store-id", "new-store")},
		{"replacement lvol", stores, strings.ReplaceAll(bdevs, "volume-id", "new-id")},
		{"wrong parent", stores, strings.ReplaceAll(bdevs, "store-id", "other")},
		{"missing metadata", stores, strings.ReplaceAll(bdevs, "lvol_store_uuid", "unknown")},
		{"wrong capacity", stores, strings.ReplaceAll(bdevs, "16384", "1024")},
		{"partial inventory", stores, "null"},
		{"missing base", stores, "[]"},
		{"malformed RPC", "[", bdevs},
		{"loading", stores, bdevs},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("STORES", tc.stores)
			t.Setenv("BDEVS", tc.bdevs)
			if tc.name == "loading" {
				t.Setenv("LOADING", "yes")
			}
			got, err := inspect()
			if err == nil {
				err = CompareAllocation(original, got)
			}
			if err == nil || errors.Is(err, ErrStorageAbsent) {
				t.Fatalf("unsafe decision %+v %v", got, err)
			}
			err = (&SPDKLvolManager{}).DeleteVolume(t.Context(), "base", "base", "owner", original)
			if (err == nil) != (tc.name == "missing volume") {
				t.Fatalf("unexpected deletion decision: %v", err)
			}
		})
	}
	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	for cmd := range strings.FieldsSeq(string(data)) {
		switch cmd {
		case "bdev_wait_for_examine", "bdev_lvol_get_lvstores", "bdev_get_bdevs":
		default:
			t.Fatalf("mutating RPC during inspection: %s", cmd)
		}
	}
}
