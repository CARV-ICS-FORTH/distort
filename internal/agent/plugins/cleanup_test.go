package plugins

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"distort/internal/volumeidentity"
)

func TestF33ReinspectOriginalStoreAfterDelete(t *testing.T) {
	b, _ := f28Target(t)
	t.Setenv("BDEVS", `[{"name":"base","claimed":true},`+strings.Replace(f28Bdev, `"uuid":`, `"claimed":false,"uuid":`, 1)+`]`)
	spdkRPCExecutable = writeTestExecutable(t, t.TempDir(), "rpc.py", `
case "$1" in
 bdev_wait_for_examine) exit 0 ;;
 bdev_lvol_get_lvstores)
   if [ -f "$STATE" ]; then echo '[]'; else echo '[{"name":"lvs_base","base_bdev":"base","uuid":"store-id"}]'; fi ;;
 bdev_get_bdevs)
   if [ -f "$STATE" ]; then echo '[{"name":"base","claimed":true}]'; else echo "$BDEVS"; fi ;;
 bdev_lvol_delete) touch "$STATE"; exit 9 ;;
 *) exit 99 ;;
esac`)
	err := (&SPDKLvolManager{}).DeleteVolume(t.Context(), "base", "base", "volume", b.id)
	if _, statErr := os.Stat(os.Getenv("STATE")); statErr != nil {
		t.Fatal("did not reach delete", statErr)
	}
	if err == nil {
		t.Fatal("accepted disappearance of the original store after a lost delete reply")
	}
}

const f33Stores = `[{"name":"lvs_diskn1","base_bdev":"diskn1","uuid":"store-id"}]`
const f33Parent = `{"name":"diskn1","claimed":true}`
const f33Sibling = `{"name":"sibling","uuid":"sibling","aliases":["lvs_diskn1/other"]}`

func cleanupFixture(t *testing.T) (*SPDKBackend, string) {
	t.Helper()
	b, log := f28Target(t)
	b.id.BaseBdev = "diskn1"
	b.id.VolumeStoreName = "lvs_diskn1"
	b.id.BackendVolumeID = "lvs_diskn1/volume"
	child := strings.NewReplacer(`"uuid":`, `"claimed":false,"uuid":`, "lvs_base/", "lvs_diskn1/", `"base"`, `"diskn1"`).Replace(f28Bdev)
	t.Setenv("BDEVS", "["+f33Parent+","+f33Sibling+","+child+"]")
	t.Setenv("REMAINING", "["+f33Parent+","+f33Sibling+"]")
	t.Setenv("STORES", f33Stores)
	spdkRPCExecutable = writeTestExecutable(t, t.TempDir(), "rpc.py", `
case "$1" in
 rpc_get_methods) echo '[]'; exit ;;
 bdev_nvme_get_controllers)
   if [ -f "$STATE.attached" ]; then echo '[{"name":"disk"}]'; else echo '[]'; fi; exit ;;
 bdev_wait_for_examine) [ "$#" = 1 ]; exit ;;
 bdev_lvol_get_lvstores) echo "$STORES"; exit ;;
 bdev_get_bdevs)
   if [ -f "$STATE.deleted" ]; then echo "$REMAINING"; else echo "$BDEVS"; fi; exit ;;
 nvmf_subsystem_get_controllers|nvmf_subsystem_get_qpairs) echo '[]'; exit ;;
 nvmf_get_subsystems)
   if [ -f "$STATE.closed" ]; then echo '[]'; else echo "$SUBS"; fi; exit ;;
esac
echo "$*" >> "$LOG"
case "$1" in
 bdev_nvme_attach_controller) touch "$STATE.attached" ;;
 nvmf_delete_subsystem) touch "$STATE.closed"; exit 9 ;;
 bdev_lvol_delete) [ "$2" = lvol-uuid ]; touch "$STATE.deleted"; exit 9 ;;
 *) exit 99 ;;
esac`)
	return b, log
}

func TestF33ColdCleanup(t *testing.T) {
	b, log := cleanupFixture(t)
	t.Setenv("SPDK_IOBUF_SMALL_POOL_COUNT", "")
	t.Setenv("SPDK_IOBUF_LARGE_POOL_COUNT", "")
	oldTarget, oldPrepare, oldSetup := spdkTargetExecutable, prepareSPDKProcess, spdkSetupExecutable
	t.Cleanup(func() {
		spdkTargetExecutable, prepareSPDKProcess, spdkSetupExecutable = oldTarget, oldPrepare, oldSetup
	})
	dir := t.TempDir()
	spdkTargetExecutable = writeTestExecutable(t, dir, "nvmf_tgt", `touch "$STATE.started"`)
	spdkSetupExecutable = writeTestExecutable(t, dir, "setup.sh", `echo bind >> "$LOG"; exit 99`)
	prepareSPDKProcess = func() error { return nil }
	started := false
	inspectSPDKProcess = func() (spdkProcessState, error) {
		running := started
		started = true
		return spdkProcessState{running: running, coreMask: "0x1"}, nil
	}
	binding := DeviceBinding{Name: "disk", PCIAddress: "0000:01:00.0", Userspace: true, Recheck: func() error { return nil }}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	open := func() error { return b.OpenForCleanup(ctx, binding, nil, b.id) }
	t.Setenv("STORES", "[]")
	if err := open(); err == nil {
		t.Fatal("accepted unloaded store")
	}
	t.Setenv("STORES", f33Stores)
	if err := open(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(os.Getenv("STATE") + ".started"); err != nil {
		t.Fatal(err)
	}
	nqn := volumeidentity.NQN(b.id.VolumeName)
	for range 2 {
		if err := b.UnexportVolume(ctx, nqn); err != nil {
			t.Fatal(err)
		}
		if err := (&SPDKLvolManager{}).DeleteVolume(ctx, "diskn1", "diskn1", "volume", b.id); err != nil {
			t.Fatal(err)
		}
		if err := b.VerifyCleanup(ctx, b.id); err != nil {
			t.Fatal(err)
		}
	}
	calls, err := os.ReadFile(log)
	expected := "bdev_nvme_attach_controller -b disk -t PCIe -a 0000:01:00.0\nnvmf_delete_subsystem " + nqn + "\nbdev_lvol_delete lvol-uuid\n"
	if err != nil || string(calls) != expected {
		t.Fatalf("unexpected mutations: %s (%v)", calls, err)
	}
	remaining, err := listSPDKBdevs(ctx)
	if err != nil || len(remaining) != 2 || remaining[0].Name != b.id.BaseBdev || remaining[1].UUID != "sibling" {
		t.Fatalf("unexpected remaining bdevs: %+v %v", remaining, err)
	}
	t.Logf("store=%s before=[%s sibling] after=[%s] mutations=%s", b.id.VolumeStoreUUID, b.id.VolumeUUID, remaining[1].UUID, calls)
}

func TestF33ConflictingInventory(t *testing.T) {
	for _, fault := range []string{"RPC failure", "empty", "wrong store", "duplicate store UUID", "alias reused", "renamed", "UUID alias", "wrong child base", "wrong target", "wrong listener", "open access", "partial identity", "unknown claim", "unloaded namespace"} {
		t.Run(fault, func(t *testing.T) {
			b, log := cleanupFixture(t)
			bdevs := os.Getenv("BDEVS")
			sub := os.Getenv("SUBS")
			switch fault {
			case "RPC failure":
				spdkRPCExecutable = writeTestExecutable(t, t.TempDir(), "rpc.py", "exit 8")
			case "empty":
				t.Setenv("STORES", "[]")
				bdevs = "[]"
			case "wrong store":
				t.Setenv("STORES", strings.Replace(f33Stores, "store-id", "other", 1))
			case "duplicate store UUID":
				t.Setenv("STORES", strings.TrimSuffix(f33Stores, "]")+`,{"name":"other","base_bdev":"other","uuid":"store-id"}]`)
			case "alias reused":
				bdevs = strings.ReplaceAll(bdevs, "lvol-uuid", "replacement")
			case "renamed":
				bdevs = strings.Replace(bdevs, "diskn1/volume", "diskn1/renamed", 1)
			case "UUID alias":
				bdevs = strings.Replace(bdevs, "lvs_diskn1/other", "lvol-uuid", 1)
			case "wrong child base":
				bdevs = strings.Replace(bdevs, `"base_bdev":"diskn1"`, `"base_bdev":"other"`, 1)
			case "wrong target":
				sub = strings.Replace(sub, "lvol-uuid", "sibling", 1)
			case "wrong listener":
				sub = strings.Replace(sub, "192.0.2.10", "192.0.2.11", 1)
			case "open access":
				sub = strings.Replace(sub, "false", "true", 1)
			case "partial identity":
				b.id.VolumeUUID = ""
			case "unknown claim":
				bdevs = strings.Replace(bdevs, `"claimed":true`, `"claimed":null`, 1)
			case "unloaded namespace":
				bdevs = os.Getenv("REMAINING")
				bdevs = strings.Replace(bdevs, "diskn1", "other", 1)
			}
			t.Setenv("BDEVS", bdevs)
			t.Setenv("SUBS", sub)
			if err := b.UnexportVolume(t.Context(), volumeidentity.NQN("volume")); err == nil {
				t.Fatal("unverified unexport succeeded")
			}
			if fault != "wrong target" && fault != "wrong listener" && fault != "open access" {
				if err := (&SPDKLvolManager{}).DeleteVolume(t.Context(), "diskn1", "diskn1", "volume", b.id); err == nil {
					t.Fatal("unverified deletion succeeded")
				}
			}
			if calls, err := os.ReadFile(log); !os.IsNotExist(err) {
				t.Fatalf("unsafe RPCs %s: %v", calls, err)
			}
		})
	}
}

func TestF33LastVolumeMissingExport(t *testing.T) {
	b, log := cleanupFixture(t)
	t.Setenv("BDEVS", strings.Replace(os.Getenv("BDEVS"), f33Sibling+",", "", 1))
	t.Setenv("REMAINING", "["+f33Parent+"]")
	t.Setenv("SUBS", "[]")
	ctx := t.Context()
	for range 2 {
		if err := b.UnexportVolume(ctx, volumeidentity.NQN(b.id.VolumeName)); err != nil {
			t.Fatal(err)
		}
		if err := (&SPDKLvolManager{}).DeleteVolume(ctx, "diskn1", "diskn1", "volume", b.id); err != nil {
			t.Fatal(err)
		}
		if err := b.VerifyCleanup(ctx, b.id); err != nil {
			t.Fatal(err)
		}
	}
	if calls, err := os.ReadFile(log); err != nil || string(calls) != "bdev_lvol_delete lvol-uuid\n" {
		t.Fatalf("unexpected RPCs %s: %v", calls, err)
	}
}
