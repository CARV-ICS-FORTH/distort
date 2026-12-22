package plugins

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"distort/internal/volumeidentity"
)

const (
	portTestIP     = "192.0.2.10"
	portTestDisk   = "/dev/nvme0n1p2"
	portTestVolume = "port-owner"
)

func portFixture(t *testing.T) (*KernelBackend, string, string) {
	t.Helper()
	fakeKernelTarget(t)
	b := (&KernelBackend{}).ForAllocation(VolumeIdentity{VolumeName: portTestVolume, BackendVolumeID: portTestDisk}, portTestIP, 4420, "")
	nqn, err := b.ExportVolume(t.Context(), portTestVolume, portTestDisk, portTestIP, 4420, nil)
	if err != nil {
		t.Fatal(err)
	}
	return b, nqn, filepath.Join(nvmetPath, "ports", kernelPortID)
}

func TestB13KernelPortConflict(t *testing.T) {
	b, nqn, port := portFixture(t)
	links := filepath.Join(port, "subsystems")
	foreign := filepath.Join(links, "other-target")
	if err := os.Symlink("../../other", foreign); err != nil {
		t.Fatal(err)
	}
	// An unlink followed by a restore would also interrupt a live writer.
	before, err := os.Stat(links)
	if err != nil {
		t.Fatal(err)
	}
	other := volumeidentity.NQN("another")
	for range 2 {
		if _, err := (&KernelBackend{}).ExportVolume(t.Context(), "another", "/dev/nvme1n1p2", "192.0.2.99", 4420, nil); err == nil {
			t.Error("changed a shared kernel listener")
		}
		if err := b.CheckExport(t.Context(), nqn, portTestDisk, portTestIP, 4420, nil); err != nil {
			t.Errorf("original export disrupted: %v", err)
		}
		if _, err := os.Lstat(filepath.Join(nvmetPath, "subsystems", other)); !os.IsNotExist(err) {
			t.Errorf("created subsystem before port validation: %v", err)
		}
		if after, err := os.Stat(links); err != nil || !after.ModTime().Equal(before.ModTime()) {
			t.Fatalf("changed link directory: %v", err)
		}
		if dest, err := os.Readlink(foreign); err != nil || dest != "../../other" {
			t.Fatalf("changed unrelated link: %q, %v", dest, err)
		}
	}
}

func TestB13KernelWrongLink(t *testing.T) {
	for _, action := range []string{"repair", "teardown"} {
		t.Run(action, func(t *testing.T) {
			b, nqn, port := portFixture(t)
			link := filepath.Join(port, "subsystems", nqn)
			if err := os.Remove(link); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("unrelated", link); err != nil {
				t.Fatal(err)
			}
			var err error
			if action == "repair" {
				_, err = b.ExportVolume(t.Context(), portTestVolume, portTestDisk, portTestIP, 4420, nil)
			} else {
				err = b.UnexportVolume(t.Context(), nqn)
			}
			if err == nil {
				t.Error("accepted a link to another subsystem")
			}
			if dest, err := os.Readlink(link); err != nil || dest != "unrelated" {
				t.Fatalf("modified foreign link: %q, %v", dest, err)
			}
		})
	}
}

func TestB13KernelPortSharing(t *testing.T) {
	b, nqn, port := portFixture(t)
	ctx := t.Context()
	second := (&KernelBackend{}).ForAllocation(VolumeIdentity{VolumeName: "second", BackendVolumeID: "/dev/nvme1n1p2"}, portTestIP, 4420, "")
	export := func() (string, error) {
		return second.ExportVolume(ctx, second.id.VolumeName, second.id.BackendVolumeID, portTestIP, 4420, nil)
	}
	for _, issue := range []string{"unknown owner", "API error", "wrong mapping"} {
		second.ListPortPeers = func(context.Context) (map[string]string, error) {
			switch issue {
			case "API error":
				return nil, os.ErrPermission
			case "wrong mapping":
				return map[string]string{nqn: "/dev/other"}, nil
			default:
				return nil, nil
			}
		}
		if _, err := export(); err == nil {
			t.Fatalf("accepted %s", issue)
		}
		if _, err := os.Stat(filepath.Join(nvmetPath, "subsystems", volumeidentity.NQN(second.id.VolumeName))); !os.IsNotExist(err) {
			t.Fatalf("created second subsystem during %s: %v", issue, err)
		}
	}
	second.ListPortPeers = func(context.Context) (map[string]string, error) {
		return map[string]string{nqn: portTestDisk}, nil
	}
	other, err := export()
	if err != nil {
		t.Fatal(err)
	}
	// A temporary loss of visibility must not retire the existing export
	// as part of a host grant. The explicit detach path remains available.
	second.ListPortPeers = nil
	if err := second.ReconcileHostAccess(ctx, other, "second-host"); err == nil {
		t.Fatal("granted through unverified sharing")
	}
	if err := second.CheckExport(ctx, other, second.id.BackendVolumeID, portTestIP, 4420, nil); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(port, "subsystems", other)
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	second.ListPortPeers = func(context.Context) (map[string]string, error) {
		return map[string]string{nqn: portTestDisk}, nil
	}
	if _, err := export(); err != nil {
		t.Fatal(err)
	}
	if err := second.ReconcileHostAccess(ctx, other, "second-host"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := b.UnexportVolume(ctx, nqn); err != nil {
			t.Fatal(err)
		}
		if err := second.CheckExport(ctx, other, second.id.BackendVolumeID, portTestIP, 4420, nil); err != nil {
			t.Fatalf("sibling lost during cleanup: %v", err)
		}
		host, err := kernelAuthorizedHost(filepath.Join(nvmetPath, "subsystems", other))
		if err != nil || host != "second-host" {
			t.Fatalf("sibling ACL changed: %q, %v", host, err)
		}
	}
}

func TestB13KernelNoRepairBeforeValidation(t *testing.T) {
	b, nqn, port := portFixture(t)
	device := filepath.Join(nvmetPath, "subsystems", nqn, "namespaces", "1", "device_path")
	if err := os.WriteFile(device, []byte("/dev/stale"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(port, "addr_traddr")); err != nil {
		t.Fatal(err)
	}
	if err := b.CheckExport(t.Context(), nqn, portTestDisk, portTestIP, 4420, nil); !IsExportObservationError(err) {
		t.Fatalf("unverified listener must not trigger provisioning: %v", err)
	}
	if _, err := b.ExportVolume(t.Context(), portTestVolume, portTestDisk, portTestIP, 4420, nil); err == nil ||
		!configValueMatches(device, "/dev/stale") {
		t.Fatal("attempted namespace repair before verifying listener")
	}
}

func TestB13KernelInterruptedPort(t *testing.T) {
	fakeKernelTarget(t)
	p, err := targetPort(portTestIP, 4420)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(p.path, "subsystems"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(p.path, "addr_adrfam"), []byte("ipv4"), 0600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := p.ensure(t.Context()); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("adopted partially configured port: %v", err)
		}
		if _, err := os.Lstat(filepath.Join(p.path, "addr_trtype")); !os.IsNotExist(err) {
			t.Fatalf("wrote to existing port: %v", err)
		}
	}
}

func TestB13KernelConcurrentPortCreation(t *testing.T) {
	fakeKernelTarget(t)
	ctx := t.Context()
	start := make(chan struct{})
	type result struct {
		ip  string
		err error
	}
	done := make(chan result, 2)
	for _, ip := range []string{portTestIP, "2001:db8::11"} {
		go func() {
			port, err := targetPort(ip, 4420)
			<-start
			if err == nil {
				err = port.ensure(ctx)
			}
			done <- result{ip, err}
		}()
	}
	close(start)
	a, b := <-done, <-done
	if (a.err == nil) == (b.err == nil) {
		t.Fatalf("expected one winner: %+v %+v", a, b)
	}
	if a.err != nil {
		a, b = b, a
	}
	loser, _ := targetPort(b.ip, 4420)
	winner, _ := targetPort(a.ip, 4420)
	if err := loser.ensure(ctx); err == nil {
		t.Fatal("changed the original listener on retry")
	}
	if err := winner.verify(); err != nil {
		t.Fatal(err)
	}
}
