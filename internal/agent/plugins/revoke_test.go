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
	fakeKernelTarget(t)
	disk := installFakePartedDisk(t)
	disk.devicePath = "/dev/nvme8n1"
	disk.initialized = true
	disk.partitions = []partedPartition{{number: 2, start: 1 << 20, end: (65 << 20) - 1, name: "original"}}
	id, err := (&PartedVolumeManager{}).InspectVolume(ctx, disk.devicePath, "nvme8", "original", f27Bytes)
	if err != nil {
		t.Fatal(err)
	}
	b := (&KernelBackend{}).ForAllocation(id, "192.0.2.10", 4420, "")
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
	remove := removeKernelGroup
	for _, failPath := range []string{filepath.Join(nvmetPath, "subsystems", nqn, "namespaces", "1"), filepath.Join(nvmetPath, "subsystems", nqn)} {
		removeKernelGroup = func(path string) error {
			if path == failPath {
				return os.ErrPermission
			}
			return remove(path)
		}
		if err := b.RevokeHost(ctx, r); err == nil {
			t.Fatal("accepted incomplete subsystem retirement")
		}
		if err := b.ReconcileHostAccess(ctx, nqn, "replacement"); err == nil {
			t.Fatal("granted during incomplete retirement")
		}
	}
	removeKernelGroup = remove
	for range 2 {
		if err := b.RevokeHost(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Lstat(filepath.Dir(hosts)); !os.IsNotExist(err) {
		t.Fatalf("old subsystem survived: %v", err)
	}
	if _, err := b.ExportVolume(ctx, id.VolumeName, id.BackendVolumeID, b.portalIP, b.portalPort, nil); err != nil {
		t.Fatal(err)
	}
	if err := b.ReconcileHostAccess(ctx, nqn, "replacement"); err != nil {
		t.Fatal(err)
	}
	if err := b.RevokeHost(ctx, r); err == nil {
		t.Fatal("stale revoke removed replacement")
	}
	if err := b.ReconcileHostAccess(ctx, nqn, "replacement"); err != nil {
		t.Fatal(err)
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

func TestF36SPDKDrainBeforeGrant(t *testing.T) {
	for _, tc := range []struct{ name, controllers, queues string }{
		{"old controller", `[{"cntlid":1,"hostnqn":"A"}]`, "[]"},
		{"orphan queue", "[]", `[{"cntlid":1,"qid":0}]`},
		{"unknown controller", "[{}]", "[]"},
		{"missing inventory", "null", "[]"},
		{"missing queues", "[]", "null"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, log := f28Target(t)
			r := Revocation{Volume: b.id, NQN: volumeidentity.NQN(b.id.VolumeName), HostNQN: "A", PortalIP: b.portalIP, PortalPort: b.portalPort}
			t.Setenv("SUBS", strings.Replace(f28Subsystem(f28NS, f28Listener), `"hosts":[]`, `"hosts":[{"nqn":"A"}]`, 1))
			t.Setenv("LOSE_REVOKE", "yes")
			if err := b.RevokeHost(t.Context(), r); err == nil {
				t.Fatal("lost remove reply accepted")
			}
			removed := "nvmf_subsystem_remove_host " + r.NQN + " A\n"
			t.Setenv("CONTROLLERS", tc.controllers)
			t.Setenv("QPAIRS", tc.queues)
			t.Setenv("AUTHORIZED", strings.Replace(f28Subsystem(f28NS, f28Listener), `"hosts":[]`, `"hosts":[{"nqn":"B"}]`, 1))
			if err := b.RevokeHost(t.Context(), r); err == nil {
				t.Error("closed ACL accepted as proof of session drain")
			}
			if err := b.ReconcileHostAccess(t.Context(), r.NQN, "B"); err == nil {
				t.Error("granted B before verified drain")
			}
			if calls, err := os.ReadFile(log); err != nil || string(calls) != removed {
				t.Fatalf("premature mutation %s: %v", calls, err)
			}
			t.Setenv("CONTROLLERS", "[]")
			t.Setenv("QPAIRS", "[]")
			if err := b.RevokeHost(t.Context(), r); err != nil {
				t.Fatal(err)
			}
			if err := b.ReconcileHostAccess(t.Context(), r.NQN, "B"); err != nil {
				t.Fatal(err)
			}
			t.Setenv("CONTROLLERS", `[{"cntlid":2,"hostnqn":"B"}]`)
			t.Setenv("QPAIRS", `[{"cntlid":2,"qid":0}]`)
			if err := b.ReconcileHostAccess(t.Context(), r.NQN, "B"); err != nil {
				t.Fatal(err)
			}
			t.Setenv("CONTROLLERS", `[{"cntlid":2,"hostnqn":"A"}]`)
			if err := b.ReconcileHostAccess(t.Context(), r.NQN, "B"); err == nil {
				t.Fatal("ignored stale controller after restart")
			}
			if err := b.RevokeHost(t.Context(), r); err == nil {
				t.Fatal("late A revoke accepted B")
			}
			if calls, err := os.ReadFile(log); err != nil || string(calls) != removed+"nvmf_subsystem_add_host "+r.NQN+" B\n" {
				t.Fatalf("unexpected mutations %s: %v", calls, err)
			}
		})
	}
}
