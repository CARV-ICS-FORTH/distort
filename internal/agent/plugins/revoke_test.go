package plugins

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"distort/internal/volumeidentity"
)

func TestF32SPDKRevocation(t *testing.T) {
	for _, scenario := range []string{"exact", "foreign host", "unconfirmed", "missing target", "missing inventory"} {
		t.Run(scenario, func(t *testing.T) {
			b, log := f28Target(t)
			r := Revocation{Volume: b.id, NQN: volumeidentity.NQN(b.id.VolumeName), HostNQN: "consumer", PortalIP: b.portalIP, PortalPort: b.portalPort}
			existing := strings.Replace(f28Subsystem(f28NS, f28Listener), `"hosts":[]`, `"hosts":[{"nqn":"consumer"}]`, 1)
			t.Setenv("SUBS", existing)
			switch scenario {
			case "foreign host":
				r.HostNQN = "other-consumer"
			case "unconfirmed":
				t.Setenv("HEALTHY", existing)
			case "missing target":
				t.Setenv("SUBS", "[]")
			case "missing inventory":
				t.Setenv("SUBS", "[]")
				t.Setenv("BDEVS", "[]")
			}
			err := b.RevokeHost(t.Context(), r)
			success := scenario == "exact" || scenario == "missing target"
			if (err == nil) != success {
				t.Fatalf("unexpected revocation result: %v", err)
			}
			if success {
				if err := b.RevokeHost(t.Context(), r); err != nil {
					t.Fatalf("retry: %v", err)
				}
			}
			calls, err := os.ReadFile(log)
			if scenario == "exact" || scenario == "unconfirmed" {
				if err != nil || string(calls) != "nvmf_subsystem_remove_host "+r.NQN+" consumer\n" {
					t.Fatalf("unsafe RPCs: %s (%v)", calls, err)
				}
			} else if !os.IsNotExist(err) {
				t.Fatalf("unexpected mutation: %s (%v)", calls, err)
			}
		})
	}
}

func TestF32KernelRevocation(t *testing.T) {
	ctx := t.Context()
	old := nvmetPath
	nvmetPath = t.TempDir()
	t.Cleanup(func() { nvmetPath = old })
	disk := installFakePartedDisk(t)
	disk.devicePath = "/dev/nvme8n1"
	disk.initialized = true
	disk.partitions = []partedPartition{{number: 2, start: 1 << 20, end: (65 << 20) - 1, name: "original"}}
	id, err := (&PartedVolumeManager{}).InspectVolume(ctx, disk.devicePath, "nvme8", "original", f27Bytes)
	if err != nil {
		t.Fatal(err)
	}
	b := &KernelBackend{}
	nqn, err := b.ExportVolume(ctx, id.VolumeName, id.BackendVolumeID, "192.0.2.10", 4420, nil)
	if err != nil {
		t.Fatal(err)
	}
	hosts := filepath.Join(nvmetPath, "subsystems", nqn, "allowed_hosts")
	for _, dir := range []string{hosts, filepath.Join(nvmetPath, "hosts")} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.ReconcileHostAccess(ctx, nqn, "consumer"); err != nil {
		t.Fatal(err)
	}
	r := Revocation{Volume: id, NQN: nqn, HostNQN: "consumer", PortalIP: "192.0.2.10", PortalPort: 4420}
	if err := b.UnexportVolume(ctx, nqn); err == nil {
		t.Fatal("unexport bypassed a live attachment")
	}
	wrong := r
	wrong.Volume.PartitionUUID = "foreign-guid"
	if err := b.RevokeHost(ctx, wrong); err == nil {
		t.Fatal("accepted changed GPT identity")
	}
	wrong = r
	wrong.HostNQN = "other-consumer"
	if err := b.RevokeHost(ctx, wrong); err == nil {
		t.Fatal("revoked foreign host")
	}
	if _, err := os.Lstat(filepath.Join(hosts, r.HostNQN)); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := b.RevokeHost(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	if entries, err := os.ReadDir(hosts); err != nil || len(entries) != 0 {
		t.Fatalf("access not revoked: %v %v", entries, err)
	}
	if len(disk.partitions) != 1 {
		t.Fatal("detach destroyed storage")
	}
}

func TestF32KernelUnexportNeedsVisibleInventory(t *testing.T) {
	old := nvmetPath
	nvmetPath = t.TempDir()
	t.Cleanup(func() { nvmetPath = old })
	b := &KernelBackend{}
	nqn := volumeidentity.NQN("original")
	if err := b.UnexportVolume(t.Context(), nqn); err == nil {
		t.Fatal("missing configfs was accepted as proof of absence")
	}
	if err := os.Mkdir(filepath.Join(nvmetPath, "subsystems"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := b.UnexportVolume(t.Context(), nqn); err != nil {
		t.Fatal(err)
	}
}
