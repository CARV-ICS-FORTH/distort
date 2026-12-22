package plugins

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"

	"distort/internal/volumeidentity"
)

// HostRevoker is deliberately narrower than ReconcileHostAccess. It must
// never start a target, replace an export, or authorize a different host.
// Success requires observing that the exact host can no longer use the target.
type HostRevoker interface {
	RevokeHost(context.Context, Revocation) error
}

type Revocation struct {
	Volume                 VolumeIdentity
	NQN, HostNQN, PortalIP string
	PortalPort             int
}

func (r Revocation) validate(spdk bool) error {
	if r.NQN != volumeidentity.NQN(r.Volume.VolumeName) || r.HostNQN == "" || filepath.Base(r.HostNQN) != r.HostNQN || filepath.Base(r.NQN) != r.NQN {
		return fmt.Errorf("invalid revocation identity")
	}
	return r.Volume.ValidateAllocation(spdk, r.Volume.VolumeName, r.Volume.CapacityBytes)
}

func (s *SPDKBackend) RevokeHost(ctx context.Context, r Revocation) error {
	if err := r.validate(true); err != nil {
		return err
	}
	target := s.ForAllocation(r.Volume, r.PortalIP, r.PortalPort, "")
	current, err := target.inspectExport(ctx, r.NQN)
	// Both states require the original bdev in the live inventory. A missing
	// listener is only classified as such on a closed, exact namespace.
	if errors.Is(err, errListenerMissing) {
		return verifySPDKSessions(ctx, r.NQN, "")
	}
	if errors.Is(err, errSubsystemMissing) {
		return nil
	}
	if err != nil {
		return err
	}
	if current.permitsOnly("") {
		return verifySPDKSessions(ctx, r.NQN, "")
	}
	if !current.permitsOnly(r.HostNQN) {
		return fmt.Errorf("unexpected SPDK ACL for %s", r.NQN)
	}
	if err := CallSPDKRPCContext(ctx, "nvmf_subsystem_remove_host", nil, r.NQN, r.HostNQN); err != nil {
		return err
	}
	current, err = target.inspectExport(ctx, r.NQN)
	if err != nil {
		return err
	}
	if !current.permitsOnly("") {
		return fmt.Errorf("SPDK target %s still permits access", r.NQN)
	}
	return verifySPDKSessions(ctx, r.NQN, "")
}

var kernelPartitionPath = regexp.MustCompile(`^(/dev/nvme[0-9]+n1)p[1-9][0-9]*$`)

func (k *KernelBackend) RevokeHost(ctx context.Context, r Revocation) error {
	if err := r.validate(false); err != nil {
		return err
	}
	match := kernelPartitionPath.FindStringSubmatch(r.Volume.BackendVolumeID)
	if match == nil {
		return fmt.Errorf("unrecognized kernel partition path")
	}
	observed, err := (&PartedVolumeManager{}).InspectVolume(ctx, match[1], "", r.Volume.VolumeName, r.Volume.CapacityBytes)
	if err != nil {
		return err
	}
	if observed != r.Volume {
		return fmt.Errorf("kernel export allocation changed for %s", r.NQN)
	}
	subsystem := filepath.Join(nvmetPath, "subsystems", r.NQN)
	link := filepath.Join(nvmetPath, "ports", kernelPortID, "subsystems", r.NQN)
	if _, err := os.Lstat(subsystem); os.IsNotExist(err) {
		return verifyKernelExportAbsent(subsystem, link)
	}
	if err := k.checkExport(ctx, r.NQN, r.Volume.BackendVolumeID, r.PortalIP, r.PortalPort, nil, true); err != nil {
		return err
	}
	host, err := kernelAuthorizedHost(subsystem)
	if err != nil {
		return err
	}
	if host != "" && host != r.HostNQN {
		return fmt.Errorf("unexpected kernel ACL for %s", r.NQN)
	}
	if err := os.Remove(link); err != nil && !os.IsNotExist(err) {
		return err
	}
	if host != "" {
		if err := os.Remove(filepath.Join(subsystem, "allowed_hosts", host)); err != nil {
			return err
		}
	}
	// A controller may outlive its ACL. Retire this subsystem instance
	// even on a retry that finds the old link already gone.
	return k.UnexportVolume(ctx, r.NQN)
}
